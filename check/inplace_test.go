package check_test

import (
	"context"
	"encoding/json"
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
