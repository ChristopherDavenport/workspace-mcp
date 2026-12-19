package box

// Machine 1, verified work (agentworkspace's docs/proposals/behaviours.md): the
// checks a box's config names, run by the maker over a snapshot of the place. The
// engine and the three tools (check, check_status, check_output) are package
// check's, shared with serve's in-place checks; what is the box's own is here: the
// maker as the checks' source, the guard that refuses writes to what a check
// restores, what return says of the last runs, and the statement's notes.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"github.com/ChristopherDavenport/agenttool"
	workspace "github.com/ChristopherDavenport/agentworkspace"

	"github.com/ChristopherDavenport/workspace-mcp/check"
	"github.com/ChristopherDavenport/workspace-mcp/language"
	"github.com/ChristopherDavenport/workspace-mcp/toolset"
)

// CheckSetID and CheckSetVersion identify the check set: check, check_status
// and check_output, offered to the model beside fetch when the maker can run
// plans and name trees and the config names a check.
const (
	CheckSetID      = check.SetID
	CheckSetVersion = check.SetVersion
)

// Check is one named check of a box's config: a plan the maker runs over a
// snapshot of the place, and whether the box refuses writes to the paths the
// plan restores.
type Check = check.Check

// CheckChecks reports the first fault of a config's checks (check.CheckChecks).
func CheckChecks(cs map[string]Check) error { return check.CheckChecks(cs) }

// checks is a server's checks, validated: the names in order, the parsed
// restore patterns, and the maker's optional interfaces.
type checks struct {
	byName   map[string]Check
	names    []string
	patterns map[string][]workspace.RestorePattern
	// pins reads what the pin holds, when the maker can: the guard then refuses
	// only a file the person has.
	pins   workspace.PinReader
	runner workspace.PlanRunner
	namer  workspace.TreeNamer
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

// newChecks validates cs. It is nil when the maker cannot run plans and name
// trees, or no check is named, and then the check set is not offered.
func newChecks(m workspace.Maker, cs map[string]Check, kept int, eco bool) (*checks, error) {
	if err := CheckChecks(cs); err != nil {
		return nil, fmt.Errorf("box: %w", err)
	}
	r, okR := m.(workspace.PlanRunner)
	n, okN := m.(workspace.TreeNamer)
	if (len(cs) == 0 && !eco) || !okR || !okN {
		return nil, nil
	}
	if kept <= 0 {
		return nil, errors.New("box: Options.KeptRuns is not set: it is how many runs the maker keeps, which only the caller that built the maker knows")
	}
	c := &checks{byName: cs, patterns: map[string][]workspace.RestorePattern{}, runner: r, namer: n}
	c.pins, _ = m.(workspace.PinReader)
	for name, ck := range cs {
		c.patterns[name], _ = parseRestore(name, ck.Plan.Restore)
	}
	c.names = slices.Sorted(maps.Keys(cs))
	return c, nil
}

// boxSource is the maker, over the session's place, as the checks' source.
type boxSource struct{ s *session }

func (b boxSource) Run(ctx context.Context, plan workspace.Plan) (workspace.RunResult, error) {
	m, err := b.s.livePlace()
	if err != nil {
		return workspace.RunResult{}, err
	}
	res, err := b.s.srv.checks.runner.Run(ctx, m.ID, plan)
	if errors.Is(err, workspace.ErrNoPin) && b.s.derivedPlan(plan) {
		// A place with no pin of the person's tree cannot restore the tests. A derived
		// check still runs, over the tree as it is, and the result says so: nothing was
		// restored, so it is not definitive.
		plan.Restore, plan.Remove, plan.Baseline = nil, nil, nil
		res, err = b.s.srv.checks.runner.Run(ctx, m.ID, plan)
		if err == nil {
			res.NoPin = true
		}
	}
	return res, err
}

// derivedPlan says whether plan is the plan of a check derived from an ecosystem.
func (s *session) derivedPlan(plan workspace.Plan) bool {
	cs, _ := s.engine.Snapshot()
	for _, c := range cs {
		if c.Ecosystem != "" && reflect.DeepEqual(c.Plan, plan) {
			return true
		}
	}
	return false
}

func (b boxSource) Tree(ctx context.Context) ([]workspace.RepoTree, error) {
	m, err := b.s.livePlace()
	if err != nil {
		return nil, err
	}
	return b.s.srv.checks.namer.Tree(ctx, m.ID)
}

// newEngine is the session's checks over its place.
func (s *session) newEngine() (*check.Engine, error) {
	o := s.srv.o
	return check.New(check.Options{
		Checks:    s.srv.checks.byName,
		Late:      len(s.srv.o.EcosystemChecks.Enabled) > 0 || !s.srv.o.ProjectFileOff,
		Source:    boxSource{s},
		KeptRuns:  o.KeptRuns,
		ClipBytes: o.ClipBytes,
		OnError:   o.OnError,
		Services:  s.placeServiceNames,
		Intro:     "Run a named check over a snapshot of this place: the person's tests, with the paths the check restores laid back from the pin, run by the maker outside your control. A pass means the check ran over the tree it names (tracked files and untracked files not ignored when the place was made) with the person's tests restored; it does not defend against a test process that deliberately forges the test tool's event stream, nor against a test whose own body can skip being made to skip by source. A command can still change the files a check restores; the run lays the person's version back and lists them in restored. The result gives the run's number and each command's status and the end of its output; check_output reads the rest. You name a check; you never give its plan. The checks:",
		Covers:    "tracked files and untracked files not ignored when the place was made; a file outside that was in neither the run nor the tree it names. Not defended: a test process that deliberately forges the test tool's event stream, and a test whose own body can skip being made to skip by source",
		Definitive: func(r workspace.RunResult) (bool, string) {
			// A run with no pin restored nothing and had no baseline: not definitive.
			return !r.NoPin, "this place has no pin of the person's tree, so nothing was restored and there was no baseline"
		},
		Mark: func(name string, ck Check, note bool) string {
			var t string
			switch {
			case ck.RefuseWrites:
				t = " (write and edit of the paths it restores are refused" + s.srv.guardScope() + "; the guard does not follow symlinked directories)"
			case note:
				t = " (write and edit of the paths it restores are not refused)"
			}
			if note {
				t += "; a command can still change these files: the run lays the person's version back and lists it in restored"
			}
			return t
		},
		Live: func() error { _, err := s.livePlace(); return err },
		Open: func() (bool, error) {
			// An ended place's runs are expired, which is answered, not refused.
			if _, err := s.madePlace(); err != nil {
				return false, err
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			return s.ended, nil
		},
		Subjects: func() []string {
			m, err := s.madePlace()
			if err != nil {
				return nil
			}
			return []string{"place:" + m.ID}
		},
	})
}

// checkSet is the session's check set, built once for the session's offering.
func (s *session) checkSet() toolset.Builder {
	return func(toolset.Env) (toolset.Set, error) {
		return s.engine.Set(), nil
	}
}

// returnedChecks reports, for each check, whether the tree the return carried
// is the tree its last run was of. No snapshot is taken: it compares what the
// return named. Unnamed heads are passed through, as carried and not covered.
func (s *session) returnedChecks(ret workspace.Returned) []returnedEntry {
	last := s.engine.Last()
	var unnamed []unnamedRef
	for _, r := range ret.Repos {
		if len(r.Unnamed) > 0 {
			unnamed = append(unnamed, unnamedRef{Path: r.Path, Refs: r.Unnamed})
		}
	}
	var out []returnedEntry
	for _, n := range s.engine.Names() {
		e := returnedEntry{Check: n, State: "none", TreeIsRun: "unknown"}
		if r, ok := last[n]; ok {
			e.LastRun, e.State, e.Manifests = r.Number, r.State, r.Manifests
			if r.Number > 0 && len(r.Trees) > 0 {
				e.TreeIsRun = sameReturned(r.Trees, ret.Repos)
			}
		}
		if len(unnamed) > 0 {
			e.Unnamed, e.Note = unnamed, "carried, not covered by the check"
		}
		out = append(out, e)
	}
	s.mu.Lock()
	missing := slices.Clone(s.missingChecks)
	s.mu.Unlock()
	for _, n := range missing {
		out = append(out, returnedEntry{Check: n, State: "missing", TreeIsRun: "unknown", Reason: "this check existed when the place was first made and its project marker is gone"})
	}
	return out
}

// checkNotes are the place statement's notes for the configured checks.
func (s *session) checkNotes() []workspace.Note {
	if s.engine == nil {
		return nil
	}
	return s.engine.Notes()
}

// returnedEntry is one check's part of a return's result.
type returnedEntry struct {
	Check     string       `json:"check"`
	LastRun   int          `json:"last_run,omitempty"`
	State     string       `json:"state"`
	TreeIsRun string       `json:"returned_tree_is_run"`
	Unnamed   []unnamedRef `json:"unnamed,omitempty"`
	Note      string       `json:"unnamed_note,omitempty"`
	// Manifests are the ecosystem's manifests (go.mod, go.sum) the last run found changed
	// since the start: a pass may rest on them.
	Manifests []string `json:"manifests_changed,omitempty"`
	Reason    string   `json:"reason,omitempty"`
}

type unnamedRef struct {
	Path string   `json:"path"`
	Refs []string `json:"refs"`
}

// sameReturned compares a run's trees with the trees a return carried: false
// when a repository's carried tree differs, unknown when one carried no tree.
func sameReturned(run []workspace.RepoTree, repos []workspace.ReturnedRepo) string {
	got := map[string]string{}
	for _, r := range repos {
		got[r.Path] = r.Tree
	}
	unknown := false
	for _, t := range run {
		g, ok := got[t.Path]
		switch {
		case !ok || g == "":
			unknown = true
		case g != t.Tree:
			return "false"
		}
	}
	for _, r := range repos {
		if r.Tree != "" && !slices.ContainsFunc(run, func(t workspace.RepoTree) bool { return t.Path == r.Path }) {
			return "false"
		}
	}
	if unknown {
		return "unknown"
	}
	return "true"
}

// restoredBy is the check that refuses writes to the location-relative path p,
// or "".
func (s *Server) restoredBy(p string) string {
	if s.checks == nil {
		return ""
	}
	for _, n := range s.checks.names {
		if !s.checks.byName[n].RefuseWrites {
			continue
		}
		for _, q := range s.checks.patterns[n] {
			if q.Matches(p) {
				return n
			}
		}
	}
	return ""
}

// guardWrite refuses a write or edit of a path a check restores, before it is
// relayed into the place. The place's tool definitions stay what the relay
// holds; this refuses at call time only. bash is not policed: the run restores.
//
// With a maker that reads the pin (workspace.PinReader) the refusal is exact: a
// file the person has at the pin is refused, a new file under the pattern is
// not, because the run keeps it. No pin of the person's (ErrNoPin) restores
// nothing, so nothing is refused; any other error from the pin refuses, as the
// sentence with a reference that a maker's error becomes (OnError has the
// text). Without a PinReader every path a pattern names is refused, and says
// that a new file is kept.
func (s *session) guardWrite(ctx context.Context, tool string, args []byte) error {
	if err := s.unavailableTool(tool); err != nil {
		return err
	}
	if s.srv.checks == nil || (tool != "write" && tool != "edit") {
		return nil
	}
	var a struct {
		Path string `json:"path"`
	}
	if json.Unmarshal(args, &a) != nil || a.Path == "" {
		return nil
	}
	rel, ok := s.locationRel(a.Path)
	if !ok {
		return nil
	}
	n := s.srv.restoredBy(rel)
	if n == "" {
		return nil
	}
	pins := s.srv.checks.pins
	if pins == nil {
		return fmt.Errorf("%s is in a set the check %q restores from the person's version: if the file exists there, the run uses that version and an edit here does not count; a new file is kept", rel, n)
	}
	s.mu.Lock()
	id := s.m.ID
	s.mu.Unlock()
	has, err := pins.PinHas(ctx, id, []string{rel})
	switch {
	case errors.Is(err, workspace.ErrNoPin):
		return nil
	case err != nil || len(has) != 1:
		if err == nil {
			err = fmt.Errorf("PinHas answered %d values for one path", len(has))
		}
		ref := check.NewRef()
		if s.srv.o.OnError != nil {
			s.srv.o.OnError(ref, err)
		}
		return fmt.Errorf("%s is in a set the check %q restores, and the box could not tell whether the person has that file (reference %s; the details are in the server's log), so the write is refused", rel, n, ref)
	case has[0]:
		return fmt.Errorf("%s is the person's file and the check %q restores it, so an edit does not count; new files under the same pattern are kept", rel, n)
	}
	return nil
}

// locationRel is the path p of a write or edit as a restore pattern names it:
// relative to the location. The tools' paths are relative to the workspace
// root, which is the place's work directory, the location's own directory
// below the made place's Workdir (the maker starts the place in
// location/workdir, and the offering serves that directory), or absolute inside
// it. So a relative path is joined to the Workdir, and an absolute one is taken
// below the root (the descriptor's Root) first. A path that leaves the root,
// or the location, is not named by any pattern: false.
func (s *session) locationRel(p string) (string, bool) {
	s.mu.Lock()
	m, made := s.m, s.made
	s.mu.Unlock()
	if !made {
		return "", false
	}
	workdir := ""
	if w := m.Workdir; w != "" && filepath.IsLocal(w) && path.Clean(w) == w && w != "." {
		workdir = w
	}
	if path.IsAbs(p) {
		root := path.Clean(m.Descriptor.Root)
		p = path.Clean(p)
		if root == "." || root == "/" || !strings.HasPrefix(p, root+"/") {
			return "", false
		}
		p = strings.TrimPrefix(p, root+"/")
	}
	p = path.Clean(p)
	if p == "." || p == ".." || strings.HasPrefix(p, "../") {
		return "", false
	}
	return path.Join(workdir, p), true
}

// guardScope says what a refusing check refuses: with a pin reader only the
// person's existing files, since a new file under a pattern is kept.
func (s *Server) guardScope() string {
	if s.checks != nil && s.checks.pins != nil {
		return ", for the person's existing files; new files there are kept"
	}
	return ""
}

// shapeEnd is the result of a return or abandon: the maker's value as JSON,
// and for a successful return with checks configured, a "checks" member that
// says, for each check, whether the tree the return carried is the tree its
// last run was of. A client that reads the value as a workspace.Returned
// ignores the member.
func (s *session) shapeEnd(name string, res workspace.Returned, err error, ends []DerivedEnd) (agenttool.Result, error) {
	// The maker names each derived place by its id, which the session never learns:
	// the handles, and what became of each, say it.
	res.Derived = nil
	withChecks := err == nil && name == toolReturn && s.engine != nil
	if err != nil || (!withChecks && len(ends) == 0) {
		return done(res, err)
	}
	b, merr := json.Marshal(res)
	if merr != nil {
		return agenttool.Result{}, merr
	}
	var m map[string]json.RawMessage
	if merr := json.Unmarshal(b, &m); merr != nil {
		return agenttool.Result{}, merr
	}
	if m == nil {
		m = map[string]json.RawMessage{}
	}
	if withChecks {
		cb, merr := json.Marshal(s.returnedChecks(res))
		if merr != nil {
			return agenttool.Result{}, merr
		}
		m["checks"] = cb
	}
	if len(ends) > 0 {
		eb, merr := json.Marshal(ends)
		if merr != nil {
			return agenttool.Result{}, merr
		}
		m["derived"] = eb
	}
	out, merr := json.Marshal(m)
	if merr != nil {
		return agenttool.Result{}, merr
	}
	return agenttool.Text(string(out)), nil
}

// unavailableTool refuses a call of any tool once the session's place is over (the
// parent dropped it, or ended), and a call of a language tool where the place's
// program does not serve them.
func (s *session) unavailableTool(tool string) error {
	if err := s.gone(); err != nil {
		return err
	}
	return s.guardLanguage(tool)
}

// guardLanguage refuses a call of a language tool in a place whose program does
// not serve them: the listing of a box says they exist, the place cannot answer.
func (s *session) guardLanguage(tool string) error {
	s.mu.Lock()
	missing := s.languageMissing
	s.mu.Unlock()
	if missing && slices.Contains(language.ToolNames(), tool) {
		return fmt.Errorf("the language tools are not available in this place: its program is older than the box and does not serve them")
	}
	return nil
}

// engineNames are the names of the checks the engine holds now.
func (s *session) engineNames() []string {
	if s.engine == nil {
		return nil
	}
	return s.engine.Names()
}

func derivedNames(ds []check.Derived) []string {
	var out []string
	for _, d := range ds {
		out = append(out, d.Name)
	}
	return out
}

// projectBodyNotes are the lines of the project's own text, as notes of the statement.
func (s *session) projectBodyNotes() []workspace.Note {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []workspace.Note
	for _, l := range s.projBody {
		out = append(out, workspace.Note{Source: workspace.SourceMade, Text: l})
	}
	return out
}
