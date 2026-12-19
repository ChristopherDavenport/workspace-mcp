package box

// Machine 1, verified work (agentworkspace's docs/proposals/behaviours.md): the
// checks a box's config names, run by the maker over a snapshot of the place,
// and the three tools that move through them: check, check_status and
// check_output. The model names a check; it never gives a plan, and what is
// restored is fixed by the config, which is the server's own file and is never
// read from the place.

import (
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
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/ChristopherDavenport/agenttool"
	workspace "github.com/ChristopherDavenport/agentworkspace"

	"github.com/ChristopherDavenport/workspace-mcp/language"
	"github.com/ChristopherDavenport/workspace-mcp/toolset"
)

// CheckSetID and CheckSetVersion identify the check set: check, check_status
// and check_output, offered to the model beside fetch when the maker can run
// plans and name trees and the config names a check.
const (
	CheckSetID      = "workspace-mcp/check"
	CheckSetVersion = "1"
)

// The check set's tools' names.
const (
	toolCheck       = "check"
	toolCheckStatus = "check_status"
	toolCheckOutput = "check_output"
)

// The states of a check's last run.
const (
	stateRunning   = "running"
	statePassed    = "passed"
	stateFailed    = "failed"
	stateRefused   = "refused"
	stateCancelled = "cancelled"
)

const (
	// defaultClipBytes is how much of a command's output a check's result
	// carries, when Options.ClipBytes is zero: the end of it.
	defaultClipBytes = 4 << 10
	// maxOutputRead is the most check_output answers in one call, and its
	// default.
	maxOutputRead = 16 << 10
	// maxDescription bounds a check's description, which the tool descriptions
	// and the place statement repeat.
	maxDescription = 200
	// maxRemembered is how many runs the session keeps the record of, so that
	// a long session's memory is bounded; an older run is expired.
	maxRemembered = 64
)

// covers is what every check result says a pass covers.
const covers = "tracked files and untracked files not ignored when the place was made; a file outside that was in neither the run nor the tree it names"

// checkNameRE is the names a check may have.
var checkNameRE = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)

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
}

// checks is a server's checks, validated: the names in order, the parsed
// restore patterns, and the maker's two optional interfaces.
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

// CheckChecks reports the first fault of a config's checks: a name outside
// [a-z][a-z0-9_-]{0,31}, a plan that does not Check, a restore pattern the
// maker's grammar refuses, a check that refuses writes but restores nothing, or
// a description that is not one short line.
func CheckChecks(cs map[string]Check) error {
	for _, name := range slices.Sorted(maps.Keys(cs)) {
		ck := cs[name]
		if !checkNameRE.MatchString(name) {
			return fmt.Errorf("check name %q is not [a-z][a-z0-9_-]{0,31}", name)
		}
		if err := ck.Plan.Check(); err != nil {
			return fmt.Errorf("check %q: %w", name, err)
		}
		ps, err := parseRestore(name, ck.Plan.Restore)
		if err != nil {
			return err
		}
		if ck.RefuseWrites && len(ps) == 0 {
			return fmt.Errorf("check %q refuses writes but restores no path", name)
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

// newChecks validates cs. It is nil when the maker cannot run plans and name
// trees, or no check is named, and then the check set is not offered.
func newChecks(m workspace.Maker, cs map[string]Check, kept int) (*checks, error) {
	if err := CheckChecks(cs); err != nil {
		return nil, fmt.Errorf("box: %w", err)
	}
	r, okR := m.(workspace.PlanRunner)
	n, okN := m.(workspace.TreeNamer)
	if len(cs) == 0 || !okR || !okN {
		return nil, nil
	}
	if o := kept; len(cs) > 0 && okR && okN && o <= 0 {
		return nil, errors.New("box: Options.KeptRuns is not set: it is how many runs the maker keeps, which only the caller that built the maker knows")
	}
	c := &checks{byName: cs, patterns: map[string][]workspace.RestorePattern{}, runner: r, namer: n}
	c.pins, _ = m.(workspace.PinReader)
	for name, ck := range cs {
		c.patterns[name], _ = parseRestore(name, ck.Plan.Restore)
		c.names = append(c.names, name)
	}
	slices.Sort(c.names)
	return c, nil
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

// keptRuns is how many runs the maker keeps, as the caller says (NewServer
// requires it when checks are offered).
func (s *Server) keptRuns() int { return s.o.KeptRuns }

func (s *Server) clipBytes() int {
	if s.o.ClipBytes > 0 {
		return s.o.ClipBytes
	}
	return defaultClipBytes
}

// checkSet is the session's check set, built once for the session's offering.
func (s *session) checkSet() toolset.Builder {
	return func(toolset.Env) (toolset.Set, error) {
		return toolset.Set{
			ID:      CheckSetID,
			Version: CheckSetVersion,
			Tools:   []agenttool.Tool{s.checkTool(), s.checkStatusTool(), s.checkOutputTool()},
			// check_status names a tree, which writes objects into the place's
			// object store and nothing the person keeps.
			ReadOnly: []string{toolCheckStatus, toolCheckOutput},
		}, nil
	}
}

// checkList is the configured checks, one per line, for the tool descriptions.
func (s *Server) checkList() string {
	var b strings.Builder
	for _, n := range s.checks.names {
		ck := s.checks.byName[n]
		b.WriteString("\n- " + n)
		if ck.Description != "" {
			b.WriteString(": " + ck.Description)
		}
		if ck.RefuseWrites {
			b.WriteString(" (write and edit of the paths it restores are refused" + s.guardScope() + "; the guard does not follow symlinked directories)")
		}
	}
	return b.String()
}

type checkArgs struct {
	Name  string `json:"name" desc:"The check to run, one of the configured names"`
	Stamp string `json:"stamp,omitempty" desc:"Set by the harness; leave it out"`
}

type outputArgs struct {
	Run     int    `json:"run" desc:"The run's number, from a check result"`
	Step    string `json:"step" desc:"build or run"`
	Command int    `json:"command" desc:"The command's index in the step, from 0"`
	Offset  int64  `json:"offset,omitempty" desc:"The byte to start at"`
	Limit   int    `json:"limit,omitempty" desc:"The most bytes to read; the default and the most is 16384"`
	Stamp   string `json:"stamp,omitempty" desc:"Set by the harness; leave it out"`
}

func (s *session) checkTool() agenttool.Tool {
	return tool(toolCheck,
		"Run a named check over a snapshot of this place: the person's tests, with the paths the check restores laid back from the pin, run by the maker outside your control. A pass is definitive for the tree it names (tracked files and untracked files not ignored when the place was made). A command can still change the files a check restores; the run lays the person's version back and lists them in restored. The result gives the run's number and each command's status and the end of its output; check_output reads the rest. You name a check; you never give its plan. The checks:"+s.srv.checkList(),
		func(ctx context.Context, a checkArgs) (agenttool.Result, error) {
			if _, ok := s.srv.checks.byName[a.Name]; !ok {
				return failed(fmt.Errorf("no check named %q; the checks are: %s", a.Name, strings.Join(s.srv.checks.names, ", ")), nil)
			}
			m, err := s.livePlace()
			if err != nil {
				return failed(err, nil)
			}
			return agenttool.RunAsTaskFunc(ctx, func(tctx context.Context) (agenttool.Result, error) {
				return s.runCheck(tctx, m.ID, a.Name)
			}, runningAs(toolCheck))
		},
		func(a checkArgs) agenttool.Facts {
			f := s.claim(noArgs{})
			if len(f.Calls) == 0 {
				return f
			}
			f.Calls = append(f.Calls, subject("check:"+a.Name))
			return f
		})
}

func (s *session) checkStatusTool() agenttool.Tool {
	return tool(toolCheckStatus,
		"Report each check's last run (its number, state and tree), whether it is running, and whether this place's tree now is the tree that run was of (tree_is_run: true, false or unknown). done lists the checks whose last run passed and whose tree is still that run's. Taking the tree costs a hash of every changed and untracked file; past a time bound the answer is unknown, never true.",
		func(ctx context.Context, _ noArgs) (agenttool.Result, error) {
			m, err := s.livePlace()
			if err != nil {
				return failed(err, nil)
			}
			return done(s.checkStatus(ctx, m.ID), nil)
		},
		s.claim)
}

func (s *session) checkOutputTool() agenttool.Tool {
	return tool(toolCheckOutput,
		"Read a command's output from a kept run of a check, by byte range: the run's number from a check result, the step (build or run), the command's index and an offset. A run the maker no longer keeps is answered as expired.",
		func(ctx context.Context, a outputArgs) (agenttool.Result, error) {
			// An ended place's runs are expired, which is answered, not refused.
			if _, err := s.madePlace(); err != nil {
				return failed(err, nil)
			}
			return s.checkOutput(a)
		},
		func(outputArgs) agenttool.Facts { return s.claim(noArgs{}) })
}

// runCheck runs the check name over the place id and records its outcome.
func (s *session) runCheck(ctx context.Context, id, name string) (agenttool.Result, error) {
	c := s.srv.checks
	ck := c.byName[name]
	s.cs.begin(name)
	defer s.cs.finish(name)
	res, err := c.runner.Run(ctx, id, ck.Plan)
	if err != nil {
		state, why := s.srv.explain(err)
		if ctx.Err() != nil && state == stateRefused {
			state, why = stateCancelled, "the run was cancelled; nothing of it is kept"
		}
		s.cs.record(&checkRun{check: name, state: state, why: why, plan: ck.Plan}, false)
		return failed(fmt.Errorf("check %s %s: %s", name, state, why), nil)
	}
	r := &checkRun{check: name, plan: ck.Plan, res: res, trees: res.Trees}
	r.state, r.why = judge(ck.Plan, res)
	s.cs.record(r, true)
	return done(s.checkResult(r), nil)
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
			return stateFailed, "the " + st.name + " step did not run"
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
				return stateFailed, at + " did not run"
			case got.TimedOut:
				return stateFailed, at + " timed out"
			case got.Overflow:
				return stateFailed, at + " passed the output bound"
			case got.Exit != 0:
				return stateFailed, fmt.Sprintf("%s exited %d", at, got.Exit)
			}
		}
	}
	return statePassed, ""
}

// explain is the state and the sentence a maker's error from Run becomes. The
// maker's own words are never shown: a known sentinel gets a sentence of ours
// that says what would clear it, and anything else one fixed sentence with a
// reference, under which the maker's full text goes to OnError (the server's
// own log), because it may name host paths the model cannot open.
func (s *Server) explain(err error) (state, why string) {
	switch {
	case errors.Is(err, context.Canceled):
		return stateCancelled, "the run was cancelled; nothing of it is kept"
	case errors.Is(err, context.DeadlineExceeded):
		return stateCancelled, "the time allowed for the call ran out; nothing of the run is kept; call check again"
	case errors.Is(err, workspace.ErrTooManyPlaces):
		return stateRefused, "the maker already holds as many places as its cap allows; end one (sweep removes places a crashed run left) and call check again"
	case errors.Is(err, workspace.ErrNoPin):
		return stateRefused, "this place has no pin of the person's tree to restore from or build a baseline at, such as a place resumed from a branch; make a place from the person's own tree"
	case errors.Is(err, workspace.ErrNotDerivable):
		return stateRefused, "this place cannot be snapshotted (it is in mode rw, derived, not running, or made before pins were kept); make a clone-mode place"
	case errors.Is(err, workspace.ErrNoTreeName):
		return stateRefused, "this place was made before the maker recorded ignore rules, so its tree has no name and it cannot be checked; make a new place"
	case errors.Is(err, workspace.ErrTreeTooLarge):
		return stateRefused, "naming the place's tree took longer than the maker's time bound; ignore or remove large untracked files and call check again"
	}
	ref := newRef()
	if s.o.OnError != nil {
		s.o.OnError(ref, err)
	}
	return stateRefused, "the maker could not run the check (reference " + ref + "); the details are in the server's log, which the person can read"
}

// newRef is a short random reference that ties a result to a log line.
func newRef() string {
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
	regexp.MustCompile(`^the place was made before trees had names, so the run has no tree name$`),
	regexp.MustCompile(`^[^/\x00-\x1f][^\x00-\x1f]* has no tree name: its exclude rules are over the \d+ bytes the maker records$`),
	regexp.MustCompile(`^the baseline build did not finish cleanly: (command \d+ exited -?\d+|its output passed the bound|it timed out|its exit statuses are not known|\d+ commands did not run)(, (command \d+ exited -?\d+|its output passed the bound|it timed out|its exit statuses are not known|\d+ commands did not run))*; what was built is kept$`),
	regexp.MustCompile(`^the build container ended during build command \d+, so the commands after it did not run$`),
	regexp.MustCompile(`^the plan's time was spent in the build step, so the run step did not run$`),
	regexp.MustCompile(`^the output of \{out\} was dropped because the place ended$`),
	regexp.MustCompile(`^out/[^/\x00-\x1f][^\x00-\x1f]* (is not a regular file, so it was not kept|could not be opened, so it was not kept|would pass the \d+ bytes kept in all, so it was not kept)$`),
}

// maxNoteBytes bounds each note a result passes.
const maxNoteBytes = 300

// plainNote says whether a note has no control character, no DEL and no bidi
// control (U+202A to U+202E, U+2066 to U+2069), which could reorder or hide
// what a model or a person reads.
func plainNote(n string) bool {
	return !strings.ContainsFunc(n, func(r rune) bool {
		return r < 0x20 || r == 0x7f || (r >= 0x202a && r <= 0x202e) || (r >= 0x2066 && r <= 0x2069)
	})
}

// clipNote cuts a note to maxNoteBytes at a rune boundary, with a marker.
func clipNote(n string) string {
	if len(n) <= maxNoteBytes {
		return n
	}
	cut := maxNoteBytes
	for cut > 0 && !utf8.RuneStart(n[cut]) {
		cut--
	}
	return n[:cut] + fmt.Sprintf(" [%d more bytes not shown]", len(n)-cut)
}

// keepNotes are the notes of a run a result may carry (each clipped), and how
// many were dropped: the ones that are not of a form the maker writes, or are
// not plain text.
func keepNotes(notes []string) (kept []string, dropped int) {
	for _, n := range notes {
		if plainNote(n) && slices.ContainsFunc(knownNotes, func(re *regexp.Regexp) bool { return re.MatchString(n) }) {
			kept = append(kept, clipNote(n))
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

// checkReport is a check's result.
type checkReport struct {
	Check        string               `json:"check"`
	Run          int                  `json:"run"`
	State        string               `json:"state"`
	Why          string               `json:"why,omitempty"`
	Definitive   bool                 `json:"definitive"`
	Trees        []workspace.RepoTree `json:"trees,omitempty"`
	Covers       string               `json:"covers"`
	Restored     []string             `json:"restored,omitempty"`
	Removed      []string             `json:"removed,omitempty"`
	Changed      []string             `json:"changed,omitempty"`
	Unsplit      bool                 `json:"unsplit,omitempty"`
	NoPin        bool                 `json:"no_pin,omitempty"`
	Notes        []string             `json:"notes,omitempty"`
	NotesDropped int                  `json:"notes_dropped,omitempty"`
	KeptRuns     int                  `json:"kept_runs"`
	Steps        steps                `json:"steps"`
}

// steps are a run's two steps.
type steps struct {
	Build stepOut `json:"build"`
	Run   stepOut `json:"run"`
}

// checkResult is r as a result gives it: never a host path, each command's
// output clipped to its end.
func (s *session) checkResult(r *checkRun) checkReport {
	out := checkReport{
		Check: r.check, Run: r.number, State: r.state, Why: r.why,
		// A run with no pin restored nothing and had no baseline: not definitive.
		Definitive: !r.res.NoPin,
		Trees:      r.trees, Covers: covers,
		Restored: r.res.Restored, Removed: r.res.Removed, Changed: r.res.Changed,
		Unsplit: r.res.Unsplit, NoPin: r.res.NoPin, KeptRuns: s.srv.keptRuns(),
	}
	out.Notes, out.NotesDropped = keepNotes(r.res.Notes)
	clip := s.srv.clipBytes()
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

// outputRead is check_output's result.
type outputRead struct {
	Run        int      `json:"run"`
	Check      string   `json:"check,omitempty"`
	Step       string   `json:"step,omitempty"`
	Command    int      `json:"command"`
	Argv       []string `json:"argv,omitempty"`
	Expired    bool     `json:"expired,omitempty"`
	Why        string   `json:"why,omitempty"`
	Offset     int64    `json:"offset"`
	Size       int64    `json:"size"`
	NextOffset int64    `json:"next_offset"`
	EOF        bool     `json:"eof"`
	Output     string   `json:"output"`
}

// checkOutput reads a byte range of a command's kept output.
func (s *session) checkOutput(a outputArgs) (agenttool.Result, error) {
	if a.Step != "build" && a.Step != "run" {
		return failed(errors.New(`step is "build" or "run"`), nil)
	}
	if a.Offset < 0 || a.Limit < 0 || a.Command < 0 {
		return failed(errors.New("command, offset and limit are not negative"), nil)
	}
	limit := a.Limit
	if limit == 0 || limit > maxOutputRead {
		limit = maxOutputRead
	}
	r, counter := s.cs.run(a.Run)
	if a.Run <= 0 || a.Run > counter {
		return failed(fmt.Errorf("this session has made no run numbered %d", a.Run), nil)
	}
	res := outputRead{Run: a.Run, Step: a.Step, Command: a.Command, Offset: a.Offset}
	expired := func(why string) (agenttool.Result, error) {
		res.Expired, res.Why = true, why
		return done(res, nil)
	}
	s.mu.Lock()
	ended := s.ended
	s.mu.Unlock()
	switch {
	case r == nil || a.Run <= counter-s.srv.keptRuns():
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
		return failed(fmt.Errorf("the %s step of run %d has %d commands", a.Step, a.Run, len(want)), nil)
	}
	res.Argv = want[a.Command].Argv
	if a.Command >= len(got.Commands) || got.Commands[a.Command].Output == "" {
		return failed(errors.New("that command did not run, so it has no output"), nil)
	}
	f, size, err := openKept(r.res.Dir, got.Commands[a.Command].Output)
	switch {
	case errors.Is(err, errExpired):
		return expired("the run's output is no longer kept")
	case err != nil:
		return failed(err, nil)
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
		return failed(errors.New("the output could not be read"), nil)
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
	Check       string `json:"check"`
	Description string `json:"description,omitempty"`
	Running     bool   `json:"running,omitempty"`
	// LastRun is the last run that was made, passed or failed; nil before one.
	LastRun *lastRunInfo `json:"last_run,omitempty"`
	// LastAttempt is the last attempt that made no run (refused or cancelled),
	// only when it is newer than the last run.
	LastAttempt *attemptInfo `json:"last_attempt,omitempty"`
}

type lastRunInfo struct {
	Run       int                  `json:"run"`
	State     string               `json:"state"`
	Why       string               `json:"why,omitempty"`
	Trees     []workspace.RepoTree `json:"trees,omitempty"`
	TreeIsRun string               `json:"tree_is_run"`
	Reason    string               `json:"reason,omitempty"`
}

type attemptInfo struct {
	State string `json:"state"`
	Why   string `json:"why"`
	At    string `json:"at"`
}

type statusReport struct {
	Checks []statusEntry `json:"checks"`
	Done   []string      `json:"done"`
}

// checkStatus compares the place's tree now with each check's last run. An
// attempt that made no run does not change it: done comes from the last runs
// only.
func (s *session) checkStatus(ctx context.Context, id string) statusReport {
	last, attempt, running := s.cs.snapshot()
	var now []workspace.RepoTree
	var nameErr error
	named := false
	for _, r := range last {
		if len(r.trees) > 0 {
			named = true
		}
	}
	if named {
		now, nameErr = s.srv.checks.namer.Tree(ctx, id)
	}
	rep := statusReport{Checks: []statusEntry{}, Done: []string{}}
	for _, n := range s.srv.checks.names {
		e := statusEntry{Check: n, Description: s.srv.checks.byName[n].Description, Running: running[n]}
		r, a := last[n], attempt[n]
		if r != nil {
			li := &lastRunInfo{Run: r.number, State: r.state, Why: r.why, Trees: r.trees, TreeIsRun: "unknown"}
			switch {
			case len(r.trees) == 0:
				li.Reason = "the run has no tree name"
			case nameErr != nil:
				li.Reason = treeReason(nameErr)
			default:
				li.TreeIsRun = triState(sameTrees(r.trees, now))
			}
			e.LastRun = li
			if li.TreeIsRun == "true" && r.state == statePassed {
				rep.Done = append(rep.Done, n)
			}
		}
		if a != nil && (r == nil || a.seq > r.seq) {
			e.LastAttempt = &attemptInfo{State: a.state, Why: a.why, At: a.at.Format(time.RFC3339)}
		}
		rep.Checks = append(rep.Checks, e)
	}
	return rep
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

// returnedEntry is one check's part of a return's result.
type returnedEntry struct {
	Check     string       `json:"check"`
	LastRun   int          `json:"last_run,omitempty"`
	State     string       `json:"state"`
	TreeIsRun string       `json:"returned_tree_is_run"`
	Unnamed   []unnamedRef `json:"unnamed,omitempty"`
	Note      string       `json:"unnamed_note,omitempty"`
}

type unnamedRef struct {
	Path string   `json:"path"`
	Refs []string `json:"refs"`
}

// returnedChecks reports, for each check, whether the tree the return carried
// is the tree its last run was of. No snapshot is taken: it compares what the
// return named. Unnamed heads are passed through, as carried and not covered.
func (s *session) returnedChecks(ret workspace.Returned) []returnedEntry {
	last, _, _ := s.cs.snapshot()
	var unnamed []unnamedRef
	for _, r := range ret.Repos {
		if len(r.Unnamed) > 0 {
			unnamed = append(unnamed, unnamedRef{Path: r.Path, Refs: r.Unnamed})
		}
	}
	var out []returnedEntry
	for _, n := range s.srv.checks.names {
		e := returnedEntry{Check: n, State: "none", TreeIsRun: "unknown"}
		if r := last[n]; r != nil {
			e.LastRun, e.State = r.number, r.state
			if r.number > 0 && len(r.trees) > 0 {
				e.TreeIsRun = sameReturned(r.trees, ret.Repos)
			}
		}
		if len(unnamed) > 0 {
			e.Unnamed, e.Note = unnamed, "carried, not covered by the check"
		}
		out = append(out, e)
	}
	return out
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
	if err := s.guardLanguage(tool); err != nil {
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
		ref := newRef()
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

// checkNotes are the place statement's notes for the configured checks.
func (s *Server) checkNotes() []workspace.Note {
	if s.checks == nil {
		return nil
	}
	var out []workspace.Note
	for _, n := range s.checks.names {
		ck := s.checks.byName[n]
		t := "check " + n
		if ck.Description != "" {
			t += ": " + ck.Description
		}
		if ck.RefuseWrites {
			t += " (write and edit of the paths it restores are refused" + s.guardScope() + "; the guard does not follow symlinked directories)"
		} else {
			t += " (write and edit of the paths it restores are not refused)"
		}
		t += "; a command can still change these files: the run lays the person's version back and lists it in restored"
		out = append(out, workspace.Note{Source: workspace.SourceMade, Text: t})
	}
	return out
}

// shapeEnd is the result of a return or abandon: the maker's value as JSON,
// and for a successful return with checks configured, a "checks" member that
// says, for each check, whether the tree the return carried is the tree its
// last run was of. A client that reads the value as a workspace.Returned
// ignores the member.
func (s *session) shapeEnd(name string, res workspace.Returned, err error) (agenttool.Result, error) {
	if err != nil || name != toolReturn || s.srv.checks == nil {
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
	cb, merr := json.Marshal(s.returnedChecks(res))
	if merr != nil {
		return agenttool.Result{}, merr
	}
	m["checks"] = cb
	out, merr := json.Marshal(m)
	if merr != nil {
		return agenttool.Result{}, merr
	}
	return agenttool.Text(string(out)), nil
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
