package box

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/ChristopherDavenport/agenttool"
	workspace "github.com/ChristopherDavenport/agentworkspace"

	"github.com/ChristopherDavenport/workspace-mcp/connect"
	"github.com/ChristopherDavenport/workspace-mcp/tools"
)

// checkMaker is the fake maker made a PlanRunner and a TreeNamer. Its Run
// answers what its script says, over a fresh run directory of host files.
type checkMaker struct {
	*fakeMaker
	t *testing.T

	cmu     sync.Mutex
	plans   []workspace.Plan
	runFn   func(ctx context.Context, plan workspace.Plan) (workspace.RunResult, error)
	hook    *hook
	trees   []workspace.RepoTree
	treeErr error
	runDirs []string
	root    string

	// sem lets one Run in at a time, as the maker does.
	sem chan struct{}
	// workdir is the Workdir Make echoes; logged is what OnError was told.
	workdir string
	logged  []string
	// retRepos are the repositories Return answers.
	retRepos []workspace.ReturnedRepo
}

func newCheckMaker(t *testing.T) *checkMaker {
	t.Helper()
	return &checkMaker{
		fakeMaker: newFakeMaker(t), t: t, root: t.TempDir(), sem: make(chan struct{}, 1),
		trees: []workspace.RepoTree{{Path: ".", Tree: "tree-one"}},
	}
}

func (m *checkMaker) Return(ctx context.Context, id string) (workspace.Returned, error) {
	r, err := m.fakeMaker.Return(ctx, id)
	r.Repos = m.retRepos
	return r, err
}

func (m *checkMaker) setRun(fn func(context.Context, workspace.Plan) (workspace.RunResult, error)) {
	m.cmu.Lock()
	defer m.cmu.Unlock()
	m.runFn = fn
}

func (m *checkMaker) Run(ctx context.Context, from string, plan workspace.Plan) (workspace.RunResult, error) {
	select {
	case m.sem <- struct{}{}:
		defer func() { <-m.sem }()
	case <-ctx.Done():
		return workspace.RunResult{}, ctx.Err()
	}
	m.cmu.Lock()
	m.plans = append(m.plans, plan)
	fn := m.runFn
	m.cmu.Unlock()
	if err := m.hook.wait(ctx); err != nil {
		return workspace.RunResult{}, err
	}
	if fn != nil {
		return fn(ctx, plan)
	}
	return m.result(plan, nil), nil
}

func (m *checkMaker) Tree(context.Context, string) ([]workspace.RepoTree, error) {
	m.cmu.Lock()
	defer m.cmu.Unlock()
	return slices.Clone(m.trees), m.treeErr
}

func (m *checkMaker) setTrees(tr ...workspace.RepoTree) {
	m.cmu.Lock()
	defer m.cmu.Unlock()
	m.trees, m.treeErr = tr, nil
}

func (m *checkMaker) failTrees(err error) {
	m.cmu.Lock()
	defer m.cmu.Unlock()
	m.treeErr = err
}

// result is a run in which every command ran and exited zero, with an output
// file each in a fresh directory, under the maker's tree now. edit changes it.
func (m *checkMaker) result(plan workspace.Plan, edit func(*workspace.RunResult)) workspace.RunResult {
	m.cmu.Lock()
	dir := filepath.Join(m.root, fmt.Sprintf("run-%d", len(m.runDirs)+1))
	m.runDirs = append(m.runDirs, dir)
	trees := slices.Clone(m.trees)
	m.cmu.Unlock()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		m.t.Fatal(err)
	}
	res := workspace.RunResult{Dir: dir, Trees: trees, Build: workspace.StepResult{Ran: len(plan.Build) > 0}, Run: workspace.StepResult{Ran: true}}
	step := func(name string, cmds []workspace.PlanCommand) []workspace.CommandResult {
		var out []workspace.CommandResult
		for i := range cmds {
			file := filepath.Join(dir, fmt.Sprintf("%s-%d.out", name, i))
			body := fmt.Sprintf("%s %d ok\n", name, i)
			if err := os.WriteFile(file, []byte(body), 0o644); err != nil {
				m.t.Fatal(err)
			}
			out = append(out, workspace.CommandResult{Ran: true, Output: file, Bytes: int64(len(body))})
		}
		return out
	}
	res.Build.Commands = step("build", plan.Build)
	res.Run.Commands = step("run", plan.Run)
	if edit != nil {
		edit(&res)
	}
	return res
}

func (m *checkMaker) planCount() int {
	m.cmu.Lock()
	defer m.cmu.Unlock()
	return len(m.plans)
}

// testPlan is a plan of a build and a run command that restores the tests.
func testPlan() workspace.Plan {
	return workspace.Plan{
		Build:   []workspace.PlanCommand{{Argv: []string{"go", "test", "-c", "-o", "{out}/t.test", "."}}},
		Run:     []workspace.PlanCommand{{Argv: []string{"{out}/t.test"}}},
		Restore: []string{"**/x_test.go", "tests/**", "pkg/a_test.go"},
	}
}

func testChecks() map[string]Check {
	return map[string]Check{
		"test": {Plan: testPlan(), RefuseWrites: true, Description: "the person's tests"},
		"lint": {Plan: workspace.Plan{Run: []workspace.PlanCommand{{Argv: []string{"vet"}}}}, Description: "vet"},
	}
}

func (m *checkMaker) Make(ctx context.Context, req workspace.MakeRequest) (workspace.Made, error) {
	made, err := m.fakeMaker.Make(ctx, req)
	// A real maker echoes the request's relative Workdir, and its place's work
	// directory is the descriptor's root.
	made.Workdir = m.workdir
	made.Descriptor.Root = m.dir
	return made, err
}

func (m *checkMaker) options() Options {
	o := testOptions(m.fakeMaker)
	o.Maker = m
	o.KeptRuns = 8
	o.OnError = func(ref string, err error) {
		m.cmu.Lock()
		defer m.cmu.Unlock()
		m.logged = append(m.logged, ref+": "+err.Error())
	}
	return o
}

func checkOptions(m *checkMaker) Options {
	o := m.options()
	o.Checks = testChecks()
	return o
}

// cli calls a box's tools: with a task store, as a harness that takes tasks,
// or inline.
type cli struct {
	t     *testing.T
	r     *connect.Remote
	tasks bool
}

// do calls tool and answers its text and whether it was an error. A task is
// waited for.
func (c cli) do(tool, args string) (string, bool) {
	c.t.Helper()
	ctx := agenttool.ContextWithTasks(bounded(c.t), nil)
	if c.tasks {
		ctx = agenttool.ContextWithTasks(bounded(c.t), &agenttool.LocalTasks{})
	}
	res, err := c.r.Call(ctx, stamped(c.t, c.r, call(tool, args)))
	if res.Task != nil {
		select {
		case <-res.Task.Done():
		case <-time.After(30 * time.Second):
			c.t.Fatalf("the %s task did not end", tool)
		}
		st, serr := res.Task.State(context.Background())
		if serr != nil {
			c.t.Fatal(serr)
		}
		if st.Result == nil {
			c.t.Fatalf("the %s task ended with no result: %+v", tool, st)
		}
		return st.Result.Output.Text, st.Err != nil
	}
	if err != nil {
		return err.Error(), true
	}
	return tools.Text(res), false
}

// start begins a task call and answers the task, for a test that looks at the
// state while it runs.
func (c cli) start(tool, args string) agenttool.Task {
	c.t.Helper()
	ctx := agenttool.ContextWithTasks(bounded(c.t), &agenttool.LocalTasks{})
	res, err := c.r.Call(ctx, stamped(c.t, c.r, call(tool, args)))
	if err != nil || res.Task == nil {
		c.t.Fatalf("%s did not start as a task: %+v, %v", tool, res, err)
	}
	return res.Task
}

func decodeAs[T any](t *testing.T, text string) T {
	t.Helper()
	var v T
	if err := json.Unmarshal([]byte(text), &v); err != nil {
		t.Fatalf("not the JSON expected (%v): %q", err, text)
	}
	return v
}

// madeCheckBox is a made box over m, and its client in each mode.
func madeCheckBox(t *testing.T, m *checkMaker, tasks bool, edit func(*Options)) cli {
	t.Helper()
	o := checkOptions(m)
	if edit != nil {
		edit(&o)
	}
	r := client(t, newBox(t, o))
	if _, err := mk(t, r, `{}`); err != nil {
		t.Fatalf("make: %v", err)
	}
	return cli{t: t, r: r, tasks: tasks}
}

// noHostPath fails when text holds a host directory of the maker.
func noHostPath(t *testing.T, m *checkMaker, text string) {
	t.Helper()
	for _, bad := range []string{m.root, m.dir, os.TempDir() + "/"} {
		if strings.Contains(text, bad) {
			t.Errorf("a result holds the host path %q: %s", bad, text)
		}
	}
}

// eachMode runs f with a client that takes tasks and with one that does not.
func eachMode(t *testing.T, f func(t *testing.T, tasks bool)) {
	for _, tasks := range []bool{false, true} {
		t.Run(map[bool]string{false: "inline", true: "tasks"}[tasks], func(t *testing.T) { f(t, tasks) })
	}
}

func TestCheckOutcomes(t *testing.T) {
	zero := func(r *workspace.RunResult) {}
	for _, tc := range []struct {
		name  string
		edit  func(*workspace.RunResult)
		state string
		why   string
	}{
		{"every command exits zero", zero, statePassed, ""},
		{"the run command exits non-zero", func(r *workspace.RunResult) { r.Run.Commands[0].Exit = 1 }, stateFailed, "run command 0 ({out}/t.test) exited 1"},
		{"the build command exits non-zero", func(r *workspace.RunResult) { r.Build.Commands[0].Exit = 2 }, stateFailed, "build command 0 (go) exited 2"},
		{"a timeout", func(r *workspace.RunResult) { r.Run.Commands[0].TimedOut = true }, stateFailed, "timed out"},
		{"the output bound", func(r *workspace.RunResult) { r.Run.Commands[0].Overflow = true }, stateFailed, "passed the output bound"},
		{"a command that did not run", func(r *workspace.RunResult) { r.Run.Commands[0].Ran = false }, stateFailed, "did not run"},
		{"a step that did not run", func(r *workspace.RunResult) { r.Run.Ran = false }, stateFailed, "the run step did not run"},
		{"a build that did not run", func(r *workspace.RunResult) { r.Build.Ran = false }, stateFailed, "the build step did not run"},
	} {
		eachMode(t, func(t *testing.T, tasks bool) {
			t.Run(tc.name, func(t *testing.T) {
				m := newCheckMaker(t)
				m.runFn = func(_ context.Context, p workspace.Plan) (workspace.RunResult, error) {
					return m.result(p, tc.edit), nil
				}
				c := madeCheckBox(t, m, tasks, nil)
				text, isErr := c.do(toolCheck, `{"name":"test"}`)
				if isErr {
					t.Fatalf("check answered an error: %s", text)
				}
				rep := decodeAs[checkReport](t, text)
				if rep.State != tc.state || !strings.Contains(rep.Why, tc.why) || rep.Run != 1 || rep.Check != "test" {
					t.Errorf("state %q why %q run %d; want %q containing %q, run 1", rep.State, rep.Why, rep.Run, tc.state, tc.why)
				}
				if !rep.Definitive || rep.Covers == "" || rep.KeptRuns != 8 || len(rep.Trees) != 1 {
					t.Errorf("result %+v lacks definitive, covers, kept_runs or trees", rep)
				}
				noHostPath(t, m, text)
			})
		})
	}
}

func TestACheckRunsTheConfiguredPlanOverThePlace(t *testing.T) {
	m := newCheckMaker(t)
	c := madeCheckBox(t, m, false, nil)
	if _, isErr := c.do(toolCheck, `{"name":"test"}`); isErr {
		t.Fatal("check failed")
	}
	m.cmu.Lock()
	plans := slices.Clone(m.plans)
	m.cmu.Unlock()
	if len(plans) != 1 || !slices.Equal(plans[0].Restore, testPlan().Restore) || plans[0].Run[0].Argv[0] != "{out}/t.test" {
		t.Errorf("the maker ran %+v; want the configured plan", plans)
	}
	// The model gives no plan: any argument but the name is refused.
	if _, err := c.r.Call(bounded(t), call(toolCheck, `{"name":"test","plan":{}}`)); err == nil || !strings.Contains(err.Error(), "plan") {
		t.Errorf("a check with a plan gave %v; want it refused", err)
	}
	if m.planCount() != 1 {
		t.Errorf("the maker ran %d plans; want 1", m.planCount())
	}
}

func TestAnUnknownCheckIsRefusedWithTheNames(t *testing.T) {
	m := newCheckMaker(t)
	c := madeCheckBox(t, m, false, nil)
	text, isErr := c.do(toolCheck, `{"name":"nope"}`)
	if !isErr || !strings.Contains(text, "lint, test") || m.planCount() != 0 {
		t.Errorf("an unknown check gave %q, %v; the maker ran %d", text, isErr, m.planCount())
	}
}

func TestARefusedRunHasNoNumberAndSaysWhatClearsIt(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{fmt.Errorf("%w: five", workspace.ErrTooManyPlaces), "sweep"},
		{fmt.Errorf("%w: resumed", workspace.ErrNoPin), "person's own tree"},
		{fmt.Errorf("%w: rw", workspace.ErrNotDerivable), "clone-mode"},
		{errors.New("baseline failed in /home/someone/.state/places/x"), "reference "},
		{fmt.Errorf("it failed [/home/some one/with spaces/x] and %q", "/home/some one/y z"), "reference "},
		{fmt.Errorf("%w: and /home/someone/leaks", workspace.ErrNoTreeName), "made before the maker recorded ignore rules"},
		{fmt.Errorf("%w: /home/someone/leaks", workspace.ErrTreeTooLarge), "time bound"},
	} {
		eachMode(t, func(t *testing.T, tasks bool) {
			t.Run(tc.want, func(t *testing.T) {
				m := newCheckMaker(t)
				first := true
				m.runFn = func(_ context.Context, p workspace.Plan) (workspace.RunResult, error) {
					if first {
						first = false
						return m.result(p, nil), nil
					}
					return workspace.RunResult{}, tc.err
				}
				c := madeCheckBox(t, m, tasks, nil)
				if _, isErr := c.do(toolCheck, `{"name":"test"}`); isErr {
					t.Fatal("the first check failed")
				}
				text, isErr := c.do(toolCheck, `{"name":"test"}`)
				if !isErr || !strings.Contains(text, "refused") || !strings.Contains(text, tc.want) || strings.Contains(text, "/home/") || strings.Contains(text, "some one") {
					t.Errorf("a refused run gave %q, %v; want a refusal saying %q", text, isErr, tc.want)
				}
				st := decodeAs[statusReport](t, mustOK(t, c, toolCheckStatus))
				e := st.Checks[1]
				if e.Check != "test" || e.LastAttempt == nil || e.LastAttempt.State != stateRefused || strings.Contains(e.LastAttempt.Why, "/home/") || e.LastRun == nil || e.LastRun.Run != 1 {
					t.Errorf("status after a refusal: %+v", st)
				}
				if strings.Contains(tc.want, "reference ") {
					m.cmu.Lock()
					logged := slices.Clone(m.logged)
					m.cmu.Unlock()
					if len(logged) != 1 || !strings.Contains(logged[0], "/home/") {
						t.Errorf("the log holds %v; want the maker's full text under the reference", logged)
					}
				}
				// The refusal took no number: the next run is 2.
				m.setRun(nil)
				rep := decodeAs[checkReport](t, mustOK(t, c, toolCheck, `{"name":"test"}`))
				if rep.Run != 2 {
					t.Errorf("the run after a refusal is numbered %d; want 2", rep.Run)
				}
			})
		})
	}
}

// mustOK calls tool (with args, default {}) and fails on an error result.
func mustOK(t *testing.T, c cli, tool string, args ...string) string {
	t.Helper()
	a := "{}"
	if len(args) > 0 {
		a = args[0]
	}
	text, isErr := c.do(tool, a)
	if isErr {
		t.Fatalf("%s answered an error: %s", tool, text)
	}
	return text
}

func TestACancelledRunIsCancelledAndKeepsNothing(t *testing.T) {
	m := newCheckMaker(t)
	m.hook = newHook()
	c := madeCheckBox(t, m, true, nil)
	task := c.start(toolCheck, `{"name":"test"}`)
	<-m.hook.entered
	if err := task.Cancel(bounded(t)); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	select {
	case <-task.Done():
	case <-time.After(30 * time.Second):
		t.Fatal("the cancelled task did not end")
	}
	c.tasks = false
	st := decodeAs[statusReport](t, mustOK(t, c, toolCheckStatus))
	if e := st.Checks[1]; e.LastAttempt == nil || e.LastAttempt.State != stateCancelled || e.LastRun != nil || e.Running {
		t.Errorf("status after a cancel: %+v", e)
	}
}

func TestARunningCheckIsVisibleAndASecondWaitsItsTurn(t *testing.T) {
	m := newCheckMaker(t)
	m.hook = newHook()
	var inRun, maxRun int
	var mu sync.Mutex
	m.setRun(func(_ context.Context, p workspace.Plan) (workspace.RunResult, error) {
		mu.Lock()
		inRun++
		maxRun = max(maxRun, inRun)
		mu.Unlock()
		defer func() { mu.Lock(); inRun--; mu.Unlock() }()
		return m.result(p, nil), nil
	})
	c := madeCheckBox(t, m, true, nil)
	t1 := c.start(toolCheck, `{"name":"test"}`)
	t2 := c.start(toolCheck, `{"name":"lint"}`)
	<-m.hook.entered
	inline := cli{t: t, r: c.r}
	st := decodeAs[statusReport](t, mustOK(t, inline, toolCheckStatus))
	if !st.Checks[1].Running || !st.Checks[0].Running || st.Checks[1].LastRun != nil || len(st.Done) != 0 {
		t.Errorf("status while a run blocks: %+v", st)
	}
	close(m.hook.release)
	for _, tk := range []agenttool.Task{t1, t2} {
		select {
		case <-tk.Done():
		case <-time.After(30 * time.Second):
			t.Fatal("a check task did not end")
		}
	}
	st = decodeAs[statusReport](t, mustOK(t, inline, toolCheckStatus))
	for _, e := range st.Checks {
		if e.Running || e.LastRun == nil || e.LastRun.State != statePassed || e.LastRun.Run == 0 || e.LastAttempt != nil {
			t.Errorf("status after both ran: %+v", e)
		}
	}
	mu.Lock()
	peak := maxRun
	mu.Unlock()
	if peak != 1 {
		t.Errorf("%d runs ran at once; want them in turn", peak)
	}
	if st.Checks[0].LastRun.Run == st.Checks[1].LastRun.Run {
		t.Errorf("two runs share the number %d", st.Checks[0].LastRun.Run)
	}
}

func TestTreeIsRunAndDone(t *testing.T) {
	eachMode(t, func(t *testing.T, tasks bool) {
		m := newCheckMaker(t)
		c := madeCheckBox(t, m, tasks, nil)
		status := func() statusReport {
			return decodeAs[statusReport](t, mustOK(t, c, toolCheckStatus))
		}
		if e := status().Checks[1]; e.LastRun != nil || e.LastAttempt != nil {
			t.Errorf("before a run: %+v", e)
		}
		mustOK(t, c, toolCheck, `{"name":"test"}`)
		if st := status(); st.Checks[1].LastRun.TreeIsRun != "true" || !slices.Equal(st.Done, []string{"test"}) {
			t.Errorf("tree unchanged: %+v", st)
		}
		m.setTrees(workspace.RepoTree{Path: ".", Tree: "tree-two"})
		if st := status(); st.Checks[1].LastRun.TreeIsRun != "false" || len(st.Done) != 0 {
			t.Errorf("tree changed: %+v", st)
		}
		m.failTrees(fmt.Errorf("%w: repo /host/x", workspace.ErrTreeTooLarge))
		st := status()
		if e := st.Checks[1].LastRun; e.TreeIsRun != "unknown" || !strings.Contains(e.Reason, "too large") || strings.Contains(e.Reason, "/host") || len(st.Done) != 0 {
			t.Errorf("tree too large: %+v", e)
		}
		m.failTrees(fmt.Errorf("%w: old place", workspace.ErrNoTreeName))
		if e := status().Checks[1].LastRun; e.TreeIsRun != "unknown" || !strings.Contains(e.Reason, "no tree name") {
			t.Errorf("no tree name: %+v", e)
		}
		// A failed run is not done, whatever the tree.
		m.failTrees(nil)
		m.setRun(func(_ context.Context, p workspace.Plan) (workspace.RunResult, error) {
			return m.result(p, func(r *workspace.RunResult) { r.Run.Commands[0].Exit = 1 }), nil
		})
		mustOK(t, c, toolCheck, `{"name":"test"}`)
		if st := status(); st.Checks[1].LastRun.TreeIsRun != "true" || st.Checks[1].LastRun.State != stateFailed || len(st.Done) != 0 {
			t.Errorf("a failed run: %+v", st)
		}
	})
}

func TestOutputIsClippedToItsEndAndCheckOutputReadsTheRest(t *testing.T) {
	big := strings.Repeat("0123456789", 3000) + "END\n"
	m := newCheckMaker(t)
	m.runFn = func(_ context.Context, p workspace.Plan) (workspace.RunResult, error) {
		return m.result(p, func(r *workspace.RunResult) {
			if err := os.WriteFile(r.Run.Commands[0].Output, []byte(big), 0o644); err != nil {
				t.Fatal(err)
			}
			r.Run.Commands[0].Bytes = int64(len(big))
		}), nil
	}
	c := madeCheckBox(t, m, false, func(o *Options) { o.ClipBytes = 100 })
	text := mustOK(t, c, toolCheck, `{"name":"test"}`)
	rep := decodeAs[checkReport](t, text)
	out := rep.Steps.Run.Commands[0].Output
	if !strings.HasSuffix(out, "END\n") || !strings.Contains(out, "bytes cut from the start") || !strings.Contains(out, "check_output run 1 step run command 0") || len(out) > 300 {
		t.Errorf("clipped output %q", out)
	}
	if rep.Steps.Run.Commands[0].Bytes != int64(len(big)) {
		t.Errorf("bytes = %d", rep.Steps.Run.Commands[0].Bytes)
	}
	if !strings.Contains(rep.Steps.Build.Commands[0].Output, "build 0 ok") || strings.Contains(rep.Steps.Build.Commands[0].Output, "cut") {
		t.Errorf("a short output was clipped: %q", rep.Steps.Build.Commands[0].Output)
	}
	noHostPath(t, m, text)

	// Ranges: default limit is 16 KiB; a second call goes on at next_offset.
	read := func(args string) outputRead {
		return decodeAs[outputRead](t, mustOK(t, c, toolCheckOutput, args))
	}
	first := read(`{"run":1,"step":"run","command":0,"limit":8}`)
	if first.Output != "01234567" || first.NextOffset != 8 || first.Size != int64(len(big)) || first.EOF {
		t.Errorf("first range: %+v", first)
	}
	second := read(`{"run":1,"step":"run","command":0,"offset":8,"limit":4}`)
	if second.Output != "8901" || second.NextOffset != 12 {
		t.Errorf("second range: %+v", second)
	}
	all := read(`{"run":1,"step":"run","command":0}`)
	if all.Output != big[:maxOutputRead] || all.NextOffset != maxOutputRead {
		t.Errorf("default range: next %d, %d bytes", all.NextOffset, len(all.Output))
	}
	end := read(fmt.Sprintf(`{"run":1,"step":"run","command":0,"offset":%d}`, len(big)-4))
	if end.Output != "END\n" || !end.EOF {
		t.Errorf("last range: %+v", end)
	}
	if past := read(fmt.Sprintf(`{"run":1,"step":"run","command":0,"offset":%d}`, len(big)+5)); past.Output != "" || !past.EOF {
		t.Errorf("past the end: %+v", past)
	}
	// A range that ends inside a rune stops before it.
	if err := os.WriteFile(m.runDirs[0]+"/run-0.out", []byte("aé€b"), 0o644); err != nil {
		t.Fatal(err)
	}
	cut := read(`{"run":1,"step":"run","command":0,"limit":3}`)
	if cut.Output != "aé" || cut.NextOffset != 3 {
		t.Errorf("a cut inside a rune: %+v", cut)
	}
	mid := read(`{"run":1,"step":"run","command":0,"offset":2,"limit":4}`)
	if mid.Output != "€" || mid.Offset != 3 || mid.NextOffset != 6 {
		t.Errorf("an offset inside a rune: %+v", mid)
	}
	// Refusals.
	for _, args := range []string{
		`{"run":9,"step":"run","command":0}`,
		`{"run":1,"step":"test","command":0}`,
		`{"run":1,"step":"run","command":5}`,
		`{"run":1,"step":"run","command":0,"offset":-1}`,
	} {
		if text, isErr := c.do(toolCheckOutput, args); !isErr {
			t.Errorf("check_output %s gave %q; want an error", args, text)
		}
	}
}

func TestOutputExpiresWhenTheMakerNoLongerKeepsTheRun(t *testing.T) {
	m := newCheckMaker(t)
	c := madeCheckBox(t, m, false, func(o *Options) { o.KeptRuns = 2 })
	for range 3 {
		mustOK(t, c, toolCheck, `{"name":"lint"}`)
	}
	old := decodeAs[outputRead](t, mustOK(t, c, toolCheckOutput, `{"run":1,"step":"run","command":0}`))
	if !old.Expired || old.Output != "" {
		t.Errorf("run 1 of 3 with 2 kept: %+v", old)
	}
	if kept := decodeAs[outputRead](t, mustOK(t, c, toolCheckOutput, `{"run":3,"step":"run","command":0}`)); kept.Expired || !strings.Contains(kept.Output, "run 0 ok") {
		t.Errorf("the newest run: %+v", kept)
	}
	// The maker removing the run's directory is expiry too.
	if err := os.RemoveAll(m.runDirs[2]); err != nil {
		t.Fatal(err)
	}
	if gone := decodeAs[outputRead](t, mustOK(t, c, toolCheckOutput, `{"run":3,"step":"run","command":0}`)); !gone.Expired {
		t.Errorf("a removed directory: %+v", gone)
	}
	if rep := decodeAs[checkReport](t, mustOK(t, c, toolCheck, `{"name":"lint"}`)); rep.KeptRuns != 2 {
		t.Errorf("kept_runs = %d; want 2", rep.KeptRuns)
	}
}

func TestOutputOfAnEndedPlaceIsExpired(t *testing.T) {
	m := newCheckMaker(t)
	c := madeCheckBox(t, m, false, nil)
	mustOK(t, c, toolCheck, `{"name":"lint"}`)
	if _, err := runReturn(t, c.r); err != nil {
		t.Fatalf("return: %v", err)
	}
	// An ended place's runs are expired, as a normal result; a new check is
	// refused, as fetch is.
	if out := decodeAs[outputRead](t, mustOK(t, c, toolCheckOutput, `{"run":1,"step":"run","command":0}`)); !out.Expired || !strings.Contains(out.Why, "ended") {
		t.Errorf("check_output after return gave %+v; want it expired", out)
	}
	if text, isErr := c.do(toolCheck, `{"name":"lint"}`); !isErr || !strings.Contains(text, "ended") {
		t.Errorf("check after return gave %q, %v", text, isErr)
	}
}

func TestAPlantedLinkOrFIFOInTheRunDirectoryIsNotFollowedNorBlocked(t *testing.T) {
	secret := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte("TOP SECRET"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"symlink", "fifo", "dir-link"} {
		t.Run(kind, func(t *testing.T) {
			m := newCheckMaker(t)
			m.runFn = func(_ context.Context, p workspace.Plan) (workspace.RunResult, error) {
				return m.result(p, func(r *workspace.RunResult) {
					f := r.Run.Commands[0].Output
					if err := os.Remove(f); err != nil {
						t.Fatal(err)
					}
					switch kind {
					case "symlink":
						if err := os.Symlink(secret, f); err != nil {
							t.Fatal(err)
						}
					case "fifo":
						if err := syscall.Mkfifo(f, 0o644); err != nil {
							t.Fatal(err)
						}
					case "dir-link":
						// The output path runs through a link to a directory outside.
						outside := t.TempDir()
						if err := os.WriteFile(filepath.Join(outside, "run-0.out"), []byte("TOP SECRET"), 0o644); err != nil {
							t.Fatal(err)
						}
						sub := filepath.Join(r.Dir, "sub")
						if err := os.Symlink(outside, sub); err != nil {
							t.Fatal(err)
						}
						r.Run.Commands[0].Output = filepath.Join(sub, "run-0.out")
					}
				}), nil
			}
			c := madeCheckBox(t, m, false, nil)
			text := mustOK(t, c, toolCheck, `{"name":"test"}`)
			if strings.Contains(text, "TOP SECRET") || !strings.Contains(text, "[the output is not readable]") {
				t.Errorf("the planted %s was read or not reported: %s", kind, text)
			}
			if text, isErr := c.do(toolCheckOutput, `{"run":1,"step":"run","command":0}`); strings.Contains(text, "TOP SECRET") || !isErr {
				t.Errorf("check_output of a planted %s gave %q, %v", kind, text, isErr)
			}
		})
	}
}

func TestRefusedWrites(t *testing.T) {
	m := newCheckMaker(t)
	c := madeCheckBox(t, m, false, nil)
	for _, tc := range []struct {
		tool, path string
		refused    bool
	}{
		{"write", "pkg/a_test.go", true},
		{"write", "./pkg/a_test.go", true},
		{"write", "pkg/../pkg/a_test.go", true},
		{"write", "deep/er/x_test.go", true},
		{"write", "tests/new/file.txt", true},
		{"write", "pkg/a.go", false},
		{"write", "xtest.go", false},
		{"write", "tests", false},
		{"write", "other/tests/f.txt", false},
		{"edit", "tests/f.txt", true},
		{"edit", "pkg/a.go", false},
	} {
		args := fmt.Sprintf(`{"path":%q,"content":"x"}`, tc.path)
		if tc.tool == "edit" {
			args = fmt.Sprintf(`{"path":%q,"old_string":"x","new_string":"y"}`, tc.path)
		}
		text, isErr := c.do(tc.tool, args)
		_, statErr := os.Stat(filepath.Join(m.dir, filepath.Clean(tc.path)))
		switch {
		case tc.refused && (!isErr || !strings.Contains(text, `check "test"`) || !strings.Contains(text, "does not count")):
			t.Errorf("%s %s gave %q, %v; want it refused naming the check", tc.tool, tc.path, text, isErr)
		case tc.refused && statErr == nil:
			t.Errorf("%s %s was refused but the file exists", tc.tool, tc.path)
		case !tc.refused && strings.Contains(text, "does not count"):
			t.Errorf("%s %s was refused: %q", tc.tool, tc.path, text)
		case !tc.refused && tc.tool == "write" && statErr != nil:
			t.Errorf("write %s was not done: %q", tc.path, text)
		}
	}
	// An absolute path inside the place is the same path; the fake place has
	// no root to be inside of, so only a relative one is policed there.
	if text, isErr := c.do("write", `{"path":"pkg/a_test.go","content":"x"}`); !isErr {
		t.Errorf("a repeated write was allowed: %q", text)
	}
}

func TestWritesAreNotRefusedForACheckWithoutRefuseWrites(t *testing.T) {
	m := newCheckMaker(t)
	c := madeCheckBox(t, m, false, func(o *Options) {
		ck := o.Checks["test"]
		ck.RefuseWrites = false
		o.Checks["test"] = ck
	})
	if text, isErr := c.do("write", `{"path":"pkg/a_test.go","content":"x"}`); isErr {
		t.Errorf("write to a restored path was refused though the check does not refuse writes: %q", text)
	}
}

func TestLocationRelAndRestoredBy(t *testing.T) {
	s := &Server{checks: &checks{
		byName:   map[string]Check{"t": {RefuseWrites: true}},
		names:    []string{"t"},
		patterns: map[string][]workspace.RestorePattern{"t": {mustPattern(t, "tests/**")}},
	}}
	sess := &session{srv: s, made: true, m: workspace.Made{Descriptor: workspace.Descriptor{Root: "/work/repo"}}}
	for _, tc := range []struct {
		in   string
		rel  string
		ok   bool
		held string
	}{
		{"tests/a", "tests/a", true, "t"},
		{"/work/repo/tests/a", "tests/a", true, "t"},
		{"/work/repo/src/a", "src/a", true, ""},
		{"/elsewhere/tests/a", "", false, ""},
		{"/work/repository/tests/a", "", false, ""},
		{"../tests/a", "", false, ""},
		{".", "", false, ""},
	} {
		rel, ok := sess.locationRel(tc.in)
		if rel != tc.rel || ok != tc.ok {
			t.Errorf("locationRel(%q) = %q, %v; want %q, %v", tc.in, rel, ok, tc.rel, tc.ok)
		}
		if ok && s.restoredBy(rel) != tc.held {
			t.Errorf("restoredBy(%q) = %q; want %q", rel, s.restoredBy(rel), tc.held)
		}
	}
}

func mustPattern(t *testing.T, p string) workspace.RestorePattern {
	t.Helper()
	q, err := workspace.ParseRestore(p)
	if err != nil {
		t.Fatal(err)
	}
	return q
}

func TestChecksConfigIsValidated(t *testing.T) {
	good := workspace.Plan{Run: []workspace.PlanCommand{{Argv: []string{"x"}}}}
	for _, tc := range []struct {
		name   string
		checks map[string]Check
		want   string
	}{
		{"a name with a capital", map[string]Check{"Test": {Plan: good}}, "check name"},
		{"a name too long", map[string]Check{strings.Repeat("a", 41): {Plan: good}}, "check name"},
		{"a name that starts with a digit", map[string]Check{"1a": {Plan: good}}, "check name"},
		{"a plan with no run", map[string]Check{"a": {}}, `check "a"`},
		{"a restore path with ..", map[string]Check{"a": {Plan: workspace.Plan{Run: good.Run, Restore: []string{"../x"}}}}, "restore pattern"},
		{"a restore pattern the maker would refuse", map[string]Check{"a": {Plan: workspace.Plan{Run: good.Run, Restore: []string{"a/*/b"}}}}, "wildcard"},
		{"a brace", map[string]Check{"a": {Plan: workspace.Plan{Run: good.Run, Restore: []string{"**/*.{go,py}"}}}}, "brace"},
		{"refusing writes with nothing restored", map[string]Check{"a": {Plan: good, RefuseWrites: true}}, "restores no path"},
		{"a description with a newline", map[string]Check{"a": {Plan: good, Description: "a\nb"}}, "one line"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := newCheckMaker(t).options()
			o.Checks = tc.checks
			if _, err := NewServer(o); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("NewServer gave %v; want an error containing %q", err, tc.want)
			}
		})
	}
	o := newCheckMaker(t).options()
	o.Checks = map[string]Check{"a-b_1": {Plan: workspace.Plan{Run: good.Run, Restore: []string{"**/*_test.go", "**/testdata/**"}}}}
	srv, err := NewServer(o)
	if err != nil {
		t.Fatalf("a good config: %v", err)
	}
	srv.Close()
}

func TestTheCheckSetIsOfferedOnlyWithTheInterfacesAndAtLeastOneCheck(t *testing.T) {
	has := func(o Options) bool {
		r := client(t, newBox(t, o))
		for _, s := range r.Sets() {
			if s.ID == CheckSetID {
				return true
			}
		}
		return false
	}
	cm := newCheckMaker(t)
	if !has(checkOptions(cm)) {
		t.Error("the check set is not offered with a plan runner, a tree namer and checks")
	}
	noChecks := checkOptions(cm)
	noChecks.Checks = nil
	noChecks.ProjectFileOff = true
	if has(noChecks) {
		t.Error("the check set is offered with no check configured")
	}
	plain := testOptions(newFakeMaker(t))
	plain.Checks = testChecks()
	if has(plain) {
		t.Error("the check set is offered for a maker that cannot run plans")
	}
	onlyRunner := testOptions(newFakeMaker(t))
	onlyRunner.Maker = struct {
		workspace.Maker
		workspace.PlanRunner
	}{newFakeMaker(t), cm}
	onlyRunner.Checks = testChecks()
	if has(onlyRunner) {
		t.Error("the check set is offered for a maker that cannot name trees")
	}
}

func TestTheToolDescriptionsListTheChecks(t *testing.T) {
	m := newCheckMaker(t)
	c := madeCheckBox(t, m, false, nil)
	d := descriptionOf(t, c.r, toolCheck)
	for _, want := range []string{"- lint: vet", "- test: the person's tests (write and edit of the paths it restores are refused; the guard does not follow symlinked directories)", "lays the person's version back and lists them in restored"} {
		if !strings.Contains(d, want) {
			t.Errorf("the check description lacks %q: %s", want, d)
		}
	}
}

func TestThePlaceStatementListsTheChecks(t *testing.T) {
	m := newCheckMaker(t)
	c := madeCheckBox(t, m, false, nil)
	p, err := c.r.Place(bounded(t))
	if err != nil || p == nil {
		t.Fatalf("place: %+v, %v", p, err)
	}
	var texts []string
	for _, n := range p.Notes {
		texts = append(texts, n.Text)
	}
	joined := strings.Join(texts, "\n")
	for _, want := range []string{"check lint: vet (write and edit of the paths it restores are not refused); a command can still change these files: the run lays the person's version back and lists it in restored", "check test: the person's tests (write and edit of the paths it restores are refused; the guard does not follow symlinked directories); a command can still change these files"} {
		if !strings.Contains(joined, want) {
			t.Errorf("the statement lacks %q: %v", want, texts)
		}
	}
}

func TestReturnSaysWhetherTheReturnedTreeIsTheRuns(t *testing.T) {
	for _, tc := range []struct {
		name     string
		returned []workspace.ReturnedRepo
		want     string
	}{
		{"the same tree", []workspace.ReturnedRepo{{Path: ".", Tree: "tree-one", Head: "h"}}, "true"},
		{"another tree", []workspace.ReturnedRepo{{Path: ".", Tree: "tree-two"}}, "false"},
		{"no tree carried", []workspace.ReturnedRepo{{Path: "."}}, "unknown"},
		{"a repository the run did not name", []workspace.ReturnedRepo{{Path: ".", Tree: "tree-one"}, {Path: "other", Tree: "t"}}, "false"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newCheckMaker(t)
			m.retRepos = tc.returned
			c := madeCheckBox(t, m, false, nil)
			mustOK(t, c, toolCheck, `{"name":"test"}`)
			res, err := runReturn(t, c.r)
			if err != nil {
				t.Fatalf("return: %v", err)
			}
			var ret struct {
				Repos  []workspace.ReturnedRepo `json:"repos"`
				Checks []returnedEntry          `json:"checks"`
			}
			if err := json.Unmarshal([]byte(tools.Text(res)), &ret); err != nil {
				t.Fatalf("return answered %q: %v", tools.Text(res), err)
			}
			if len(ret.Checks) != 2 || ret.Checks[1].Check != "test" || ret.Checks[1].LastRun != 1 || ret.Checks[1].State != statePassed || ret.Checks[1].TreeIsRun != tc.want {
				t.Errorf("return's checks: %+v; want test, run 1, passed, %s", ret.Checks, tc.want)
			}
			if ret.Checks[0].Check != "lint" || ret.Checks[0].LastRun != 0 || ret.Checks[0].State != "none" || ret.Checks[0].TreeIsRun != "unknown" {
				t.Errorf("return's check that never ran: %+v", ret.Checks[0])
			}
			if len(ret.Repos) != len(tc.returned) {
				t.Errorf("return's repos = %+v; want the maker's", ret.Repos)
			}
		})
	}
}

func TestReturnPassesUnnamedHeadsThroughAsNotCovered(t *testing.T) {
	m := newCheckMaker(t)
	m.retRepos = []workspace.ReturnedRepo{{Path: ".", Tree: "tree-one", Unnamed: []string{"refs/heads/wt"}}}
	c := madeCheckBox(t, m, false, nil)
	res, err := runReturn(t, c.r)
	if err != nil {
		t.Fatal(err)
	}
	var ret struct {
		Checks []returnedEntry `json:"checks"`
	}
	if err := json.Unmarshal([]byte(tools.Text(res)), &ret); err != nil {
		t.Fatal(err)
	}
	for _, e := range ret.Checks {
		if len(e.Unnamed) != 1 || e.Unnamed[0].Refs[0] != "refs/heads/wt" || e.Note != "carried, not covered by the check" {
			t.Errorf("unnamed heads of %s: %+v", e.Check, e)
		}
	}
}

func TestReturnWithoutChecksIsUnchanged(t *testing.T) {
	m := newFakeMaker(t)
	r := client(t, newBox(t, testOptions(m)))
	if _, err := mk(t, r, `{}`); err != nil {
		t.Fatal(err)
	}
	res, err := runReturn(t, r)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(tools.Text(res), "checks") {
		t.Errorf("return answered %q; want no checks member", tools.Text(res))
	}
}

// A refused or cancelled attempt made no run, so it does not erase the last
// run: the check is still done, and return says the returned tree is the
// run's.
func TestAnAttemptThatMadeNoRunKeepsTheLastRun(t *testing.T) {
	for _, tc := range []struct {
		name  string
		err   error
		state string
	}{
		{"refused by the cap", fmt.Errorf("%w: five", workspace.ErrTooManyPlaces), stateRefused},
		{"cancelled", context.Canceled, stateCancelled},
	} {
		eachMode(t, func(t *testing.T, tasks bool) {
			t.Run(tc.name, func(t *testing.T) {
				m := newCheckMaker(t)
				m.retRepos = []workspace.ReturnedRepo{{Path: ".", Tree: "tree-one"}}
				c := madeCheckBox(t, m, tasks, nil)
				mustOK(t, c, toolCheck, `{"name":"test"}`)
				m.setRun(func(context.Context, workspace.Plan) (workspace.RunResult, error) {
					return workspace.RunResult{}, tc.err
				})
				if _, isErr := c.do(toolCheck, `{"name":"test"}`); !isErr {
					t.Fatal("the attempt did not fail")
				}
				st := decodeAs[statusReport](t, mustOK(t, c, toolCheckStatus))
				e := st.Checks[1]
				if e.LastRun == nil || e.LastRun.Run != 1 || e.LastRun.State != statePassed || e.LastRun.TreeIsRun != "true" || !slices.Equal(st.Done, []string{"test"}) {
					t.Errorf("the last run after an attempt: %+v, done %v", e.LastRun, st.Done)
				}
				if e.LastAttempt == nil || e.LastAttempt.State != tc.state || e.LastAttempt.At == "" {
					t.Errorf("the attempt: %+v", e.LastAttempt)
				}
				// A run made after the attempt takes the attempt's place.
				m.setRun(nil)
				mustOK(t, c, toolCheck, `{"name":"test"}`)
				if e := decodeAs[statusReport](t, mustOK(t, c, toolCheckStatus)).Checks[1]; e.LastAttempt != nil || e.LastRun.Run != 2 {
					t.Errorf("after a newer run: %+v", e)
				}
				m.setRun(func(context.Context, workspace.Plan) (workspace.RunResult, error) {
					return workspace.RunResult{}, tc.err
				})
				c.do(toolCheck, `{"name":"test"}`)
				res, err := runReturn(t, c.r)
				if err != nil {
					t.Fatal(err)
				}
				var ret struct {
					Checks []returnedEntry `json:"checks"`
				}
				if err := json.Unmarshal([]byte(tools.Text(res)), &ret); err != nil {
					t.Fatal(err)
				}
				if r := ret.Checks[1]; r.LastRun != 2 || r.State != statePassed || r.TreeIsRun != "true" {
					t.Errorf("return after an attempt: %+v", r)
				}
			})
		})
	}
}

func TestOnlyTheNotesTheBoxKnowsAreShown(t *testing.T) {
	known := []string{
		"the place was made before trees had names, so the run has no tree name",
		"sub/repo has no tree name: its exclude rules are over the 65536 bytes the maker records",
		"the baseline build did not finish cleanly: command 1 exited 2, it timed out; what was built is kept",
		"the build container ended during build command 2, so the commands after it did not run",
		"the plan's time was spent in the build step, so the run step did not run",
		"the output of {out} was dropped because the place ended",
		"out/t.test is not a regular file, so it was not kept",
		"out/a b.txt would pass the 1048576 bytes kept in all, so it was not kept",
		"out/x could not be opened, so it was not kept",
	}
	unknown := []string{
		"checkout: abandon x: failed in /home/someone/state",
		"out/x is not a regular file, so it was not kept /home/someone/state",
		"out//etc/passwd could not be opened, so it was not kept",
		"/home/someone/state has no tree name: its exclude rules are over the 1 bytes the maker records",
		"the baseline build did not finish cleanly: /home/x; what was built is kept",
		"something new the maker learned [/tmp/a b]",
	}
	m := newCheckMaker(t)
	m.runFn = func(_ context.Context, p workspace.Plan) (workspace.RunResult, error) {
		return m.result(p, func(r *workspace.RunResult) { r.Notes = append(slices.Clone(known), unknown...) }), nil
	}
	c := madeCheckBox(t, m, false, nil)
	text := mustOK(t, c, toolCheck, `{"name":"test"}`)
	rep := decodeAs[checkReport](t, text)
	if !slices.Equal(rep.Notes, known) || rep.NotesDropped != len(unknown) {
		t.Errorf("notes %q, dropped %d; want the known ones and %d dropped", rep.Notes, rep.NotesDropped, len(unknown))
	}
	if strings.Contains(text, "/home/") || strings.Contains(text, "/tmp/a") {
		t.Errorf("a result holds a host path: %s", text)
	}
}

// The tools' paths are relative to the workspace root, which is the place's
// work directory: the location's directory below the Workdir. The patterns are
// relative to the location.
func TestTheGuardReadsPathsRelativeToTheWorkdir(t *testing.T) {
	plan := workspace.Plan{
		Run:     []workspace.PlanCommand{{Argv: []string{"x"}}},
		Restore: []string{"repoA/tests/**", "repoB/x_test.go", "top_test.go"},
	}
	for _, tc := range []struct {
		name, workdir, path string
		refused             bool
	}{
		{"a folder of repositories: the pattern's own path", "", "repoA/tests/f", true},
		{"a folder of repositories: another repository", "", "repoC/tests/f", false},
		{"a folder of repositories: a literal", "", "repoB/x_test.go", true},
		{"the location's top", "", "top_test.go", true},
		{"a workdir: a relative path is below it", "repoA", "tests/f", true},
		{"a workdir: the same relative path names another file", "repoB", "tests/f", false},
		{"a workdir: a literal below it", "repoB", "x_test.go", true},
		{"a workdir: the location's top is not the root", "repoA", "top_test.go", false},
		{"a workdir: a path with .. that stays in the root", "repoA", "tests/../tests/f", true},
		{"a workdir: a path that leaves the root names nothing", "repoA", "../repoB/x_test.go", false},
		{"a workdir: an absolute path in the root", "repoA", "@/tests/f", true},
		{"a workdir: an absolute path outside the root", "repoA", "/elsewhere/tests/f", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newCheckMaker(t)
			m.workdir = tc.workdir
			c := madeCheckBox(t, m, false, func(o *Options) {
				o.Checks = map[string]Check{"t": {Plan: plan, RefuseWrites: true}}
			})
			p := strings.Replace(tc.path, "@", m.dir, 1)
			text, isErr := c.do("write", fmt.Sprintf(`{"path":%q,"content":"x"}`, p))
			if got := isErr && strings.Contains(text, `check "t"`); got != tc.refused {
				t.Errorf("write %s with workdir %q: refused = %v (%q, error %v); want %v", tc.path, tc.workdir, got, text, isErr, tc.refused)
			}
		})
	}
}

func TestNotesAreClippedAndOnlyPlainTextIsShown(t *testing.T) {
	long := "out/" + strings.Repeat("é", 400) + " is not a regular file, so it was not kept"
	clipped := clipNote(long)
	if !strings.Contains(clipped, " bytes not shown]") || !utf8.ValidString(clipped) || len(clipped) > maxNoteBytes+40 {
		t.Errorf("a long note clipped to %d bytes: %q", len(clipped), clipped)
	}
	if short := "out/x is not a regular file, so it was not kept"; clipNote(short) != short {
		t.Errorf("a short note was changed: %q", clipNote(short))
	}
	// Every rune boundary cut is valid UTF-8.
	for i := 0; i < 4; i++ {
		if c := clipNote(strings.Repeat("x", maxNoteBytes-i) + strings.Repeat("€", 5)); !utf8.ValidString(c) {
			t.Errorf("a cut inside a rune (%d): %q", i, c)
		}
	}
	base := "out/%s is not a regular file, so it was not kept"
	for _, tc := range []struct {
		name, ch string
		kept     bool
	}{
		{"plain", "a b", true},
		{"a tab", "a\tb", false},
		{"a newline", "a\nb", false},
		{"DEL", "a\x7fb", false},
		{"a right-to-left override", "a\u202eb", false},
		{"an embedding", "a\u202ab", false},
		{"an isolate", "a\u2066b", false},
		{"the last isolate", "a\u2069b", false},
		{"just outside the bidi range", "a\u202fb", true},
		{"just outside the isolates", "a\u206ab", true},
	} {
		kept, dropped := keepNotes([]string{fmt.Sprintf(base, tc.ch)})
		if (len(kept) == 1) != tc.kept || dropped != map[bool]int{true: 0, false: 1}[tc.kept] {
			t.Errorf("%s: kept %q, dropped %d; want kept = %v", tc.name, kept, dropped, tc.kept)
		}
	}
	// What the build step changed is said, by paths in the place and no host path.
	again := "the build step changed what the plan restores or removes: 2 put back or removed again before the run step: "
	if kept, dropped := keepNotes([]string{again + "a_test.go, sub/conftest.py", again + "a_test.go", again + "/home/person/a_test.go", again + "a\n_test.go"}); len(kept) != 2 || dropped != 2 {
		t.Errorf("notes of the build step: kept %q, dropped %d", kept, dropped)
	}
	// A result carries the clipped note.
	m := newCheckMaker(t)
	m.runFn = func(_ context.Context, p workspace.Plan) (workspace.RunResult, error) {
		return m.result(p, func(r *workspace.RunResult) { r.Notes = []string{long} }), nil
	}
	c := madeCheckBox(t, m, false, nil)
	rep := decodeAs[checkReport](t, mustOK(t, c, toolCheck, `{"name":"test"}`))
	if len(rep.Notes) != 1 || !strings.Contains(rep.Notes[0], "bytes not shown]") || rep.NotesDropped != 0 {
		t.Errorf("notes %q, dropped %d", rep.Notes, rep.NotesDropped)
	}
}

// The same protected file, written once by a path relative to the workspace
// root and once by an absolute path in it, is refused both times when the place
// has a Workdir: both are repoA/x_test.go to the check. The tools' root is the
// place's work directory, which is location/workdir, the descriptor's Root (the
// maker starts the place there, and the docker test pins that for the real
// maker); if that changes, this is the join to revisit.
func TestTheGuardRefusesTheSameFileByARelativeAndAnAbsolutePath(t *testing.T) {
	m := newCheckMaker(t)
	m.workdir = "repoA"
	c := madeCheckBox(t, m, false, func(o *Options) {
		o.Checks = map[string]Check{"t": {RefuseWrites: true, Plan: workspace.Plan{
			Run: []workspace.PlanCommand{{Argv: []string{"x"}}}, Restore: []string{"repoA/x_test.go"},
		}}}
	})
	for _, p := range []string{"x_test.go", "./x_test.go", m.dir + "/x_test.go", m.dir + "/sub/../x_test.go"} {
		text, isErr := c.do("write", fmt.Sprintf(`{"path":%q,"content":"x"}`, p))
		if !isErr || !strings.Contains(text, `check "t"`) {
			t.Errorf("write %s gave %q, %v; want it refused", p, text, isErr)
		}
	}
	if _, err := os.Stat(filepath.Join(m.dir, "x_test.go")); err == nil {
		t.Error("a refused write made the file")
	}
	// The same file is not protected when the Workdir is another directory.
	if text, isErr := c.do("write", fmt.Sprintf(`{"path":%q,"content":"x"}`, m.dir+"/../x_test.go")); strings.Contains(text, `check "t"`) {
		t.Errorf("a path outside the root was refused as the check's: %q, %v", text, isErr)
	}
}

// pinMaker is a checkMaker that reads the pin: the files the person has.
type pinMaker struct {
	*checkMaker
	pmu   sync.Mutex
	has   map[string]bool
	err   error
	asked [][]string
}

func (m *pinMaker) PinHas(_ context.Context, _ string, paths []string) ([]bool, error) {
	m.pmu.Lock()
	defer m.pmu.Unlock()
	m.asked = append(m.asked, slices.Clone(paths))
	if m.err != nil {
		return nil, m.err
	}
	out := make([]bool, len(paths))
	for i, p := range paths {
		out[i] = m.has[p]
	}
	return out, nil
}

func (m *pinMaker) askedPaths() [][]string {
	m.pmu.Lock()
	defer m.pmu.Unlock()
	return slices.Clone(m.asked)
}

// pinBox is a made box over a maker that reads the pin, whose check "t" refuses
// writes to the test files by the root's new grammar.
func pinBox(t *testing.T, pm *pinMaker) cli {
	t.Helper()
	return madeCheckBox(t, pm.checkMaker, false, func(o *Options) {
		o.Maker = pm
		o.Checks = map[string]Check{"t": {RefuseWrites: true, Plan: workspace.Plan{
			Run: []workspace.PlanCommand{{Argv: []string{"x"}}}, Restore: []string{"**/*_test.go", "**/testdata/**"},
		}}}
	})
}

func TestTheGuardIsExactWhenTheMakerReadsThePin(t *testing.T) {
	pm := &pinMaker{checkMaker: newCheckMaker(t), has: map[string]bool{"a_test.go": true, "pkg/b_test.go": true, "pkg/testdata/in.txt": true}}
	c := pinBox(t, pm)
	for _, tc := range []struct {
		tool, path string
		refused    bool
	}{
		{"write", "a_test.go", true},
		{"write", "pkg/b_test.go", true},
		{"write", "pkg/testdata/in.txt", true},
		{"edit", "pkg/b_test.go", true},
		{"write", "extra_test.go", false},
		{"write", "pkg/new_test.go", false},
		{"write", "pkg/testdata/new.txt", false},
		{"write", "pkg/a.go", false},
	} {
		args := fmt.Sprintf(`{"path":%q,"content":"x"}`, tc.path)
		if tc.tool == "edit" {
			args = fmt.Sprintf(`{"path":%q,"old_string":"x","new_string":"y"}`, tc.path)
		}
		text, isErr := c.do(tc.tool, args)
		got := isErr && strings.Contains(text, `check "t" restores it, so an edit does not count; new files under the same pattern are kept`)
		if got != tc.refused {
			t.Errorf("%s %s: refused = %v (%q); want %v", tc.tool, tc.path, got, text, tc.refused)
		}
		if _, err := os.Stat(filepath.Join(pm.dir, tc.path)); tc.tool == "write" && (err == nil) == tc.refused {
			t.Errorf("write %s: file exists = %v with refused = %v", tc.path, err == nil, tc.refused)
		}
	}
	// A path no pattern names is never put to the pin.
	for _, a := range pm.askedPaths() {
		if len(a) != 1 || a[0] == "pkg/a.go" {
			t.Errorf("the pin was asked about %v", a)
		}
	}
	// The statement and the tool description say what is refused.
	if d := descriptionOf(t, c.r, toolCheck); !strings.Contains(d, "for the person's existing files; new files there are kept") {
		t.Errorf("the description does not say the guard is exact: %s", d)
	}
	p, err := c.r.Place(bounded(t))
	if err != nil || p == nil || !strings.Contains(p.Notes[len(p.Notes)-1].Text, "new files there are kept") {
		t.Errorf("the statement: %+v, %v", p, err)
	}
}

func TestTheGuardRefusesNothingWithoutAPin(t *testing.T) {
	pm := &pinMaker{checkMaker: newCheckMaker(t), err: fmt.Errorf("%w: resumed", workspace.ErrNoPin)}
	c := pinBox(t, pm)
	if text, isErr := c.do("write", `{"path":"a_test.go","content":"x"}`); isErr {
		t.Errorf("a write with no pin was refused: %q", text)
	}
}

func TestTheGuardFailsClosedWhenThePinCannotBeRead(t *testing.T) {
	pm := &pinMaker{checkMaker: newCheckMaker(t), err: errors.New("git failed in /home/someone/state")}
	c := pinBox(t, pm)
	text, isErr := c.do("write", `{"path":"a_test.go","content":"x"}`)
	if !isErr || !strings.Contains(text, "reference ") || strings.Contains(text, "/home/") {
		t.Errorf("a write with an unreadable pin gave %q, %v; want a refusal with a reference", text, isErr)
	}
	if _, err := os.Stat(filepath.Join(pm.dir, "a_test.go")); err == nil {
		t.Error("the write was done")
	}
	pm.cmu.Lock()
	logged := slices.Clone(pm.logged)
	pm.cmu.Unlock()
	if len(logged) != 1 || !strings.Contains(logged[0], "/home/someone/state") {
		t.Errorf("the log holds %v; want the maker's text under the reference", logged)
	}
}

// Before a place is made the check tools still claim what they are: an empty claim
// is read by a policy as one that could not say.
func TestTheCheckToolsClaimSomethingBeforeAPlaceIsMade(t *testing.T) {
	m := newCheckMaker(t)
	r := client(t, newBox(t, checkOptions(m)))
	for _, c := range []struct{ tool, args, want string }{
		{toolCheck, `{"name":"test"}`, "check:run:test"},
		{toolCheckStatus, `{}`, "check:status"},
		{toolCheckOutput, `{"run":1,"step":"run","command":0}`, "check:output"},
	} {
		f, err := r.Facts(bounded(t), call(c.tool, c.args))
		if err != nil || len(f.Calls) != 1 || f.Calls[0].Text != c.want {
			t.Errorf("%s before make claims %+v, %v; want %s", c.tool, f.Calls, err, c.want)
		}
	}
	// After make they add the place.
	if _, err := mk(t, r, `{}`); err != nil {
		t.Fatal(err)
	}
	f, err := r.Facts(bounded(t), call(toolCheckStatus, `{}`))
	if err != nil || len(f.Calls) != 2 || !strings.HasPrefix(f.Calls[0].Text, "place:") || f.Calls[1].Text != "check:status" {
		t.Errorf("check_status after make claims %+v, %v", f.Calls, err)
	}
	// A dir only filters in a box: it is claimed, and nothing is looked for.
	f, err = r.Facts(bounded(t), call(toolCheckStatus, `{"dir":"nope"}`))
	if err != nil || len(f.Calls) != 2 || f.Calls[1].Text != "check:status:nope" {
		t.Errorf("check_status with a dir claims %+v, %v", f.Calls, err)
	}
	if text, isErr := callText(t, r, toolCheckStatus, `{"dir":"nope"}`); isErr || !strings.Contains(text, `"note":"no check runs at or below \"nope\""`) {
		t.Errorf("check_status with a dir: %q, %v", text, isErr)
	}
}

// The location a reader names a report's files from is the place's root less its work
// directory, which is where a run's tree is mounted.
func TestLocationRootIsTheLocationAsARunMountsIt(t *testing.T) {
	for _, tc := range []struct {
		made          bool
		root, workdir string
		want          string
	}{
		{false, "/work/repo", "", ""},
		{true, "/work/repo", "", "/work/repo"},
		{true, "/work/repo", ".", "/work/repo"},
		{true, "/work/repo/svc/api", "svc/api", "/work/repo"},
	} {
		s := &session{made: tc.made, m: workspace.Made{Workdir: tc.workdir, Descriptor: workspace.Descriptor{Root: tc.root}}}
		if got := s.locationRoot(); got != tc.want {
			t.Errorf("root %q, workdir %q: %q, want %q", tc.root, tc.workdir, got, tc.want)
		}
	}
}
