// Package check is machine 1 of agentworkspace's docs/proposals/behaviours.md,
// verified work: named checks, each a plan the server's own configuration gives, run
// by a Source, and the three tools that move through them: check, check_status and
// check_output. The model names a check; it never gives a plan. The engine is the
// same wherever the Source runs the plan: over a snapshot of a made place (package
// box) or in place in the served directory (command's serve), and every result says
// whether it is definitive. No result holds a host path: a run's output files are
// read through an os.Root on its directory, never following a link.
package check

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/ChristopherDavenport/agentecosystem/checks"
	"github.com/ChristopherDavenport/agentecosystem/reader"
	"github.com/ChristopherDavenport/agenttool"
	workspace "github.com/ChristopherDavenport/agentworkspace"

	"github.com/ChristopherDavenport/workspace-mcp/internal/clean"
	"github.com/ChristopherDavenport/workspace-mcp/tools"
	"github.com/ChristopherDavenport/workspace-mcp/toolset"
)

// Source runs a check's plan and names the tree the runs are compared with.
type Source interface {
	// Run runs the plan. An error is a run that could not be made (refused) or was
	// cancelled; the engine tells them apart from its own context.
	Run(ctx context.Context, plan workspace.Plan) (workspace.RunResult, error)
	// Tree is one reading of the trees now: the function it gives names what a run
	// of plan would be of, one RepoTree for each repository, as a RunResult's Trees
	// are named, and does not name again what it has named.
	// workspace.ErrNoTreeName, workspace.ErrTreeTooLarge and the tools' ErrNotRepo
	// and ErrTreeIgnored are said to the model in their own sentences, and any
	// other error is a tree that could not be named.
	Tree(ctx context.Context) func(plan workspace.Plan) ([]workspace.RepoTree, error)
}

// Options configure an Engine.
type Options struct {
	// Checks are the named checks.
	Checks map[string]Check
	// Source runs them.
	Source Source
	// KeptRuns is how many runs' output the source keeps: older runs are expired.
	// Required.
	KeptRuns int
	// ClipBytes is how much of the end of a command's output a result carries; zero
	// is 4 KiB.
	ClipBytes int
	// OnError is told the full text of a source's error a result does not show,
	// under the reference the result gives. nil drops it.
	OnError func(ref string, err error)
	// Intro leads the check tool's description, before the list of checks.
	Intro string
	// Covers says what a pass covers, in every result.
	Covers string
	// Definitive says whether a run's result is definitive and, when it is not, why
	// in one line. nil is always.
	Definitive func(workspace.RunResult) (bool, string)
	// Mark is the parenthetical a check carries in the tool description (note
	// false) and in the place statement (note true), such as how writes to its
	// restored paths are treated; "" is none.
	Mark func(name string, ck Check, note bool) string
	// Live is nil when checks may run now, and the error that says why not.
	Live func() error
	// Hold, when set, is called as a check starts running as a task and the func it
	// returns as the run ends: a host counts the work the session still has.
	Hold func() func()
	// Open is called for check_output: ended says the source is gone, so the runs
	// are expired, and an error says the question cannot be answered at all.
	Open func() (ended bool, err error)
	// Late says the engine may hold no check yet: checks are added with Add, such as those
	// derived from the place's ecosystems when it is made. The tool descriptions then say so.
	Late bool
	// Subjects are the subjects every call also claims, such as the place; none
	// from a non-nil Subjects means the call claims nothing yet and is refused.
	Subjects func() []string
	// Services are the names of the services the source's place has, and whether they are
	// known yet (false before a place is made). A check that names a service the place
	// lacks is refused when run, and the place statement says so. nil knows none, so no
	// check is held to a list.
	Services func() ([]string, bool)
	// Root is the real path of the served location as the run's commands see it, so that a
	// reader can name a test file of its report relative to it. nil or "" leaves the paths
	// of a report as they are.
	Root func() string
	// find, when set, searches for the project that holds dir, a clean path relative
	// to the root, so that check_status with a dir finds the checks of one not listed.
	find func(ctx context.Context, dir string) projectFound
	// links, when set, gives the directories outside the root that a check's commands run
	// in, each with the name of the link that leads there.
	links func(Check) map[string]string
}

// Engine is the checks of one session: its state, and the tools over it.
type Engine struct {
	o  Options
	st *checkState

	mu     sync.RWMutex
	checks map[string]Check
	names  []string
	extra  []string        // notes of the engine's own: derived checks it left out
	told   map[string]bool // the checks whose derivation notes a result has said
	found  [][]string      // the names of each project Find added, the oldest first
	// bound is the directory of each name ever found, which it keeps.
	bound map[string]string
}

// New is an Engine for o, which must name at least one check, a source and the
// number of kept runs. The checks are validated (CheckChecks).
func New(o Options) (*Engine, error) {
	if len(o.Checks) == 0 && !o.Late {
		return nil, errors.New("check: no check")
	}
	if o.Source == nil {
		return nil, errors.New("check: no Source")
	}
	if o.KeptRuns <= 0 {
		return nil, errors.New("check: KeptRuns is not set: it is how many runs the source keeps")
	}
	if o.Intro == "" {
		return nil, errors.New("check: no Intro")
	}
	if err := CheckChecks(o.Checks); err != nil {
		return nil, err
	}
	if o.ClipBytes <= 0 {
		o.ClipBytes = defaultClipBytes
	}
	if o.Definitive == nil {
		o.Definitive = func(workspace.RunResult) (bool, string) { return true, "" }
	}
	// A reason is given only with a false: a func that returns its text always is
	// not allowed to show "definitive": true beside a not_definitive reason.
	def := o.Definitive
	o.Definitive = func(r workspace.RunResult) (bool, string) {
		if ok, why := def(r); !ok {
			return false, why
		}
		return true, ""
	}
	e := &Engine{o: o, checks: maps.Clone(o.Checks), st: newCheckState(), told: map[string]bool{}, bound: map[string]string{}}
	if e.checks == nil {
		e.checks = map[string]Check{}
	}
	e.names = slices.Sorted(maps.Keys(e.checks))
	return e, nil
}

// Add adds checks to an engine made with Late, such as those derived from a place's
// ecosystems once the place is made. A name the engine has already is kept as it is: a
// configured check replaces a derived one. It returns the names added.
func (e *Engine) Add(cs map[string]Check) ([]string, error) {
	if err := CheckChecks(cs); err != nil {
		return nil, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	var added []string
	for _, n := range slices.Sorted(maps.Keys(cs)) {
		if _, ok := e.checks[n]; ok {
			continue
		}
		e.checks[n] = cs[n]
		added = append(added, n)
	}
	e.names = slices.Sorted(maps.Keys(e.checks))
	return added, nil
}

// get is the check named name.
func (e *Engine) get(name string) (Check, bool) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	ck, ok := e.checks[name]
	return ck, ok
}

// snapshot is the checks and their names now.
func (e *Engine) Snapshot() (map[string]Check, []string) { return e.snapshot() }

func (e *Engine) snapshot() (map[string]Check, []string) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return maps.Clone(e.checks), slices.Clone(e.names)
}

// Names are the checks' names, sorted.
func (e *Engine) Names() []string { _, n := e.snapshot(); return n }

// LastRun is a check's last run that made a result, for a caller that compares it
// with something else, such as what a return carried.
type LastRun struct {
	Number int
	State  string
	Trees  []workspace.RepoTree
	// Manifests are the ecosystem's manifests the run found changed since the start.
	Manifests []string
}

// Last are the last runs, by check name; a check that has not run is not in it.
func (e *Engine) Last() map[string]LastRun {
	last, _, _ := e.st.snapshot()
	out := map[string]LastRun{}
	for n, r := range last {
		out[n] = LastRun{Number: r.number, State: r.state, Trees: slices.Clone(r.trees), Manifests: slices.Clone(r.manifests)}
	}
	return out
}

// Set is the check set: check, check_status and check_output.
func (e *Engine) Set() toolset.Set {
	return toolset.Set{
		ID:      SetID,
		Version: SetVersion,
		Tools:   []agenttool.Tool{e.checkTool(), e.statusTool(), e.outputTool()},
		// check_status names the tree and check_output reads kept output; neither
		// runs a check.
		ReadOnly: []string{ToolCheckStatus, ToolCheckOutput},
	}
}

// maxListed is the most checks that are all listed. With more, the tool
// description and the place statement name this many, and check_status gives in
// full those that ran or were tried.
const maxListed = 12

// listed are the checks the tool description and the place statement name, the
// first maxListed by name, and how many they leave out.
func listed(names []string) ([]string, int) {
	n := min(len(names), maxListed)
	return names[:n], len(names) - n
}

// moreChecks says how to see the checks a list leaves out.
func moreChecks(n int) string {
	return fmt.Sprintf("%d more checks are not listed here: %s names them, and with dir gives in full those at or below a directory", n, ToolCheckStatus)
}

// Notes are the check notes of the place statement, one for each check listed.
func (e *Engine) Notes() []workspace.Note {
	var out []workspace.Note
	cs, names := e.snapshot()
	for _, x := range e.extra {
		out = append(out, workspace.Note{Source: workspace.SourceMade, Text: x})
	}
	names, more := listed(names)
	for _, n := range names {
		ck := cs[n]
		t := "check " + n
		if ck.Description != "" {
			t += ": " + ck.Description
		}
		if ck.Origin != "" {
			t += " (" + ck.Origin + ")"
		}
		if e.o.Mark != nil {
			t += e.o.Mark(n, ck, true)
		}
		if len(ck.Services) > 0 {
			t += " (runs with the services " + strings.Join(cleanAll(ck.Services), ", ") + ")"
		}
		out = append(out, workspace.Note{Source: workspace.SourceMade, Text: t})
		if err := e.servicesExist(n, ck); err != nil {
			out = append(out, workspace.Note{Source: workspace.SourceMade, Text: "check " + n + " cannot run: " + err.Error()})
		}
	}
	if more > 0 {
		out = append(out, workspace.Note{Source: workspace.SourceMade, Text: moreChecks(more)})
	}
	return out
}

// list is the configured checks, one per line, for the tool descriptions.
func (e *Engine) list() string {
	var b strings.Builder
	cs, names := e.snapshot()
	names, more := listed(names)
	for _, n := range names {
		ck := cs[n]
		b.WriteString("\n- " + n)
		if ck.Description != "" {
			b.WriteString(": " + ck.Description)
		}
		if ck.Origin != "" {
			b.WriteString(" (" + ck.Origin + ")")
		}
		if e.o.Mark != nil {
			b.WriteString(e.o.Mark(n, ck, false))
		}
		if len(ck.Services) > 0 {
			b.WriteString(" (runs with the services " + strings.Join(cleanAll(ck.Services), ", ") + ")")
		}
	}
	if more > 0 {
		b.WriteString("\n" + moreChecks(more))
	}
	return b.String()
}

// facts is the claim of a call: the subjects of the source's, and the check
// action (and the check's name, for a run).
func (e *Engine) facts(action, name string) agenttool.Facts {
	var calls []agenttool.FactCall
	if e.o.Subjects != nil {
		// A source with nothing to name yet (a place not made) leaves its subjects out:
		// the claim still says what the call is, and the call itself says why it
		// cannot run. An empty claim is read as one that could not say.
		for _, s := range e.o.Subjects() {
			calls = append(calls, subject(s))
		}
	}
	s := "check:" + action
	if name != "" {
		s += ":" + name
	}
	calls = append(calls, subject(s))
	if action == "run" {
		if ck, ok := e.get(name); ok && ck.InPlace && ck.Ecosystem != "" {
			// A derived check that runs project code here: a harness may ask before the first run.
			s := "check:derived:" + one(ck.Ecosystem)
			if ck.Found != "" {
				s = "check:found:" + ck.Found
			}
			calls = append(calls, subject(s))
		} else if !ok && e.o.find != nil {
			// A find may add the name before the call runs.
			calls = append(calls, subject("check:found:?:"+one(name)))
		}
		if ck, ok := e.get(name); ok && ck.InPlace && ck.Project != "" {
			// A project's check runs the project's own commands here: a harness may ask before the
			// first run of this file's content, and again when the file changes.
			h := ck.ProjectHash
			if len(h) > 16 {
				h = h[:16]
			}
			calls = append(calls, subject("check:project:"+h))
		}
	}
	return agenttool.Facts{Calls: calls}
}

type statusArgs struct {
	Dir   string `json:"dir,omitempty" desc:"Give only the checks at or below this directory, relative to the root"`
	Stamp string `json:"stamp,omitempty" desc:"Set by the harness; leave it out"`
}

func (e *Engine) checkTool() agenttool.Tool {
	late := ""
	switch {
	case e.o.find != nil:
		late = "\ncheck_status with a dir finds the checks of a project not listed."
	case e.o.Late:
		late = "\nChecks derived from the place's ecosystems are added when the place is made; check_status lists every check."
	}
	return tool(ToolCheck, e.o.Intro+e.list()+late,
		func(ctx context.Context, a checkArgs) (agenttool.Result, error) {
			if _, ok := e.get(a.Name); !ok {
				return failed(fmt.Errorf("no check named %q; the checks are: %s", a.Name, strings.Join(e.Names(), ", ")))
			}
			if e.o.Live != nil {
				if err := e.o.Live(); err != nil {
					return failed(err)
				}
			}
			return agenttool.RunAsTaskFunc(agenttool.ContextWithTaskAbout(ctx, ToolCheck+" "+a.Name), func(tctx context.Context) (agenttool.Result, error) {
				if e.o.Hold != nil {
					defer e.o.Hold()()
				}
				return e.run(tctx, a.Name)
			}, runningAs(ToolCheck))
		},
		func(a checkArgs) agenttool.Facts { return e.facts("run", a.Name) })
}

func (e *Engine) statusTool() agenttool.Tool {
	finds := ""
	if e.o.find != nil {
		finds = " A dir also finds the checks of a project not listed."
	}
	return tool(ToolCheckStatus,
		"Report each check's last run (its number, state and tree), whether it is running, and whether the tree now is the tree that run was of (tree_is_run: true, false or unknown). done lists the checks whose last run passed and whose tree is still that run's. Naming the tree costs a hash of every changed and untracked file; past a time bound, or where there is no way to name it, the answer is unknown, never true. With more than "+strconv.Itoa(maxListed)+" checks, only those that ran or were tried are given in full, and the rest by name in not_run; dir gives in full those of a directory."+finds,
		func(ctx context.Context, a statusArgs) (agenttool.Result, error) {
			if e.o.Live != nil {
				if err := e.o.Live(); err != nil {
					return failed(err)
				}
			}
			return done(e.checkStatus(ctx, a.Dir), nil)
		},
		func(a statusArgs) agenttool.Facts {
			// The directory is named, so a rule can hold what a find reads.
			dir := a.Dir
			if dir != "" {
				dir = one(path.Clean(dir))
			}
			return e.facts("status", dir)
		})
}

func (e *Engine) outputTool() agenttool.Tool {
	return tool(ToolCheckOutput,
		"Read a command's output from a kept run of a check, by byte range: the run's number from a check result, the step (build or run), the command's index and an offset. A run that is no longer kept is answered as expired.",
		func(ctx context.Context, a outputArgs) (agenttool.Result, error) {
			return e.checkOutput(a)
		},
		func(outputArgs) agenttool.Facts { return e.facts("output", "") })
}

// run runs the check name and records its outcome.
func (e *Engine) run(ctx context.Context, name string) (agenttool.Result, error) {
	// Begun under the lock a drop takes, so that a check that runs is not dropped.
	e.mu.RLock()
	ck, ok := e.checks[name]
	e.st.begin(name)
	e.mu.RUnlock()
	defer e.st.finish(name)
	if !ok {
		return failed(fmt.Errorf("no check named %q; check_status with its directory finds it again", name))
	}
	if err := e.servicesExist(name, ck); err != nil {
		e.st.record(&checkRun{check: name, state: StateRefused, why: err.Error(), plan: ck.RunPlan()}, false)
		return failed(fmt.Errorf("check %s %s: %s", name, StateRefused, err))
	}
	ck.Plan = ck.RunPlan()
	res, err := e.o.Source.Run(ctx, ck.Plan)
	if err != nil {
		state, why := e.explain(err)
		if ctx.Err() != nil && state == StateRefused {
			state, why = StateCancelled, "the run was cancelled; nothing of it is kept"
		}
		e.st.record(&checkRun{check: name, state: state, why: why, plan: ck.Plan}, false)
		return failed(fmt.Errorf("check %s %s: %s", name, state, why))
	}
	r := &checkRun{check: name, plan: ck.Plan, res: res, trees: res.Trees}
	r.definitive, r.notDef = e.o.Definitive(res)
	if r.definitive && ck.NotDefinitive != "" {
		r.definitive, r.notDef = false, ck.NotDefinitive
	}
	r.state, r.why = judge(ck.Plan, res)
	var judged judgement
	installed := !setupFailed(ck, res)
	if installed {
		root := ""
		if e.o.Root != nil {
			root = e.o.Root()
		}
		var links map[string]string
		if e.o.links != nil {
			links = e.o.links(ck)
		}
		r.tests, r.readNotes, judged = readTests(ck, res, root, links)
	} else {
		e.notInstalled(r, ck, res)
	}
	if res.NoPin && ck.Ecosystem != "" {
		r.readNotes = append(r.readNotes, "the tests were NOT restored: this place has no pin of the person's tree, so the run is over the tree as it is and is not definitive")
	}
	r.readNotes = append(r.readNotes, notFoundNotes(ck.Plan, res, ck.Project != "")...)
	r.ecosystem = ck.Ecosystem
	r.manifests = changedManifests(ck.Manifests, res.Changed)
	r.readNotes = append(r.readNotes, removedNotes(ck.Plan, res.Removed)...)
	// A build that failed is said first, before what holding the run to the list of tests
	// finds: the tests that did not run follow from it.
	built := ""
	if installed {
		built = buildFailure(r, ck, res)
	}
	// Whether the commands failed, before the run is held to the list of tests.
	exited := r.state == StateFailed
	before := r.why
	e.applyExpect(r, ck, judged, built != "")
	if built != "" {
		if r.why != before {
			built += "; " + r.why
		}
		r.why = built
	}
	if r.tests != nil {
		switch {
		case r.state == StatePassed && r.tests.Failed > 0:
			// A reader that reports failed tests fails the check, whatever the exit status.
			r.state = StateFailed
			r.why = fmt.Sprintf("the commands exited 0 but the output reports %d failed tests", r.tests.Failed) + r.tests.firstFailure(r.ecosystem)
		case exited && r.tests.Failed == 0 && r.tests.Passed > 0:
			r.readNotes = append(r.readNotes, "the output reports no failed test but the run failed; the exit's verdict stands: failed")
		}
	}
	e.unreached(r, ck, res.Changed)
	e.mu.Lock()
	if !e.told[name] {
		e.told[name] = true
		r.readNotes = append(r.readNotes, ck.Notes...)
	}
	e.mu.Unlock()
	e.st.record(r, true)
	return done(e.checkResult(r), nil)
}

// notInstalled says that the setup failed. What the run step printed is of a place without
// the dependencies: it says nothing of the tests, and none of them is said to be missing. A
// lockfile that does not hold what package.json asks for is the tree's own fault; any other
// failure leaves the tree untried, so the result is not definitive, that reason first.
func (e *Engine) notInstalled(r *checkRun, ck Check, res workspace.RunResult) {
	start, end := installText(ck, res)
	said := "the dependencies could not be installed (" + r.why + "), so the tests are not judged"
	if lockfileBehind(start + "\n" + end) {
		r.why = said + ": the lockfile is not in step with package.json, which is the tree's own fault; the start of what the install printed is in notes"
		r.readNotes = []string{"the start of what the install printed:\n" + clean.Block(clipStart(start, maxFailureOutput))}
		return
	}
	r.why = said + "; the end of the install's output is in notes"
	if end != "" {
		r.readNotes = []string{"the end of what the install printed:\n" + clean.Block(end)}
	}
	reason := uninstalledReason(end)
	if !r.definitive {
		reason += "; " + r.notDef
	}
	r.definitive, r.notDef = false, reason
}

// unreached says, for a Node check, each package.json that changed since the start, or
// appeared, and is a manifest of no check: no check was made from it, so a pass does not
// say its tests ran.
func (e *Engine) unreached(r *checkRun, ck Check, changed []string) {
	if ck.Ecosystem != "typescript" {
		return
	}
	checks, _ := e.snapshot()
	known := map[string]bool{}
	for _, c := range checks {
		for _, m := range c.Manifests {
			known[m] = true
		}
	}
	var found []string
	for _, p := range changed {
		if path.Base(p) == "package.json" && !known[p] && !slices.Contains(strings.Split(p, "/"), "node_modules") {
			found = append(found, strconv.Quote(one(p))+": no check was made from it: its tests may not run")
		}
	}
	if more := len(found) - maxUnreachedShown; more > 0 {
		found = append(found[:maxUnreachedShown], fmt.Sprintf("%d more package.json files have no check made from them", more))
	}
	for _, f := range found {
		r.readNotes = append(r.readNotes, f)
		if r.state == StatePassed {
			r.doubt(f)
		}
	}
}

// doubt makes r not definitive for why, after the reasons it has already.
func (r *checkRun) doubt(why string) {
	if r.definitive {
		r.definitive, r.notDef = false, why
	} else if !strings.Contains(r.notDef, why) {
		r.notDef += "; " + why
	}
}

// --- the tool plumbing, as package box's lifecycle tools have it ---

func tool[A any](name, desc string, run func(context.Context, A) (agenttool.Result, error), facts func(A) agenttool.Facts) agenttool.Tool {
	schema, err := agenttool.SchemaFor[A]()
	if err != nil {
		panic(fmt.Sprintf("check: schema of %s: %v", name, err))
	}
	fields := jsonFields(reflect.TypeFor[A]())
	opts := []agenttool.Option{agenttool.WithFacts(func(_ context.Context, raw json.RawMessage) (agenttool.Facts, error) {
		a, err := decode[A](raw, fields)
		if err != nil {
			return agenttool.Facts{}, err
		}
		return facts(a), nil
	})}
	return agenttool.NewFunc(name, desc, schema, func(ctx context.Context, c agenttool.Call) (agenttool.Result, error) {
		a, err := decode[A](c.Args, fields)
		if err != nil {
			return agenttool.Result{}, err
		}
		return run(ctx, a)
	}, opts...)
}

func decode[A any](raw json.RawMessage, fields []string) (A, error) {
	var a A
	if len(bytes.TrimSpace(raw)) == 0 {
		raw = json.RawMessage("{}")
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) == nil {
		for _, k := range slices.Sorted(maps.Keys(m)) {
			for _, f := range fields {
				if k != f && strings.EqualFold(k, f) {
					return a, fmt.Errorf("argument %q is %q in another case; write it once, as %q", k, f, f)
				}
			}
			if !slices.Contains(fields, k) {
				return a, fmt.Errorf("argument %q is not one this tool takes", k)
			}
		}
	}
	if err := json.Unmarshal(raw, &a); err != nil {
		return a, fmt.Errorf("invalid arguments: %w", err)
	}
	return a, nil
}

func jsonFields(t reflect.Type) []string {
	var out []string
	for i := range t.NumField() {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		switch name {
		case "-":
			continue
		case "":
			name = f.Name
		}
		out = append(out, name)
	}
	return out
}

func done(v any, err error) (agenttool.Result, error) {
	if err != nil {
		return failed(err)
	}
	b, err := json.Marshal(v)
	if err != nil {
		return agenttool.Result{}, err
	}
	return agenttool.Text(string(b)), nil
}

func failed(err error) (agenttool.Result, error) { return agenttool.Text(err.Error()), err }

func runningAs(tool string) func(agenttool.Task) agenttool.Result {
	return func(t agenttool.Task) agenttool.Result {
		return agenttool.Text(fmt.Sprintf("%s is running as task %s. Its result comes to you by itself as a message when it ends; go on with other work.", tool, t.ID()))
	}
}

func subject(s string) agenttool.FactCall {
	a, _ := json.Marshal(map[string]string{"subject": s})
	return agenttool.FactCall{Args: a, Text: s}
}

// SetID and SetVersion identify the check set: check, check_status
// and check_output, offered to the model beside fetch when the maker can run
// plans and name trees and the config names a check.
const (
	SetID      = "workspace-mcp/check"
	SetVersion = "1"
)

// The check set's tools' names.
const (
	ToolCheck       = "check"
	ToolCheckStatus = "check_status"
	ToolCheckOutput = "check_output"
)

// The states of a check's last run.
const (
	StateRunning   = "running"
	StatePassed    = "passed"
	StateFailed    = "failed"
	StateRefused   = "refused"
	StateCancelled = "cancelled"
)

const (
	// defaultClipBytes is how much of a command's output a check's result
	// carries, when Options.ClipBytes is zero: the end of it.
	defaultClipBytes = 4 << 10
	// MaxOutputRead is the most check_output answers in one call, and its
	// default.
	MaxOutputRead = 16 << 10
	// maxDescription bounds a check's description, which the tool descriptions
	// and the place statement repeat.
	maxDescription = 200
	// maxRemembered is how many runs the session keeps the record of, so that
	// a long session's memory is bounded; an older run is expired.
	maxRemembered = 64
)

// checkNameRE is the names a check may have.
var checkNameRE = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,39}$`)

// Check is one named check of a box's config: a plan the maker runs over a
// snapshot of the place, and whether the box refuses writes to the paths the
// plan restores.
type Check struct {
	// Plan is what the maker runs. Its paths are relative to the location.
	Plan workspace.Plan `json:"plan"`
	// RefuseWrites refuses the write and edit tools a path the plan's Restore
	// patterns name, saying the check restores it.
	RefuseWrites bool `json:"refuse_writes,omitempty"`
	// Description is one line the tool descriptions and the place statement give
	// the model.
	Description string `json:"description,omitempty"`
	// Reader names the reader of the run step's output (agentecosystem's reader package:
	// exit, go-test-json, cargo-test, js-test, pytest, tap or junit). Empty is exit: the status judges and no tests are
	// read. The reader runs in this process, outside the place, over what project code wrote.
	Reader string `json:"reader,omitempty"`
	// Services are the names of the services (the box config's compose file) the run
	// gets its own instances of, reachable by name from its commands. They are named
	// here and not inside plan: plan.services in a config is refused, so there is one place
	// to say it. A made place can start them; a check in place cannot, and is refused.
	Services []string `json:"services,omitempty"`

	// Ecosystem and Origin are set on a check derived from a project's ecosystem: its
	// name (go) and the words that say where it comes from; Notes are what the derivation
	// says of its width. They are not config.
	Ecosystem string `json:"-"`
	Origin    string `json:"-"`
	// Expect are the tests the person's test files declare when the check was derived: a
	// pass needs each of them reported as run. ExpectNotes say what the list leaves out, or
	// why there is none; Manifests are the files whose change is put in front of the result.
	Expect      []checks.Expected `json:"-"`
	ExpectNotes []string          `json:"-"`
	Manifests   []string          `json:"-"`
	// InPlace says a derived check runs in place, so that its run claims check:derived.
	InPlace bool     `json:"-"`
	Notes   []string `json:"-"`
	// Setup is how many of the plan's first build commands are the ecosystem's setup,
	// which installs the dependencies: one that fails is said to be that and nothing the run
	// step printed is read; the failure is not definitive, unless the lockfile is what is
	// wrong. Unproven are the ecosystem's reasons why a pass is not
	// definitive, whatever ran; each is said in the result.
	Setup    int      `json:"-"`
	Unproven []string `json:"-"`
	// Found is "<dir>:<kind>" for a derived check found when its directory was asked
	// about, "." the root.
	Found string `json:"-"`
	// Project is the path of the workspace.md the check comes from ("" for a check that
	// does not come from one), and ProjectHash that file's SHA-256. NotDefinitive, when set,
	// is why a run of this check is never definitive, whatever the source says.
	Project       string `json:"-"`
	ProjectHash   string `json:"-"`
	NotDefinitive string `json:"-"`
}

// RunPlan is the plan the source runs for the check: its plan with the check's services.
func (c Check) RunPlan() workspace.Plan {
	p := c.Plan
	p.Services = slices.Clone(c.Services)
	return p
}

// servicesExist is nil when every service the check names is a service of the place, or the
// place's services are not known; else the fixed sentence that names the service and the
// services there are.
func (e *Engine) servicesExist(name string, ck Check) error {
	if len(ck.Services) == 0 || e.o.Services == nil {
		return nil
	}
	have, known := e.o.Services()
	if !known {
		return nil
	}
	for _, s := range ck.Services {
		if !slices.Contains(have, s) {
			return fmt.Errorf("the check names service %q, which this place does not have; %s", clean.Text(s), servicesAre(have))
		}
	}
	return nil
}

// servicesAre is the sentence that lists the services a place has.
func servicesAre(have []string) string {
	if len(have) == 0 {
		return "this place has no services"
	}
	names := make([]string, len(have))
	for i, h := range have {
		names[i] = clean.Text(h)
	}
	return "its services: " + strings.Join(names, ", ")
}

// CheckChecks reports the first fault of a config's checks: a name outside
// [a-z][a-z0-9_-]{0,39}, a plan that does not Check, a restore pattern the
// maker's grammar refuses, a check that refuses writes but restores nothing, or
// a description that is not one short line.
func CheckChecks(cs map[string]Check) error {
	for _, name := range slices.Sorted(maps.Keys(cs)) {
		ck := cs[name]
		if !checkNameRE.MatchString(name) {
			return fmt.Errorf("check name %q is not [a-z][a-z0-9_-]{0,39}", name)
		}
		if len(ck.Plan.Services) > 0 {
			return fmt.Errorf("check %q: the services of a check go in its own services member, not inside plan", name)
		}
		if err := ck.RunPlan().Check(); err != nil {
			return fmt.Errorf("check %q: %w", name, err)
		}
		ps, err := parseRestore(name, ck.Plan.Restore)
		if err != nil {
			return err
		}
		if ck.RefuseWrites && len(ps) == 0 {
			return fmt.Errorf("check %q refuses writes but restores no path", name)
		}
		if ck.Reader != "" && !slices.Contains(reader.Names(), ck.Reader) {
			return fmt.Errorf("check %q: reader %q is not one of %s", name, ck.Reader, strings.Join(reader.Names(), ", "))
		}
		if len(ck.Description) > maxDescription || strings.ContainsAny(ck.Description, "\r\n\x00") {
			return fmt.Errorf("check %q: the description is one line of at most %d bytes", name, maxDescription)
		}
	}
	return nil
}

// parseRestore parses a check's restore patterns with the root's grammar.
func parseRestore(name string, pats []string) ([]workspace.RestorePattern, error) {
	out := make([]workspace.RestorePattern, 0, len(pats))
	for _, p := range pats {
		q, err := workspace.ParseRestore(p)
		if err != nil {
			return nil, fmt.Errorf("check %q restore pattern: %w", name, err)
		}
		out = append(out, q)
	}
	return out, nil
}

// checkRun is one run of a check, or the refusal or cancel that ended an
// attempt (number 0).
type checkRun struct {
	check  string
	number int
	state  string
	why    string
	trees  []workspace.RepoTree
	res    workspace.RunResult
	plan   workspace.Plan
	at     time.Time
	seq    int // the order attempts were recorded in
	// definitive says whether the run's result is proof of the tree it names, and
	// notDef says why not when it is not: every result that reports the run says it.
	definitive bool
	notDef     string
	// tests is what the check's reader made of the run step's output; nil with the exit
	// reader. readNotes are ours: how the reader and the status disagree, or failed.
	tests     *Tests
	readNotes []string
	// ecosystem is the derived check's, and manifests the ecosystem's manifests (go.mod,
	// go.sum) the run found changed since the start.
	ecosystem string
	manifests []string
}

// checkState is the session's record of its checks. For each check it keeps
// the last run (numbered, passed or failed) and the last attempt that made no
// run (refused or cancelled) apart, so an attempt that made no run does not
// erase what the last run showed.
type checkState struct {
	mu          sync.Mutex
	counter     int
	seq         int
	lastRun     map[string]*checkRun
	lastAttempt map[string]*checkRun
	inflight    map[string]int
	runs        map[int]*checkRun // the runs the session remembers
}

func newCheckState() *checkState {
	return &checkState{lastRun: map[string]*checkRun{}, lastAttempt: map[string]*checkRun{}, inflight: map[string]int{}, runs: map[int]*checkRun{}}
}

// record keeps r: a run (numbered) as its check's last run, and gives it the
// next run number; any other attempt as its check's last attempt.
func (st *checkState) record(r *checkRun, numbered bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.seq++
	r.seq, r.at = st.seq, time.Now().UTC()
	if numbered {
		st.counter++
		r.number = st.counter
		st.runs[r.number] = r
		delete(st.runs, r.number-maxRemembered)
		st.lastRun[r.check] = r
		return
	}
	st.lastAttempt[r.check] = r
}

// snapshot copies the state a reader needs, under the lock.
func (st *checkState) snapshot() (last, attempt map[string]*checkRun, running map[string]bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	last, attempt, running = map[string]*checkRun{}, map[string]*checkRun{}, map[string]bool{}
	maps.Copy(last, st.lastRun)
	maps.Copy(attempt, st.lastAttempt)
	for k, n := range st.inflight {
		if n > 0 {
			running[k] = true
		}
	}
	return last, attempt, running
}

func (st *checkState) run(n int) (r *checkRun, counter int) {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.runs[n], st.counter
}

func (st *checkState) begin(name string) {
	st.mu.Lock()
	st.inflight[name]++
	st.mu.Unlock()
}

func (st *checkState) finish(name string) {
	st.mu.Lock()
	st.inflight[name]--
	st.mu.Unlock()
}

type checkArgs struct {
	Name  string `json:"name" desc:"The check to run, one of the configured names"`
	Stamp string `json:"stamp,omitempty" desc:"Set by the harness; leave it out"`
}

type outputArgs struct {
	Run     runNumber `json:"run" desc:"The run's number, \"run\" in the check's result; not a task's id"`
	Step    string    `json:"step" desc:"build or run"`
	Command int       `json:"command" desc:"The command's index in the step, from 0"`
	Offset  int64     `json:"offset,omitempty" desc:"The byte to start at"`
	Limit   int       `json:"limit,omitempty" desc:"The most bytes to read; the default and the most is 16384"`
	Stamp   string    `json:"stamp,omitempty" desc:"Set by the harness; leave it out"`
}

// runNumber is the number of a run in a call's arguments. A model that has the id
// of the task its check became tends to give that, so it is told where the number
// is: by the facts claim, which a harness asks for before a schema is looked at.
type runNumber int

func (n *runNumber) UnmarshalJSON(b []byte) error {
	var v int
	if err := json.Unmarshal(b, &v); err != nil {
		return fmt.Errorf("run is the run's number, not %s: the check's result has it as \"run\", and check_status gives the number of each check's last run", clipJSON(b))
	}
	*n = runNumber(v)
	return nil
}

func clipJSON(b []byte) string {
	if len(b) > 64 {
		return "that"
	}
	return string(b)
}

// judge is the state a run ended in and, for a failure, which command and
// why: passed only when each step the plan has ran and every command of it
// ran and exited zero within the bounds.
func judge(p workspace.Plan, r workspace.RunResult) (state, why string) {
	for _, st := range []struct {
		name string
		want []workspace.PlanCommand
		got  workspace.StepResult
	}{{"build", p.Build, r.Build}, {"run", p.Run, r.Run}} {
		if len(st.want) == 0 {
			continue
		}
		if !st.got.Ran {
			return StateFailed, "the " + st.name + " step did not run"
		}
		for i, c := range st.want {
			var got workspace.CommandResult
			if i < len(st.got.Commands) {
				got = st.got.Commands[i]
			}
			prog := "command"
			if len(c.Argv) > 0 {
				prog = c.Argv[0]
			}
			at := fmt.Sprintf("%s command %d (%s)", st.name, i, prog)
			switch {
			case !got.Ran:
				return StateFailed, at + " did not run"
			case got.TimedOut:
				return StateFailed, at + " timed out"
			case got.Overflow:
				return StateFailed, at + " passed the output bound"
			case got.Exit != 0:
				return StateFailed, fmt.Sprintf("%s exited %d", at, got.Exit)
			}
		}
	}
	return StatePassed, ""
}

// explain is the state and the sentence a maker's error from Run becomes. The
// maker's own words are never shown: a known sentinel gets a sentence of ours
// that says what would clear it, and anything else one fixed sentence with a
// reference, under which the maker's full text goes to OnError (the server's
// own log), because it may name host paths the model cannot open.
func (e *Engine) explain(err error) (state, why string) {
	switch {
	case errors.Is(err, context.Canceled):
		return StateCancelled, "the run was cancelled; nothing of it is kept"
	case errors.Is(err, context.DeadlineExceeded):
		return StateCancelled, "the time allowed for the call ran out; nothing of the run is kept; call check again"
	case errors.Is(err, workspace.ErrTooManyPlaces):
		return StateRefused, "the maker already holds as many places as its cap allows; end one (sweep removes places a crashed run left) and call check again"
	case errors.Is(err, workspace.ErrNoPin):
		return StateRefused, "this place has no pin of the person's tree to restore from or build a baseline at, such as a place resumed from a branch; make a place from the person's own tree"
	case errors.Is(err, workspace.ErrNotDerivable):
		return StateRefused, "this place cannot be snapshotted (it is in mode rw, not running, made before pins were kept, or being returned); make a clone-mode place"
	case errors.Is(err, workspace.ErrNoTreeName):
		return StateRefused, "this place was made before the maker recorded ignore rules, so its tree has no name and it cannot be checked; make a new place"
	case errors.Is(err, workspace.ErrTreeTooLarge):
		return StateRefused, "naming the place's tree took longer than the maker's time bound; ignore or remove large untracked files and call check again"
	}
	var have []string
	var known bool
	if e.o.Services != nil {
		have, known = e.o.Services()
	}
	if text, ok := ServiceSentences(err, have, known); ok {
		return StateRefused, text
	}
	ref := NewRef()
	if e.o.OnError != nil {
		e.o.OnError(ref, err)
	}
	return StateRefused, "the maker could not run the check (reference " + ref + "); the details are in the server's log, which the person can read"
}

func NewRef() string {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "noref"
	}
	return hex.EncodeToString(b[:])
}

// knownNotes are the forms of the notes agentworkspace's checkout writes to a
// RunResult that a result may carry. Anything else is dropped and counted: a
// note is the maker's free text and may name a host path.
var knownNotes = []*regexp.Regexp{
	regexp.MustCompile(`^the directory is not a git repository, so the run has no tree name$`),
	regexp.MustCompile(`^the repository's configuration would run a program or move its work tree, so the run has no tree name$`),
	regexp.MustCompile(`^the run has no tree name: the tree could not be named$`),
	regexp.MustCompile(`^the run has no tree name: its commands are in several repositories: [^/\x00-\x1f][^\x00-\x1f]*$`),
	regexp.MustCompile(`^[^/\x00-\x1f][^\x00-\x1f]* (is not in a git repository|is ignored by its repository), so the run has no tree name$`),
	regexp.MustCompile(`^the place was made before trees had names, so the run has no tree name$`),
	regexp.MustCompile(`^[^/\x00-\x1f][^\x00-\x1f]* has no tree name: its exclude rules are over the \d+ bytes the maker records$`),
	regexp.MustCompile(`^the baseline build did not finish cleanly: (command \d+ exited -?\d+|its output passed the bound|it timed out|its exit statuses are not known|\d+ commands did not run)(, (command \d+ exited -?\d+|its output passed the bound|it timed out|its exit statuses are not known|\d+ commands did not run))*; what was built is kept$`),
	regexp.MustCompile(`^the build container ended during build command \d+, so the commands after it did not run$`),
	regexp.MustCompile(`^the build step changed what the plan restores or removes: \d+ put back or removed again before the run step: [^/\x00-\x1f][^\x00-\x1f]*$`),
	regexp.MustCompile(`^the plan's time was spent in the build step, so the run step did not run$`),
	regexp.MustCompile(`^the output of \{out\} was dropped because the place ended$`),
	regexp.MustCompile(`^out/[^/\x00-\x1f][^\x00-\x1f]* (is not a regular file, so it was not kept|could not be opened, so it was not kept|would pass the \d+ bytes kept in all, so it was not kept)$`),
}

// MaxNoteBytes bounds each note a result passes.
const MaxNoteBytes = 300

// PlainNote says whether a note has no control character, no DEL and no bidi
// control (U+202A to U+202E, U+2066 to U+2069), which could reorder or hide
// what a model or a person reads.
func PlainNote(n string) bool {
	return !strings.ContainsFunc(n, func(r rune) bool {
		return r < 0x20 || r == 0x7f || (r >= 0x202a && r <= 0x202e) || (r >= 0x2066 && r <= 0x2069)
	})
}

// ClipNote cuts a note to MaxNoteBytes at a rune boundary, with a marker.
func ClipNote(n string) string {
	if len(n) <= MaxNoteBytes {
		return n
	}
	cut := MaxNoteBytes
	for cut > 0 && !utf8.RuneStart(n[cut]) {
		cut--
	}
	return n[:cut] + fmt.Sprintf(" [%d more bytes not shown]", len(n)-cut)
}

// KeepNotes are the notes of a run a result may carry (each clipped), and how
// many were dropped: the ones that are not of a form the maker writes, or are
// not plain text.
func KeepNotes(notes []string) (kept []string, dropped int) {
	for _, n := range notes {
		if PlainNote(n) && slices.ContainsFunc(knownNotes, func(re *regexp.Regexp) bool { return re.MatchString(n) }) {
			kept = append(kept, ClipNote(n))
		} else {
			dropped++
		}
	}
	return kept, dropped
}

// cmdOut is one command of a step as a result gives it.
type cmdOut struct {
	Argv     []string `json:"argv"`
	Dir      string   `json:"dir,omitempty"`
	Ran      bool     `json:"ran"`
	Exit     int      `json:"exit"`
	TimedOut bool     `json:"timed_out,omitempty"`
	Overflow bool     `json:"overflow,omitempty"`
	Bytes    int64    `json:"bytes,omitempty"`
	Output   string   `json:"output,omitempty"`
}

type stepOut struct {
	Ran      bool     `json:"ran"`
	Commands []cmdOut `json:"commands,omitempty"`
}

// Report is a check's result.
type Report struct {
	Check         string               `json:"check"`
	Run           int                  `json:"run"`
	State         string               `json:"state"`
	Why           string               `json:"why,omitempty"`
	Definitive    bool                 `json:"definitive"`
	NotDefinitive string               `json:"not_definitive,omitempty"`
	Trees         []workspace.RepoTree `json:"trees,omitempty"`
	Covers        string               `json:"covers"`
	Restored      []string             `json:"restored,omitempty"`
	Removed       []string             `json:"removed,omitempty"`
	Changed       []string             `json:"changed,omitempty"`
	Unsplit       bool                 `json:"unsplit,omitempty"`
	NoPin         bool                 `json:"no_pin,omitempty"`
	Notes         []string             `json:"notes,omitempty"`
	NotesDropped  int                  `json:"notes_dropped,omitempty"`
	KeptRuns      int                  `json:"kept_runs"`
	// Tests is what the check's reader read of the run step's output; absent with the exit
	// reader. The verdict is the exit's.
	Tests *Tests `json:"tests,omitempty"`
	// Services are the run's own instances of the services the check names: fresh for each
	// run and shared by the commands of that run, as the run steps left them. A service that was not ready at the end has a line in Notes.
	Services []ServiceOut `json:"services,omitempty"`
	Steps    steps        `json:"steps"`
}

// ServiceOut is one service of a run: its state when the run steps ended, and how it
// ended when it did.
type ServiceOut struct {
	Name        string `json:"name"`
	State       string `json:"state"`
	ExitCode    *int   `json:"exit_code,omitempty"`
	OutOfMemory bool   `json:"out_of_memory,omitempty"`
}

// serviceOuts are a run's services as a result gives them, with the notes for those that
// were not ready at the end. What a service chose (its name) is cleaned.
func serviceOuts(list []workspace.ServiceStatus) ([]ServiceOut, []string) {
	var out []ServiceOut
	var notes []string
	for _, s := range list {
		o := ServiceOut{Name: clean.Text(s.Name), State: clean.Text(string(s.State)), ExitCode: s.ExitCode, OutOfMemory: s.OutOfMemory}
		out = append(out, o)
		if s.State == workspace.ServiceStateReady {
			continue
		}
		text := "service " + o.Name
		switch {
		case s.State == workspace.ServiceStateEnded && s.ExitCode != nil:
			text += fmt.Sprintf(" ended during the run (exit %d)", *s.ExitCode)
		case s.State == workspace.ServiceStateEnded:
			text += " ended during the run"
		default:
			text += " was " + o.State + " at the end of the run"
		}
		if s.OutOfMemory {
			text += ", out of memory"
		}
		notes = append(notes, text)
	}
	return out, notes
}

// steps are a run's two steps.
type steps struct {
	Build stepOut `json:"build"`
	Run   stepOut `json:"run"`
}

// checkResult is r as a result gives it: never a host path, each command's
// output clipped to its end.
func (e *Engine) checkResult(r *checkRun) Report {
	definitive, why := r.definitive, r.notDef
	out := Report{
		Definitive: definitive,
		Check:      r.check, Run: r.number, State: r.state, Why: r.why,
		Trees: r.trees, Covers: e.o.Covers,
		Restored: r.res.Restored, Removed: r.res.Removed, Changed: r.res.Changed,
		Unsplit: r.res.Unsplit, NoPin: r.res.NoPin, KeptRuns: e.o.KeptRuns,
	}
	if !definitive {
		out.NotDefinitive = why
	}
	out.Notes, out.NotesDropped = KeepNotes(r.res.Notes)
	out.Notes = append(out.Notes, r.readNotes...)
	if len(r.manifests) > 0 {
		out.Notes = append(manifestNotes(r.manifests), out.Notes...)
	}
	out.Tests = r.tests
	var svcNotes []string
	out.Services, svcNotes = serviceOuts(r.res.Services)
	out.Notes = append(out.Notes, svcNotes...)
	clip := e.o.ClipBytes
	step := func(name string, want []workspace.PlanCommand, got workspace.StepResult) stepOut {
		so := stepOut{Ran: got.Ran}
		for i, c := range want {
			var g workspace.CommandResult
			if i < len(got.Commands) {
				g = got.Commands[i]
			}
			co := cmdOut{Argv: c.Argv, Dir: c.Dir, Ran: g.Ran, TimedOut: g.TimedOut, Overflow: g.Overflow, Bytes: g.Bytes}
			if g.Ran && !g.TimedOut && !g.Overflow {
				co.Exit = g.Exit
			}
			if g.Output != "" {
				co.Output = tailOutput(r.res.Dir, g.Output, clip, r.number, name, i)
			}
			so.Commands = append(so.Commands, co)
		}
		return so
	}
	out.Steps.Build = step("build", r.plan.Build, r.res.Build)
	out.Steps.Run = step("run", r.plan.Run, r.res.Run)
	return out
}

// tailOutput is the end of a command's kept output, at most clip bytes, with a
// marker saying what was cut.
func tailOutput(dir, output string, clip, run int, step string, cmd int) string {
	f, size, err := openKept(dir, output)
	if err != nil {
		return "[the output is not readable]"
	}
	defer f.Close()
	start := int64(0)
	if size > int64(clip) {
		start = size - int64(clip)
	}
	buf := make([]byte, size-start)
	n, err := f.ReadAt(buf, start)
	if err != nil && !errors.Is(err, io.EOF) {
		return "[the output is not readable]"
	}
	buf = buf[:n]
	// The cut may fall inside a rune: begin at the next rune.
	skip := 0
	for skip < len(buf) && skip < utf8.UTFMax && !utf8.RuneStart(buf[skip]) && start > 0 {
		skip++
	}
	text := strings.ToValidUTF8(string(buf[skip:]), "\uFFFD")
	if cut := start + int64(skip); cut > 0 {
		text = fmt.Sprintf("[%d bytes cut from the start; check_output run %d step %s command %d reads the rest]\n%s", cut, run, step, cmd, text)
	}
	return text
}

var (
	errExpired    = errors.New("the run's output is no longer kept")
	errUnreadable = errors.New("the output is not a regular file the run kept")
)

// openKept opens a command's output file, which lies in the run's directory dir
// on the host: through an os.Root on dir, never following a link at the file,
// without blocking on a FIFO, and only when it is a regular file. It returns
// the file and its size.
func openKept(dir, output string) (*os.File, int64, error) {
	if dir == "" || output == "" {
		return nil, 0, errExpired
	}
	rel, err := filepath.Rel(dir, output)
	if err != nil || !filepath.IsLocal(rel) {
		return nil, 0, errUnreadable
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, 0, errExpired
	}
	defer root.Close()
	f, err := root.OpenFile(rel, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, 0, errExpired
		}
		return nil, 0, errUnreadable
	}
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		f.Close()
		return nil, 0, errUnreadable
	}
	return f, st.Size(), nil
}

// OutputRead is check_output's result.
type OutputRead struct {
	// Definitive and NotDefinitive are the run's: what is read here is the output of
	// a run that is proof of its tree only when Definitive is true.
	Definitive    bool     `json:"definitive"`
	NotDefinitive string   `json:"not_definitive,omitempty"`
	Run           int      `json:"run"`
	Check         string   `json:"check,omitempty"`
	Step          string   `json:"step,omitempty"`
	Command       int      `json:"command"`
	Argv          []string `json:"argv,omitempty"`
	Expired       bool     `json:"expired,omitempty"`
	Why           string   `json:"why,omitempty"`
	Offset        int64    `json:"offset"`
	Size          int64    `json:"size"`
	NextOffset    int64    `json:"next_offset"`
	EOF           bool     `json:"eof"`
	Output        string   `json:"output"`
}

// checkOutput reads a byte range of a command's kept output.
func (e *Engine) checkOutput(a outputArgs) (agenttool.Result, error) {
	if a.Step != "build" && a.Step != "run" {
		return failed(errors.New(`step is "build" or "run"`))
	}
	if a.Offset < 0 || a.Limit < 0 || a.Command < 0 {
		return failed(errors.New("command, offset and limit are not negative"))
	}
	limit := a.Limit
	if limit == 0 || limit > MaxOutputRead {
		limit = MaxOutputRead
	}
	run := int(a.Run)
	r, counter := e.st.run(run)
	if run <= 0 || run > counter {
		return failed(fmt.Errorf("this session has made no run numbered %d", run))
	}
	res := OutputRead{Run: run, Step: a.Step, Command: a.Command, Offset: a.Offset}
	if r != nil {
		res.Definitive, res.NotDefinitive = r.definitive, r.notDef
	} else {
		res.Definitive, res.NotDefinitive = e.o.Definitive(workspace.RunResult{})
	}
	expired := func(why string) (agenttool.Result, error) {
		res.Expired, res.Why = true, why
		return done(res, nil)
	}
	ended := false
	if e.o.Open != nil {
		var err error
		if ended, err = e.o.Open(); err != nil {
			return failed(err)
		}
	}
	switch {
	case r == nil || run <= counter-e.o.KeptRuns:
		return expired("the maker keeps only the last runs, and this one is older")
	case ended:
		return expired("the place has ended")
	}
	res.Check = r.check
	want, got := r.plan.Run, r.res.Run
	if a.Step == "build" {
		want, got = r.plan.Build, r.res.Build
	}
	if a.Command >= len(want) {
		return failed(fmt.Errorf("the %s step of run %d has %d commands", a.Step, a.Run, len(want)))
	}
	res.Argv = want[a.Command].Argv
	if a.Command >= len(got.Commands) || got.Commands[a.Command].Output == "" {
		return failed(errors.New("that command did not run, so it has no output"))
	}
	f, size, err := openKept(r.res.Dir, got.Commands[a.Command].Output)
	switch {
	case errors.Is(err, errExpired):
		return expired("the run's output is no longer kept")
	case err != nil:
		return failed(err)
	}
	defer f.Close()
	res.Size = size
	if a.Offset >= size {
		res.NextOffset, res.EOF = size, true
		return done(res, nil)
	}
	buf := make([]byte, min(int64(limit), size-a.Offset))
	n, err := f.ReadAt(buf, a.Offset)
	if err != nil && !errors.Is(err, io.EOF) {
		return failed(errors.New("the output could not be read"))
	}
	buf = buf[:n]
	// An offset inside a rune begins at the next one; a range that ends inside
	// one stops before it, and next_offset names where to go on.
	lead := 0
	for lead < len(buf) && lead < utf8.UTFMax && !utf8.RuneStart(buf[lead]) && a.Offset > 0 {
		lead++
	}
	buf = buf[lead:]
	res.Offset = a.Offset + int64(lead)
	end := res.Offset + int64(len(buf))
	if end < size {
		for k := 1; k < utf8.UTFMax && k <= len(buf); k++ {
			if utf8.RuneStart(buf[len(buf)-k]) {
				if !utf8.FullRune(buf[len(buf)-k:]) {
					buf = buf[:len(buf)-k]
				}
				break
			}
		}
		end = res.Offset + int64(len(buf))
	}
	res.NextOffset, res.EOF = end, end >= size
	res.Output = strings.ToValidUTF8(string(buf), "\uFFFD")
	return done(res, nil)
}

// statusEntry is one check in check_status.
type statusEntry struct {
	// Expects is how many of the person's tests a derived check holds a run to.
	Expects     int    `json:"expects,omitempty"`
	Check       string `json:"check"`
	Description string `json:"description,omitempty"`
	// Origin says where a check that was not named in the box's config comes from.
	Origin string `json:"origin,omitempty"`
	// Services are the services the check's runs get.
	Services []string `json:"services,omitempty"`
	Running  bool     `json:"running,omitempty"`
	// LastRun is the last run that was made, passed or failed; nil before one.
	LastRun *lastRunInfo `json:"last_run,omitempty"`
	// LastAttempt is the last attempt that made no run (refused or cancelled),
	// only when it is newer than the last run.
	LastAttempt *attemptInfo `json:"last_attempt,omitempty"`
}

type lastRunInfo struct {
	Run           int                  `json:"run"`
	State         string               `json:"state"`
	Why           string               `json:"why,omitempty"`
	Definitive    bool                 `json:"definitive"`
	NotDefinitive string               `json:"not_definitive,omitempty"`
	Trees         []workspace.RepoTree `json:"trees,omitempty"`
	TreeIsRun     string               `json:"tree_is_run"`
	Reason        string               `json:"reason,omitempty"`
	// Tests are the counts and the names of the failing tests of the run, without their output.
	Tests *TestsBrief `json:"tests,omitempty"`
}

type attemptInfo struct {
	State string `json:"state"`
	Why   string `json:"why"`
	At    string `json:"at"`
}

type StatusReport struct {
	// Definitive is false when any last run, or the source when there is none, is
	// not proof of the tree it names; NotDefinitive says why. A pass in done is a
	// proof only when this says so.
	Definitive    bool   `json:"definitive"`
	NotDefinitive string `json:"not_definitive,omitempty"`
	// Covers says what a tree's name covers, and so what tree_is_run can tell.
	Covers string        `json:"covers"`
	Checks []statusEntry `json:"checks"`
	Done   []string      `json:"done"`
	// NotRun names, above maxListed checks, those left out of Checks because
	// nothing of theirs ran or was tried.
	NotRun []string `json:"not_run,omitempty"`
	// Dir is the dir asked for: Checks, Done and Definitive are of the checks at
	// or below it alone.
	Dir string `json:"dir,omitempty"`
	// Note says how to see in full what is only named, or that the report is of the
	// checks at Dir alone.
	Note string `json:"note,omitempty"`
}

// checkStatus compares the place's tree now with each check's last run. An
// attempt that made no run does not change it: done comes from the last runs
// only. With dir, the report is of the checks at or below it.
func (e *Engine) checkStatus(ctx context.Context, dir string) StatusReport {
	var found projectFound
	if dir != "" && e.o.find != nil {
		dir = path.Clean(dir)
		found = e.find(ctx, dir)
	}
	last, attempt, running := e.st.snapshot()
	now := e.o.Source.Tree(ctx)
	rep := StatusReport{Checks: []statusEntry{}, Done: []string{}}
	rep.Covers = e.o.Covers
	rep.Definitive, rep.NotDefinitive = e.o.Definitive(workspace.RunResult{})
	cs, names := e.snapshot()
	short := dir == "" && len(names) > maxListed
	for _, n := range names {
		if dir != "" && !runsUnder(cs[n].Plan, dir) && !(found.dir != "" && runsIn(cs[n].Plan, found.dir)) {
			continue
		}
		r, a := last[n], attempt[n]
		if short && r == nil && a == nil && !running[n] {
			rep.NotRun = append(rep.NotRun, n)
			continue
		}
		ent := statusEntry{Check: n, Description: cs[n].Description, Origin: cs[n].Origin, Services: cs[n].Services, Running: running[n], Expects: countExpected(cs[n].Expect)}
		if r != nil {
			li := &lastRunInfo{Tests: r.tests.brief(r.ecosystem), Run: r.number, State: r.state, Why: r.why, Definitive: r.definitive, NotDefinitive: r.notDef, Trees: r.trees, TreeIsRun: "unknown"}
			if !r.definitive && rep.Definitive {
				rep.Definitive, rep.NotDefinitive = false, r.notDef
			}
			if len(r.trees) == 0 {
				li.Reason = "the run has no tree name"
			} else if trees, err := now(r.plan); err != nil {
				li.Reason = treeReason(err)
			} else {
				li.TreeIsRun = triState(sameTrees(r.trees, trees))
			}
			ent.LastRun = li
			if li.TreeIsRun == "true" && r.state == StatePassed {
				rep.Done = append(rep.Done, n)
			}
		}
		if a != nil && (r == nil || a.seq > r.seq) {
			ent.LastAttempt = &attemptInfo{State: a.state, Why: a.why, At: a.at.Format(time.RFC3339)}
		}
		rep.Checks = append(rep.Checks, ent)
	}
	switch {
	case len(rep.NotRun) > 0:
		rep.Note = "not_run names the checks that have not run or been tried; dir gives in full those at or below a directory"
	case dir != "":
		rep.Dir = clean.Text(dir)
		said := found.notes
		switch {
		case found.dir != "":
			said = append([]string{"done and definitive are of these checks alone"}, said...)
			if found.dir != dir {
				said = append([]string{fmt.Sprintf("the project is in %q", found.dir)}, said...)
			}
		case len(rep.Checks) > 0:
			said = append([]string{"done and definitive are of the checks at or below dir alone"}, said...)
		case len(said) == 0:
			said = []string{fmt.Sprintf("no check runs at or below %q", rep.Dir)}
		}
		rep.Note = strings.Join(said, "; ")
	}
	return rep
}

// runsUnder says whether a command of p runs at or below dir, a directory
// relative to the root. A command with no directory runs at the root.
func runsUnder(p workspace.Plan, dir string) bool {
	dir = path.Clean(dir)
	return slices.ContainsFunc(slices.Concat(p.Build, p.Run), func(c workspace.PlanCommand) bool {
		at := path.Clean(c.Dir) // "." for none
		return dir == "." || at == dir || strings.HasPrefix(at, dir+"/")
	})
}

func triState(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

// treeReason is why the tree could not be named, without the maker's words.
func treeReason(err error) string {
	switch {
	case errors.Is(err, workspace.ErrTreeTooLarge):
		return "the tree is too large to compare in the time allowed"
	case errors.Is(err, tools.ErrTreeTooBig):
		return "the tree is too large to compare: it has more files or bytes than are hashed"
	case errors.Is(err, tools.ErrNotRepo):
		return "the directory is not a git repository, so its tree has no name"
	case errors.Is(err, errSeveralRepos):
		return "the check's commands are now in several repositories, so there is no one tree to compare"
	case errors.Is(err, tools.ErrTreeIgnored):
		return "the repository ignores the check's directory, so its tree has no name"
	case errors.Is(err, tools.ErrTreeWithheld):
		return "the repository's configuration would run a program or move its work tree, so its tree is not named"
	case errors.Is(err, tools.ErrNoGit):
		return "git is not installed where the check runs, so the tree has no name"
	case errors.Is(err, workspace.ErrNoTreeName):
		return "this place has no tree name (it was made before the maker recorded ignore rules)"
	}
	return "the tree could not be named"
}

// sameTrees says whether a and b name the same tree of every repository.
func sameTrees(a, b []workspace.RepoTree) bool {
	if len(a) != len(b) {
		return false
	}
	x, y := slices.Clone(a), slices.Clone(b)
	less := func(p, q workspace.RepoTree) int { return strings.Compare(p.Path, q.Path) }
	slices.SortFunc(x, less)
	slices.SortFunc(y, less)
	return slices.Equal(x, y)
}
