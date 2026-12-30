package check_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agenttool"
	workspace "github.com/ChristopherDavenport/agentworkspace"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/check"
	"github.com/ChristopherDavenport/workspace-mcp/connect"
	"github.com/ChristopherDavenport/workspace-mcp/offer"
	"github.com/ChristopherDavenport/workspace-mcp/tools"
	"github.com/ChristopherDavenport/workspace-mcp/toolset"
)

func sh(script string) workspace.PlanCommand {
	return workspace.PlanCommand{Argv: []string{"sh", "-c", script}}
}

func run(cmds ...workspace.PlanCommand) workspace.Plan { return workspace.Plan{Run: cmds} }

type kit struct {
	t     *testing.T
	dir   string
	state string
	r     *connect.Remote
	src   *check.InPlace
}

// newKit serves checks in place over a directory holding files, a git repository
// when git is set, with the state dir apart from it.
func newKit(t *testing.T, files map[string]string, git bool, checks map[string]check.Check, kept int, clip int) *kit {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if git {
		for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"add", "."}, {"-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "-m", "init"}} {
			cmd := exec.Command("git", args...)
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "HOME="+dir, "GIT_CONFIG_NOSYSTEM=1")
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v: %v\n%s", args, err, out)
			}
		}
	}
	ws, err := workspace.NewLocal(dir, tools.DefaultEnv(nil))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ws.Close() })
	f := tools.NewFiles(ws)
	state := filepath.Join(t.TempDir(), "state")
	if kept == 0 {
		kept = 8
	}
	src, err := check.NewInPlace(f, state, kept)
	if err != nil {
		t.Fatal(err)
	}
	eng, err := check.New(check.Options{
		Checks: checks, Source: src, KeptRuns: kept, ClipBytes: clip,
		Intro:  "Run a named check in place. The checks:",
		Covers: "tracked files and untracked files git does not ignore",
		Definitive: func(workspace.RunResult) (bool, string) {
			return false, "the check ran in place, over files this session can write"
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	srv, err := offer.NewServer(offer.ServeOptions{Name: "t", Version: "1"}, toolset.Env{Workspace: ws, Files: f},
		func(toolset.Env) (toolset.Set, error) { return eng.Set(), nil })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	st, ct := sdk.NewInMemoryTransports()
	if _, err := srv.Connect(context.Background(), st, nil); err != nil {
		t.Fatal(err)
	}
	r, err := connect.Connect(context.Background(), ct, connect.ConnectOptions{Name: "c", Version: "1"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	return &kit{t: t, dir: dir, state: state, r: r, src: src}
}

func (k *kit) call(tool, args string, tasks bool) (string, bool) {
	k.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	k.t.Cleanup(cancel)
	if tasks {
		ctx = agenttool.ContextWithTasks(ctx, &agenttool.LocalTasks{})
	} else {
		ctx = agenttool.ContextWithTasks(ctx, nil)
	}
	res, err := k.r.Call(ctx, connect.Call{Tool: tool, Call: agenttool.Call{ID: tool, Args: json.RawMessage(args)}})
	if res.Task != nil {
		select {
		case <-res.Task.Done():
		case <-time.After(60 * time.Second):
			k.t.Fatal("the task did not end")
		}
		st, serr := res.Task.State(context.Background())
		if serr != nil || st.Result == nil {
			k.t.Fatalf("task state: %+v, %v", st, serr)
		}
		return st.Result.Output.Text, st.Err != nil
	}
	if err != nil {
		return err.Error(), true
	}
	return tools.Text(res), false
}

func (k *kit) must(tool, args string) string {
	k.t.Helper()
	text, isErr := k.call(tool, args, false)
	if isErr {
		k.t.Fatalf("%s %s: %s", tool, args, text)
	}
	return text
}

func (k *kit) report(name string) check.Report {
	k.t.Helper()
	var rep check.Report
	text := k.must("check", `{"name":"`+name+`"}`)
	if err := json.Unmarshal([]byte(text), &rep); err != nil {
		k.t.Fatalf("check answered %q: %v", text, err)
	}
	if strings.Contains(text, k.state) || strings.Contains(text, k.dir) {
		k.t.Errorf("a result holds a host path: %s", text)
	}
	return rep
}

func (k *kit) status() check.StatusReport {
	k.t.Helper()
	var st check.StatusReport
	text := k.must("check_status", `{}`)
	if err := json.Unmarshal([]byte(text), &st); err != nil {
		k.t.Fatalf("status %q: %v", text, err)
	}
	return st
}

func plans() map[string]check.Check {
	return map[string]check.Check{
		"ok":  {Plan: run(sh("echo hello from ok")), Description: "passes"},
		"bad": {Plan: run(sh("echo oops; exit 3"))},
		"tree": {Plan: workspace.Plan{
			Build: []workspace.PlanCommand{sh("echo built > {out}/x")},
			Run:   []workspace.PlanCommand{sh("cat {out}/x")},
		}},
	}
}

func TestAPassingAndAFailingPlanRunInPlaceAndSayTheyAreNotDefinitive(t *testing.T) {
	k := newKit(t, map[string]string{"a.txt": "a\n"}, true, plans(), 0, 0)
	for _, tasks := range []bool{false, true} {
		var rep check.Report
		text, isErr := k.call("check", `{"name":"ok"}`, tasks)
		if isErr {
			t.Fatalf("check: %s", text)
		}
		if err := json.Unmarshal([]byte(text), &rep); err != nil {
			t.Fatal(err)
		}
		if rep.State != check.StatePassed || rep.Definitive || !strings.Contains(rep.NotDefinitive, "in place") || len(rep.Trees) != 1 {
			t.Errorf("a passing plan (tasks %v): %+v", tasks, rep)
		}
		if out := rep.Steps.Run.Commands[0].Output; out != "hello from ok\n" {
			t.Errorf("output %q", out)
		}
	}
	bad := k.report("bad")
	if bad.State != check.StateFailed || !strings.Contains(bad.Why, "exited 3") || bad.Steps.Run.Commands[0].Exit != 3 || bad.Steps.Run.Commands[0].Output != "oops\n" {
		t.Errorf("a failing plan: %+v", bad)
	}
	// {out}: the build writes it and the run reads it.
	tree := k.report("tree")
	if tree.State != check.StatePassed || tree.Steps.Run.Commands[0].Output != "built\n" || tree.Unsplit {
		t.Errorf("a plan with {out}: %+v", tree)
	}
	// The state is kept apart from the served directory, privately.
	if fi, err := os.Stat(k.state); err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("the state dir: %v, %v", fi, err)
	}
	if _, err := os.Stat(filepath.Join(k.dir, "runs")); err == nil {
		t.Error("the served directory holds the runs")
	}
}

func TestAWriteBetweenARunAndStatusFlipsTreeIsRun(t *testing.T) {
	k := newKit(t, map[string]string{"a.txt": "a\n", ".gitignore": "ignored\n"}, true, plans(), 0, 0)
	k.report("ok")
	st := k.status()
	if e := st.Checks[indexOf(st, "ok")]; e.LastRun == nil || e.LastRun.TreeIsRun != "true" || !slices.Equal(st.Done, []string{"ok"}) {
		t.Fatalf("status after a run: %+v", st)
	}
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(k.dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("a.txt", "changed\n")
	if st := k.status(); st.Checks[indexOf(st, "ok")].LastRun.TreeIsRun != "false" || len(st.Done) != 0 {
		t.Errorf("after a write: %+v", st)
	}
	write("a.txt", "a\n")
	if st := k.status(); st.Checks[indexOf(st, "ok")].LastRun.TreeIsRun != "true" {
		t.Errorf("after restoring: %+v", st)
	}
	write("ignored", "x\n")
	if st := k.status(); st.Checks[indexOf(st, "ok")].LastRun.TreeIsRun != "true" {
		t.Errorf("an ignored file: %+v", st)
	}
	write("new.txt", "n\n")
	if st := k.status(); st.Checks[indexOf(st, "ok")].LastRun.TreeIsRun != "false" {
		t.Errorf("a new file: %+v", st)
	}
}

func indexOf(st check.StatusReport, name string) int {
	for i, e := range st.Checks {
		if e.Check == name {
			return i
		}
	}
	return -1
}

func TestADirectoryThatIsNotARepositoryHasNoTreeName(t *testing.T) {
	k := newKit(t, map[string]string{"a.txt": "a\n"}, false, plans(), 0, 0)
	rep := k.report("ok")
	if rep.State != check.StatePassed || len(rep.Trees) != 0 || !slices.Contains(rep.Notes, "the directory is not a git repository, so the run has no tree name") {
		t.Errorf("a run outside a repository: %+v", rep)
	}
	st := k.status()
	e := st.Checks[indexOf(st, "ok")]
	if e.LastRun == nil || e.LastRun.TreeIsRun != "unknown" || e.LastRun.Reason == "" || len(st.Done) != 0 {
		t.Errorf("status outside a repository: %+v", e)
	}
}

func TestTheTimeoutAndTheOutputBoundEndAStep(t *testing.T) {
	cs := map[string]check.Check{
		"slow": {Plan: workspace.Plan{Run: []workspace.PlanCommand{sh("sleep 20")}, TimeoutSeconds: 1}},
		"loud": {Plan: workspace.Plan{Run: []workspace.PlanCommand{sh("yes | head -c 1000000; sleep 20"), sh("echo never")}, MaxOutputBytes: 1000}},
		"stop": {Plan: workspace.Plan{Build: []workspace.PlanCommand{sh("exit 1")}, Run: []workspace.PlanCommand{sh("echo run")}}},
		"nope": {Plan: run(workspace.PlanCommand{Argv: []string{"no-such-program-here"}})},
	}
	k := newKit(t, map[string]string{"a": "a"}, false, cs, 0, 0)
	slow := k.report("slow")
	if slow.State != check.StateFailed || !strings.Contains(slow.Why, "timed out") || !slow.Steps.Run.Commands[0].TimedOut {
		t.Errorf("a timeout: %+v", slow)
	}
	loud := k.report("loud")
	if loud.State != check.StateFailed || !loud.Steps.Run.Commands[0].Overflow || loud.Steps.Run.Commands[0].Bytes > 1000 || loud.Steps.Run.Commands[1].Ran {
		t.Errorf("the output bound: %+v", loud.Steps.Run)
	}
	stop := k.report("stop")
	if stop.State != check.StateFailed || !strings.Contains(stop.Why, "build command 0") || stop.Steps.Run.Commands[0].Ran || stop.Steps.Run.Ran {
		t.Errorf("a failing build step: %+v", stop)
	}
	nope := k.report("nope")
	if nope.State != check.StateFailed || !strings.Contains(nope.Why, "did not run") {
		t.Errorf("a program that is not there: %+v", nope)
	}
}

func TestOutputIsClippedPagedAndKeptRunsAreEvicted(t *testing.T) {
	big := "for i in $(seq 1 2000); do echo line$i; done"
	cs := map[string]check.Check{"big": {Plan: run(sh(big))}, "small": {Plan: run(sh("echo s"))}}
	k := newKit(t, map[string]string{"a": "a"}, false, cs, 2, 200)
	rep := k.report("big")
	out := rep.Steps.Run.Commands[0].Output
	if !strings.Contains(out, "bytes cut from the start") || !strings.HasSuffix(out, "line2000\n") || len(out) > 400 {
		t.Errorf("clipped output: %q", out)
	}
	var page check.OutputRead
	text := k.must("check_output", `{"run":1,"step":"run","command":0,"limit":20}`)
	if err := json.Unmarshal([]byte(text), &page); err != nil || page.Output != "line1\nline2\nline3\nli" || page.NextOffset != 20 || page.Size < 10000 || page.EOF {
		t.Errorf("a page: %q, %+v, %v", text, page, err)
	}
	if err := json.Unmarshal([]byte(k.must("check_output", `{"run":1,"step":"run","command":0,"offset":20,"limit":6}`)), &page); err != nil || page.Output != "ne4\nli" {
		t.Errorf("the next page: %+v", page)
	}
	// Two runs more: with two kept, run 1 is expired and its directory gone.
	k.report("small")
	k.report("small")
	var gone check.OutputRead
	if err := json.Unmarshal([]byte(k.must("check_output", `{"run":1,"step":"run","command":0}`)), &gone); err != nil || !gone.Expired {
		t.Errorf("an evicted run: %+v, %v", gone, err)
	}
	ents, err := os.ReadDir(filepath.Join(k.state, "runs"))
	if err != nil || len(ents) != 2 {
		t.Errorf("the kept runs on disk: %v, %v", ents, err)
	}
	if _, isErr := k.call("check_output", `{"run":9,"step":"run","command":0}`, false); !isErr {
		t.Error("a run that was never made was answered")
	}
	// The id of the task a check became is not its run's number.
	_, err = k.r.Facts(context.Background(), connect.Call{Tool: "check_output", Call: agenttool.Call{ID: "x", Args: json.RawMessage(`{"run":"a1b2c3","step":"run","command":0}`)}})
	if err == nil || !strings.Contains(err.Error(), `"a1b2c3"`) || !strings.Contains(err.Error(), "check_status") {
		t.Errorf("a task's id as the run: %v; want where the number is", err)
	}
}

func TestTheClaimsAreTheSameInEveryMode(t *testing.T) {
	k := newKit(t, map[string]string{"a": "a"}, false, plans(), 0, 0)
	for tool, c := range map[string]struct{ args, want string }{
		"check":        {`{"name":"ok"}`, "check:run:ok"},
		"check_status": {`{}`, "check:status"},
		"check_output": {`{"run":1,"step":"run","command":0}`, "check:output"},
	} {
		f, err := k.r.Facts(context.Background(), connect.Call{Tool: tool, Call: agenttool.Call{ID: tool, Args: json.RawMessage(c.args)}})
		if err != nil || len(f.Calls) != 1 || f.Calls[0].Text != c.want {
			t.Errorf("%s claims %+v, %v; want %q", tool, f.Calls, err, c.want)
		}
	}
	if text, isErr := k.call("check", `{"name":"ok","plan":{}}`, false); !isErr || !strings.Contains(text, "plan") {
		t.Errorf("a call with a plan: %q, %v", text, isErr)
	}
	if text, isErr := k.call("check", `{"name":"zzz"}`, false); !isErr || !strings.Contains(text, "bad, ok, tree") {
		t.Errorf("an unknown check: %q", text)
	}
}

func TestPlansThatOnlyAMadePlaceCanHonourAreRefused(t *testing.T) {
	base := workspace.Plan{Run: []workspace.PlanCommand{sh("true")}}
	for _, tc := range []struct {
		name string
		mut  func(*check.Check)
		want string
	}{
		{"restore", func(c *check.Check) { c.Plan.Restore = []string{"**/*_test.go"} }, "restore"},
		{"remove", func(c *check.Check) { c.Plan.Remove = []string{"x/**"} }, "remove"},
		{"baseline", func(c *check.Check) {
			c.Plan.Baseline = &workspace.Baseline{Build: []workspace.PlanCommand{sh("true")}}
		}, "baseline"},
		{"refuse_writes", func(c *check.Check) { c.RefuseWrites = true; c.Plan.Restore = []string{"a/**"} }, "restore"},
		{"timeout", func(c *check.Check) { c.Plan.TimeoutSeconds = 7200 }, "timeout_seconds"},
		{"output", func(c *check.Check) { c.Plan.MaxOutputBytes = 1 << 40 }, "max_output_bytes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := check.Check{Plan: base}
			tc.mut(&c)
			err := check.ValidateInPlace(map[string]check.Check{"t": c})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("ValidateInPlace = %v; want an error naming %q", err, tc.want)
			}
		})
	}
	if err := check.ValidateInPlace(map[string]check.Check{"t": {Plan: workspace.Plan{
		Build: []workspace.PlanCommand{sh("true")}, Run: []workspace.PlanCommand{{Argv: []string{"{out}/x"}, Dir: "sub", Env: map[string]string{"A": "{out}"}}},
		TimeoutSeconds: 60, MaxOutputBytes: 1 << 20}}}); err != nil {
		t.Errorf("a plan with every member honoured: %v", err)
	}
}

func TestNoCallOfTheCheckSetClaimsNothing(t *testing.T) {
	k := newKit(t, map[string]string{"a": "a"}, false, plans(), 0, 0)
	for _, c := range []struct{ tool, args string }{
		{"check", `{"name":"ok"}`}, {"check", `{"name":"nope"}`}, {"check_status", `{}`},
		{"check_output", `{"run":1,"step":"run","command":0}`}, {"check_output", `{"run":0,"step":"x","command":0}`},
	} {
		f, err := k.r.Facts(context.Background(), connect.Call{Tool: c.tool, Call: agenttool.Call{ID: "x", Args: json.RawMessage(c.args)}})
		if err != nil || len(f.Calls) == 0 {
			t.Errorf("%s %s claims %+v, %v", c.tool, c.args, f.Calls, err)
		}
	}
}

// Two serve processes on one directory share the state directory: their run
// numbers never collide, and one never removes a run the other may be writing.
func TestTwoProcessesOnOneDirectoryShareTheStateDirSafely(t *testing.T) {
	dir := t.TempDir()
	ws, err := workspace.NewLocal(dir, tools.DefaultEnv(nil))
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	f := tools.NewFiles(ws)
	state := filepath.Join(t.TempDir(), "state")
	a, err := check.NewInPlace(f, state, 1)
	if err != nil {
		t.Fatal(err)
	}
	b, err := check.NewInPlace(f, state, 1)
	if err != nil {
		t.Fatal(err)
	}
	plan := run(sh("echo hi"))
	var mu sync.Mutex
	dirs := map[string]bool{}
	var wg sync.WaitGroup
	for _, src := range []*check.InPlace{a, b} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 8 {
				res, err := src.Run(context.Background(), plan)
				if err != nil {
					t.Errorf("run: %v", err)
					return
				}
				mu.Lock()
				if dirs[res.Dir] {
					t.Errorf("two runs share the directory %s", res.Dir)
				}
				dirs[res.Dir] = true
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if len(dirs) != 16 {
		t.Errorf("%d distinct run directories for 16 runs", len(dirs))
	}
	// B's run in progress (a fresh directory it made) survives A's evictions.
	res, err := b.Run(context.Background(), plan)
	if err != nil {
		t.Fatal(err)
	}
	for range 5 {
		if _, err := a.Run(context.Background(), plan); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(res.Dir); err != nil {
		t.Errorf("a run of the other process was removed: %v", err)
	}
	// The runs a process made itself are evicted by it, beyond the ones kept: the
	// last of A's remains, and the first of each is gone.
	ents, err := os.ReadDir(filepath.Join(state, "runs"))
	if err != nil {
		t.Fatal(err)
	}
	if len(ents) >= 16 {
		t.Errorf("nothing was evicted: %d runs on disk", len(ents))
	}
}

// A number the other process had and evicted is not given to a new run: what was
// told of that number would then name another run's output.
func TestAnEvictedRunsNumberIsNotTakenByTheOtherProcess(t *testing.T) {
	ws, err := workspace.NewLocal(t.TempDir(), tools.DefaultEnv(nil))
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	f := tools.NewFiles(ws)
	state := filepath.Join(t.TempDir(), "state")
	a, err := check.NewInPlace(f, state, 1)
	if err != nil {
		t.Fatal(err)
	}
	b, err := check.NewInPlace(f, state, 1)
	if err != nil {
		t.Fatal(err)
	}
	var last workspace.RunResult
	for range 3 { // 1 and 2 are evicted
		if last, err = a.Run(context.Background(), run(sh("echo hi"))); err != nil {
			t.Fatal(err)
		}
	}
	res, err := b.Run(context.Background(), run(sh("echo hi")))
	if err != nil {
		t.Fatal(err)
	}
	if got := filepath.Base(res.Dir); got != "4" {
		t.Errorf("the run after %s of the other process is %s, want 4", filepath.Base(last.Dir), got)
	}
}

// A run of the other process that is not over does not push out the one just made.
func TestARunIsKeptBesideALaterOneOfTheOtherProcess(t *testing.T) {
	dir := t.TempDir()
	ws, err := workspace.NewLocal(dir, tools.DefaultEnv(nil))
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	f := tools.NewFiles(ws)
	state := filepath.Join(t.TempDir(), "state")
	start := func(plan workspace.Plan) chan workspace.RunResult {
		p, err := check.NewInPlace(f, state, 1)
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan workspace.RunResult, 1)
		go func() {
			res, err := p.Run(context.Background(), plan)
			if err != nil {
				t.Errorf("run: %v", err)
			}
			done <- res
		}()
		return done
	}
	const until = "touch %s; until [ -e %s ]; do sleep 0.01; done"
	first := start(run(sh(fmt.Sprintf(until, "a", "b"))))
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if _, err := os.Stat(filepath.Join(dir, "a")); err == nil {
			break
		} else if time.Now().After(deadline) {
			t.Fatal("the first run did not start")
		}
	}
	second := start(run(sh(fmt.Sprintf(until, "b", "end"))))
	res := <-first
	if _, err := os.Stat(filepath.Join(res.Dir, "run-0.out")); err != nil {
		t.Errorf("the run that has just ended is gone: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "end"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	<-second
}

// The status and the output of a run say that an in-place result is not proof.
func TestEveryResultOfAnInPlaceCheckSaysItIsNotDefinitive(t *testing.T) {
	k := newKit(t, map[string]string{"a": "a"}, true, plans(), 0, 0)
	rep := k.report("ok")
	if rep.Definitive || rep.NotDefinitive == "" {
		t.Fatalf("the run: %+v", rep)
	}
	st := k.status()
	e := st.Checks[indexOf(st, "ok")]
	if st.Definitive || st.NotDefinitive == "" || e.LastRun == nil || e.LastRun.Definitive || e.LastRun.NotDefinitive == "" || !slices.Equal(st.Done, []string{"ok"}) || st.Covers == "" {
		t.Errorf("status: %+v", st)
	}
	var out check.OutputRead
	if err := json.Unmarshal([]byte(k.must("check_output", `{"run":1,"step":"run","command":0}`)), &out); err != nil || out.Definitive || out.NotDefinitive == "" {
		t.Errorf("output: %+v, %v", out, err)
	}
}

// The engine a harness builds in process says what serve says.
func TestNewInPlaceEngineSaysWhatServeSays(t *testing.T) {
	dir := t.TempDir()
	ws, err := workspace.NewLocal(dir, tools.DefaultEnv(nil))
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	eng, err := check.NewInPlaceEngine(tools.NewFiles(ws), plans(), check.InPlaceOptions{Dir: dir, StateDir: filepath.Join(t.TempDir(), "s")})
	if err != nil {
		t.Fatal(err)
	}
	set := eng.Set()
	var desc string
	for _, tl := range set.Tools {
		if tl.Name() == "check" {
			desc = tl.Description()
		}
	}
	if !strings.Contains(desc, "definitive:false") || !strings.Contains(desc, "- ok: passes") {
		t.Errorf("the check tool's description: %s", desc)
	}
	var notes []string
	for _, n := range eng.Notes() {
		notes = append(notes, n.Text)
	}
	if !strings.Contains(strings.Join(notes, "\n"), "not definitive") {
		t.Errorf("the notes: %v", notes)
	}
	// What an in-place set cannot honour is refused, as serve refuses it.
	bad := map[string]check.Check{"r": {Plan: workspace.Plan{Run: []workspace.PlanCommand{sh("true")}, Restore: []string{"a"}}}}
	if _, err := check.NewInPlaceEngine(tools.NewFiles(ws), bad, check.InPlaceOptions{Dir: dir}); err == nil || !strings.Contains(err.Error(), "restore") {
		t.Errorf("a plan that restores: %v", err)
	}
}

// A derived check's program is found once, as an absolute path, and a program inside the
// served directory is refused.
func TestADerivedCheckRunsTheProgramFoundAtStartAndNotOneInTheServedDirectory(t *testing.T) {
	bindir := t.TempDir()
	prog := filepath.Join(bindir, "tool")
	if err := os.WriteFile(prog, []byte("#!/bin/sh\necho ran\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	inside := filepath.Join(dir, "bin")
	os.Mkdir(inside, 0o755)
	if err := os.WriteFile(filepath.Join(inside, "tool"), []byte("#!/bin/sh\necho planted\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	derived := func(name string) []check.Derived {
		var d check.Derived
		d.Name, d.Ecosystem, d.Dir = name, "go", ""
		d.Default.Plan = workspace.Plan{Run: []workspace.PlanCommand{{Argv: []string{"tool"}}}}
		return []check.Derived{d}
	}
	engine := func(path string) *check.Engine {
		ws, err := workspace.NewLocal(dir, []string{"PATH=" + path})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { ws.Close() })
		e, err := check.NewInPlaceEngine(tools.NewFiles(ws), nil, check.InPlaceOptions{Dir: dir, StateDir: filepath.Join(t.TempDir(), "s"), Derived: derived("go-test")})
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	e := engine(bindir)
	notes := ""
	for _, n := range e.Notes() {
		notes += n.Text + "\n"
	}
	if !strings.Contains(notes, "runs \""+prog+"\"") && !strings.Contains(notes, "runs \"") {
		t.Errorf("the notes do not say which program: %s", notes)
	}
	// The PATH has the served directory first: that program is refused, and the check not offered.
	e = engine(inside + ":" + bindir)
	notes = ""
	for _, n := range e.Notes() {
		notes += n.Text + "\n"
	}
	if !strings.Contains(notes, "not offered") || !strings.Contains(notes, "inside the served directory") || strings.Contains(notes, "check go-test") {
		t.Errorf("a program inside the served directory: %s", notes)
	}
	// Not on the PATH at all.
	e = engine(t.TempDir())
	if notes = ""; true {
		for _, n := range e.Notes() {
			notes += n.Text + "\n"
		}
	}
	if !strings.Contains(notes, "was not found on this machine's PATH") {
		t.Errorf("a program that is not there: %s", notes)
	}
}

// A directory name with a newline and a bidi character is one quoted line everywhere.
func TestAProjectDirectoryIsQuotedAndCleaned(t *testing.T) {
	var d check.Derived
	d.Name, d.Ecosystem, d.Dir = "go-test", "go\nrust", "a\nnot answered: x\u202eb"
	d.Default.Plan = workspace.Plan{Run: []workspace.PlanCommand{{Argv: []string{"go", "test"}}}}
	d.Notes = []string{"a\nforged: line\u202e"}
	ck := check.FromDerived(d, false)
	if strings.ContainsAny(ck.Origin, "\n\u202e") || !strings.Contains(ck.Origin, `"a not answered: xb"`) {
		t.Errorf("origin %q", ck.Origin)
	}
	for _, n := range ck.Notes {
		if strings.ContainsAny(n, "\n\u202e") {
			t.Errorf("note %q", n)
		}
	}
	if strings.ContainsAny(ck.Ecosystem, "\n") {
		t.Errorf("ecosystem %q", ck.Ecosystem)
	}
}

// gitIn runs git in dir, with no configuration of the machine's.
func gitIn(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "HOME="+dir, "GIT_CONFIG_NOSYSTEM=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// repo makes dir under the kit a repository with what it holds committed.
func (k *kit) repo(dir string) {
	k.t.Helper()
	at := filepath.Join(k.dir, dir)
	gitIn(k.t, at, "init", "-q", "-b", "main")
	gitIn(k.t, at, "add", ".")
	gitIn(k.t, at, "commit", "-q", "-m", "init")
}

func (k *kit) write(name, content string) {
	k.t.Helper()
	p := filepath.Join(k.dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		k.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		k.t.Fatal(err)
	}
}

// inDirs are checks that pass, one in each directory, named by their keys.
func inDirs(dirs map[string][]string) map[string]check.Check {
	out := map[string]check.Check{}
	for name, ds := range dirs {
		var p workspace.Plan
		for _, d := range ds {
			c := sh("true")
			c.Dir = d
			p.Run = append(p.Run, c)
		}
		out[name] = check.Check{Plan: p}
	}
	return out
}

// seen is each check's tree_is_run in check_status, "-" for one that has not run.
func (k *kit) seen() map[string]string {
	k.t.Helper()
	out := map[string]string{}
	for _, c := range k.status().Checks {
		out[c.Check] = "-"
		if c.LastRun != nil {
			out[c.Check] = c.LastRun.TreeIsRun
		}
	}
	return out
}

func treePaths(r check.Report) string {
	var out []string
	for _, t := range r.Trees {
		out = append(out, t.Path)
	}
	return strings.Join(out, " ")
}

func TestARunIsNamedByTheRepositoryOfItsDirectory(t *testing.T) {
	k := newKit(t, map[string]string{"a/sub/f": "1\n", "b/f": "1\n", "plain/f": "1\n"}, false,
		inDirs(map[string][]string{"a": {"a"}, "asub": {"a/sub", "a"}, "b": {"b"}, "both": {"b", "a"}, "root": {""}, "mixed": {"a", "plain"}}), 0, 0)
	k.repo("a")
	k.repo("b")
	for _, name := range []string{"a", "asub", "b"} {
		rep := k.report(name)
		if want := name[:1]; treePaths(rep) != want {
			t.Errorf("%s: trees %q, want %q (notes %v)", name, treePaths(rep), want, rep.Notes)
		}
	}
	for name, note := range map[string]string{
		"both":  "the run has no tree name: its commands are in several repositories: a, b",
		"root":  "the directory is not a git repository, so the run has no tree name",
		"mixed": "plain is not in a git repository, so the run has no tree name",
	} {
		if rep := k.report(name); len(rep.Trees) != 0 || !slices.Contains(rep.Notes, note) {
			t.Errorf("%s: trees %v, notes %q, want %q", name, rep.Trees, rep.Notes, note)
		}
	}
	got := k.seen()
	if got["a"] != "true" || got["asub"] != "true" || got["b"] != "true" || got["both"] != "unknown" || got["root"] != "unknown" {
		t.Errorf("before an edit: %v", got)
	}
	k.write("b/f", "2\n")
	if got := k.seen(); got["a"] != "true" || got["asub"] != "true" || got["b"] != "false" {
		t.Errorf("after an edit in b: %v", got)
	}
	if done := k.status().Done; strings.Join(done, " ") != "a asub" {
		t.Errorf("done = %v", done)
	}
}

func TestAnEditInANestedRepositoryIsSeen(t *testing.T) {
	k := newKit(t, map[string]string{"f": "1\n", ".gitignore": "/nested/\n"}, true,
		inDirs(map[string][]string{"outer": {""}, "nested": {"nested"}}), 0, 0)
	k.write("nested/f", "1\n")
	k.repo("nested")
	if rep := k.report("nested"); treePaths(rep) != "nested" {
		t.Fatalf("nested: trees %q, notes %v", treePaths(rep), rep.Notes)
	}
	k.report("outer")
	k.write("nested/f", "2\n")
	if got := k.seen(); got["nested"] != "false" || got["outer"] != "true" {
		t.Errorf("after an edit in the nested repository: %v", got)
	}
}

func TestARunInALinkedWorktreeIsNamed(t *testing.T) {
	k := newKit(t, map[string]string{"main/sub/f": "1\n"}, false,
		inDirs(map[string][]string{"wt": {"wt"}, "sub": {"wt/sub"}}), 0, 0)
	k.repo("main")
	gitIn(t, filepath.Join(k.dir, "main"), "worktree", "add", "-q", "-b", "other", "../wt")
	for _, name := range []string{"wt", "sub"} {
		if rep := k.report(name); treePaths(rep) != "wt" {
			t.Fatalf("%s: trees %q, notes %v", name, treePaths(rep), rep.Notes)
		}
	}
	k.write("wt/sub/f", "2\n")
	if got := k.seen(); got["wt"] != "false" || got["sub"] != "false" {
		t.Errorf("after an edit in the worktree: %v", got)
	}
}

func TestAnIgnoredDirectoryHasNoTreeName(t *testing.T) {
	k := newKit(t, map[string]string{"f": "1\n", ".gitignore": "out/\n", "later/kept": "1\n"}, true,
		inDirs(map[string][]string{"out": {"out/deep"}, "later": {"later"}}), 0, 0)
	k.write("out/deep/f", "1\n")
	rep := k.report("out")
	if note := "out/deep is ignored by its repository, so the run has no tree name"; len(rep.Trees) != 0 || !slices.Contains(rep.Notes, note) {
		t.Errorf("trees %v, notes %q", rep.Trees, rep.Notes)
	}
	if rep := k.report("later"); treePaths(rep) != "." {
		t.Fatalf("later: trees %q, notes %v", treePaths(rep), rep.Notes)
	}
	// Ignored after the run, though it holds a tracked file: never true.
	k.write(".git/info/exclude", "later/\n")
	if got := k.seen(); got["out"] != "unknown" || got["later"] != "unknown" {
		t.Errorf("status: %v", got)
	}
	if done := k.status().Done; len(done) != 0 {
		t.Errorf("done = %v", done)
	}
}

func TestNothingAboveTheServedDirectoryNamesARun(t *testing.T) {
	above := t.TempDir()
	dir := filepath.Join(above, "served")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	gitIn(t, above, "init", "-q")
	ws, err := workspace.NewLocal(dir, tools.DefaultEnv(nil))
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	src, err := check.NewInPlace(tools.NewFiles(ws), t.TempDir(), 1)
	if err != nil {
		t.Fatal(err)
	}
	res, err := src.Run(context.Background(), run(sh("true")))
	if err != nil || len(res.Trees) != 0 || !slices.Equal(res.Notes, []string{"the run has no tree name: the tree could not be named"}) {
		t.Errorf("trees %v, notes %q, %v", res.Trees, res.Notes, err)
	}
}

// many are n checks in the directory dir, named prefix00 and on.
func many(into map[string]check.Check, prefix, dir, ecosystem string, n int) {
	for i := range n {
		c := sh("true")
		c.Dir = dir
		into[fmt.Sprintf("%s%02d", prefix, i)] = check.Check{Plan: run(c), Ecosystem: ecosystem}
	}
}

func entries(st check.StatusReport) string {
	var out []string
	for _, c := range st.Checks {
		out = append(out, c.Check)
	}
	return strings.Join(out, " ")
}

func (k *kit) statusOf(dir string) check.StatusReport {
	k.t.Helper()
	var st check.StatusReport
	if err := json.Unmarshal([]byte(k.must("check_status", `{"dir":"`+dir+`"}`)), &st); err != nil {
		k.t.Fatal(err)
	}
	return st
}

func TestManyChecksAreListedShort(t *testing.T) {
	cs := map[string]check.Check{}
	many(cs, "a", "x/y", "go", 6)
	many(cs, "b", "", "go", 5)
	many(cs, "c", "xz", "", 1)
	k := newKit(t, map[string]string{"x/y/f": "", "xz/f": ""}, true, cs, 0, 0)
	// Twelve: every check in full, as before.
	if st := k.status(); len(st.Checks) != 12 || st.NotRun != nil || st.Dir != "" || st.Note != "" {
		t.Errorf("twelve checks: %+v", st)
	}
	for dir, want := range map[string]string{"x": "a00 a01 a02 a03 a04 a05", "x/y/": "a00 a01 a02 a03 a04 a05", "xz": "c00", "./xz": "c00"} {
		if st := k.statusOf(dir); entries(st) != want || st.NotRun != nil || st.Dir != dir || st.Note != "done and definitive are of the checks at or below dir alone" {
			t.Errorf("dir %q: %q", dir, entries(st))
		}
	}
	if st := k.statusOf("."); len(st.Checks) != 12 {
		t.Errorf("dir .: %q", entries(st))
	}
	if st := k.statusOf("nope"); len(st.Checks) != 0 || st.Note != `no check runs at or below "nope"` {
		t.Errorf("unknown dir: %+v", st)
	}

	many(cs, "d", "", "go", 2)
	k = newKit(t, map[string]string{"x/y/f": "", "xz/f": ""}, true, cs, 0, 0)
	k.report("a01")
	st := k.status()
	if entries(st) != "a01" || len(st.NotRun) != 13 || st.NotRun[0] != "a00" || !strings.Contains(st.Note, "dir") || strings.Join(st.Done, " ") != "a01" {
		t.Errorf("fourteen checks, one run: %+v", st)
	}
	if st := k.statusOf("x/y"); len(st.Checks) != 6 || st.NotRun != nil || strings.Join(st.Done, " ") != "a01" {
		t.Errorf("dir of a long list: %+v", st)
	}
	if st := k.statusOf("xz"); entries(st) != "c00" || len(st.Done) != 0 {
		t.Errorf("done is of the checks given: %+v", st)
	}
}

func TestTheListsOfManyChecksAreBounded(t *testing.T) {
	cs := map[string]check.Check{}
	many(cs, "go", "", "go", 14)
	many(cs, "zz", "", "", 1)
	e, err := check.New(check.Options{Checks: cs, Source: (*check.InPlace)(nil), KeptRuns: 1, Intro: "i", Covers: "c"})
	if err != nil {
		t.Fatal(err)
	}
	var notes []string
	for _, n := range e.Notes() {
		notes = append(notes, n.Text)
	}
	var desc string
	for _, tl := range e.Set().Tools {
		if tl.Name() == check.ToolCheck {
			desc = tl.Description()
		}
	}
	more := "3 more checks are not listed here: check_status names them"
	// The first twelve by name.
	if len(notes) != 13 || notes[0] != "check go00" || notes[11] != "check go11" || !strings.HasPrefix(notes[12], more) {
		t.Errorf("notes: %q", notes)
	}
	if strings.Count(desc, "\n- ") != 12 || !strings.Contains(desc, "\n- go11") || strings.Contains(desc, "go12") || strings.Contains(desc, "zz00") || !strings.Contains(desc, "\n"+more) {
		t.Errorf("description: %s", desc)
	}
}

const withheld = "the repository's configuration would run a program or move its work tree, so the run has no tree name"

func TestASubmoduleIsNamedByItsOwnRepository(t *testing.T) {
	k := newKit(t, map[string]string{"lib/inner/f": "1\n", "super/g": "1\n"}, false,
		inDirs(map[string][]string{"sm": {"super/sm"}, "deep": {"super/sm/inner"}, "super": {"super"}}), 0, 0)
	k.repo("lib")
	k.repo("super")
	super := filepath.Join(k.dir, "super")
	gitIn(t, super, "-c", "protocol.file.allow=always", "submodule", "add", "-q", filepath.Join(k.dir, "lib"), "sm")
	gitIn(t, super, "commit", "-q", "-m", "sm")
	for name, want := range map[string]string{"sm": "super/sm", "deep": "super/sm", "super": "super"} {
		if rep := k.report(name); treePaths(rep) != want {
			t.Fatalf("%s: trees %q, want %q (notes %v)", name, treePaths(rep), want, rep.Notes)
		}
	}
	if got := k.seen(); got["sm"] != "true" || got["deep"] != "true" || got["super"] != "true" {
		t.Errorf("before an edit: %v", got)
	}
	k.write("super/sm/inner/f", "2\n")
	if got := k.seen(); got["sm"] != "false" || got["deep"] != "false" || got["super"] != "true" {
		t.Errorf("after an edit in the submodule: %v", got)
	}
	// Its configuration is still read.
	gitIn(t, filepath.Join(super, "sm"), "config", "filter.x.clean", "true")
	if rep := k.report("sm"); len(rep.Trees) != 0 || !slices.Contains(rep.Notes, withheld) {
		t.Errorf("a submodule with a filter: trees %v, notes %q", rep.Trees, rep.Notes)
	}
}

func TestARepositoryIsNamedOnlyWhenItsWorkTreeIsItsOwn(t *testing.T) {
	const note = withheld
	k := newKit(t, map[string]string{"own/f": "1\n", "other/f": "1\n", "moved/f": "1\n", "plain/f": "1\n", "down/sub/f": "1\n", "down/beside/f": "1\n"}, false,
		inDirs(map[string][]string{"own": {"own"}, "moved": {"moved"}, "plain": {"plain"}, "below": {"down/sub"}, "beside": {"down/beside"}}), 0, 0)
	for _, r := range []string{"own", "other", "moved", "plain", "down"} {
		k.repo(r)
	}
	gitIn(t, filepath.Join(k.dir, "own"), "config", "core.worktree", filepath.Join(k.dir, "own"))
	// Another repository, a directory with none, and one inside the repository.
	gitIn(t, filepath.Join(k.dir, "moved"), "config", "core.worktree", filepath.Join(k.dir, "other"))
	bare := t.TempDir()
	gitIn(t, filepath.Join(k.dir, "plain"), "config", "core.worktree", bare)
	gitIn(t, filepath.Join(k.dir, "down"), "config", "core.worktree", filepath.Join(k.dir, "down", "sub"))
	if rep := k.report("own"); treePaths(rep) != "own" {
		t.Errorf("own: trees %q, notes %v", treePaths(rep), rep.Notes)
	}
	for _, name := range []string{"moved", "plain", "below", "beside"} {
		if rep := k.report(name); len(rep.Trees) != 0 || !slices.Contains(rep.Notes, note) {
			t.Errorf("%s: trees %v, notes %q", name, rep.Trees, rep.Notes)
		}
	}
}
