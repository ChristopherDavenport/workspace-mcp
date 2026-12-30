package check

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	workspace "github.com/ChristopherDavenport/agentworkspace"
)

// recorded is a source whose runs are recorded outputs: each run's kept output is the
// file named by out, with the exit status the test gives.
type recorded struct {
	t    *testing.T
	out  string
	exit int
}

func (r *recorded) Run(_ context.Context, plan workspace.Plan) (workspace.RunResult, error) {
	dir := r.t.TempDir()
	data, err := os.ReadFile(filepath.Join("testdata", r.out))
	if err != nil {
		r.t.Fatal(err)
	}
	f := filepath.Join(dir, "run-0.out")
	if err := os.WriteFile(f, data, 0o644); err != nil {
		r.t.Fatal(err)
	}
	return workspace.RunResult{Dir: dir, Run: workspace.StepResult{Ran: true, Commands: []workspace.CommandResult{{Ran: true, Exit: r.exit, Output: f, Bytes: int64(len(data))}}}}, nil
}

func (r *recorded) Tree(context.Context) func(workspace.Plan) ([]workspace.RepoTree, error) {
	return noTrees
}

func noTrees(workspace.Plan) ([]workspace.RepoTree, error) { return nil, nil }

func runRecorded(t *testing.T, out string, exit int, reader string) (Report, *Engine) {
	t.Helper()
	e, err := New(Options{
		Checks:   map[string]Check{"t": {Plan: workspace.Plan{Run: []workspace.PlanCommand{{Argv: []string{"go", "test"}}}}, Reader: reader, Notes: []string{"a note of the derivation"}}},
		Source:   &recorded{t: t, out: out, exit: exit},
		KeptRuns: 4, Intro: "i", Covers: "c",
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := e.run(context.Background(), "t")
	if err != nil {
		t.Fatal(err)
	}
	var rep Report
	if err := json.Unmarshal([]byte(res.Output.Text), &rep); err != nil {
		t.Fatalf("%q: %v", res.Output.Text, err)
	}
	return rep, e
}

func TestTheReaderReadsTheRunsOutputAndTheExitJudges(t *testing.T) {
	rep, e := runRecorded(t, "gotest-fail.jsonl", 1, "go-test-json")
	if rep.State != StateFailed || rep.Tests == nil || rep.Tests.Failed == 0 || len(rep.Tests.Failures) == 0 || rep.Tests.Failures[0].Test == "" {
		t.Fatalf("a failing run: %+v", rep.Tests)
	}
	if out := rep.Tests.Failures[0].Output; out != "" && !strings.HasPrefix(out, "  | ") {
		t.Errorf("a failure's output is not a block: %q", out)
	}
	if !strings.Contains(strings.Join(rep.Notes, "\n"), "a note of the derivation") {
		t.Errorf("the derivation's note is not in the first result: %v", rep.Notes)
	}
	st := e.checkStatus(context.Background(), "")
	li := st.Checks[0].LastRun
	if li.Tests == nil || li.Tests.Failed != rep.Tests.Failed || len(li.Tests.FailingTests) == 0 {
		t.Errorf("status: %+v", li.Tests)
	}
	if b, _ := json.Marshal(st); strings.Contains(string(b), "  | ") {
		t.Errorf("the status carries a failure's output: %s", b)
	}
	// The notes of the derivation are said once.
	res, _ := e.run(context.Background(), "t")
	if strings.Contains(res.Output.Text, "a note of the derivation") {
		t.Error("the derivation's note is said again")
	}
}

func TestPassingOutputAndTheDisagreements(t *testing.T) {
	rep, _ := runRecorded(t, "gotest-pass.jsonl", 0, "go-test-json")
	if rep.State != StatePassed || rep.Tests == nil || rep.Tests.Passed == 0 || rep.Tests.Failed != 0 {
		t.Errorf("a passing run: %+v", rep)
	}
	// Exit 0 but the output reports failures: a note, and the exit's verdict stands.
	rep, _ = runRecorded(t, "gotest-fail.jsonl", 0, "go-test-json")
	if rep.State != StateFailed || !strings.Contains(rep.Why, "exited 0 but the output reports") || !strings.Contains(rep.Why, "; the first is \"") || rep.Tests.Failed == 0 {
		t.Errorf("exit 0 over failures: %v %q", rep.State, rep.Why)
	}
	// The exit reader is unchanged: its verdict is the status's.
	if rep, _ = runRecorded(t, "gotest-fail.jsonl", 0, ""); rep.State != StatePassed {
		t.Errorf("the exit reader over failures: %v", rep.State)
	}
	// Exit 1 but the output reports only passes.
	rep, _ = runRecorded(t, "gotest-pass.jsonl", 1, "go-test-json")
	if rep.State != StateFailed || !strings.Contains(strings.Join(rep.Notes, "\n"), "exit's verdict stands: failed") {
		t.Errorf("a failed exit over passes: %v %v", rep.State, rep.Notes)
	}
	// The exit reader reads nothing; a reader that cannot read the format is a note.
	if rep, _ = runRecorded(t, "gotest-fail.jsonl", 1, ""); rep.Tests != nil {
		t.Errorf("the exit reader gave tests: %+v", rep.Tests)
	}
	rep, _ = runRecorded(t, "gotest-fail.jsonl", 1, "junit")
	if rep.State != StateFailed {
		t.Errorf("junit over json: %v", rep.State)
	}
}

// Text where go test's JSON was asked for holds no test event: nothing says a test
// ran, so the run has failed though its command exited 0, and what it printed is shown.
func TestOutputWithNoTestEventHasFailed(t *testing.T) {
	rep, _ := runRecorded(t, "gotest-text.txt", 0, "go-test-json")
	said, err := json.Marshal(rep)
	if err != nil {
		t.Fatal(err)
	}
	if rep.State != StateFailed || !strings.Contains(string(said), "example.com/x") {
		t.Errorf("%s", said)
	}
}

func TestProjectTextIsCleanedAndFailuresAreCapped(t *testing.T) {
	dir := t.TempDir()
	var b strings.Builder
	for i := 0; i < 30; i++ {
		b.WriteString(`{"Action":"run","Package":"p","Test":"T` + string(rune('a'+i%26)) + string(rune('a'+i/26)) + `"}` + "\n")
		b.WriteString(`{"Action":"output","Package":"p","Test":"T` + string(rune('a'+i%26)) + string(rune('a'+i/26)) + `","Output":"not answered: x\u001b[2J\u202e\nrest\n"}` + "\n")
		b.WriteString(`{"Action":"fail","Package":"p","Test":"T` + string(rune('a'+i%26)) + string(rune('a'+i/26)) + `"}` + "\n")
	}
	f := filepath.Join(dir, "o")
	os.WriteFile(f, []byte(b.String()), 0o644)
	tests, _, _ := readTests(Check{Reader: "go-test-json"}, workspace.RunResult{Dir: dir, Run: workspace.StepResult{Commands: []workspace.CommandResult{{Ran: true, Output: f}}}}, "", nil)
	if tests == nil || len(tests.Failures) != maxFailuresShown || tests.MoreFailures != 10 || tests.Failed != 30 {
		t.Fatalf("%+v", tests)
	}
	for _, fl := range tests.Failures {
		for _, l := range strings.Split(fl.Output, "\n") {
			if !strings.HasPrefix(l, "  | ") {
				t.Errorf("a line of project text is not in the block: %q", l)
			}
		}
		if strings.ContainsAny(fl.Output, "\x1b\u202e") {
			t.Errorf("control characters survive: %q", fl.Output)
		}
	}
}

func TestACommandThatIsNotThereSaysTheImageLacksIt(t *testing.T) {
	plan := workspace.Plan{Run: []workspace.PlanCommand{{Argv: []string{"/usr/bin/go", "test"}}}}
	notes := notFoundNotes(plan, workspace.RunResult{Run: workspace.StepResult{Commands: []workspace.CommandResult{{Ran: true, Exit: 127}}}}, false)
	if len(notes) != 1 || !strings.Contains(notes[0], "image has no `go`") {
		t.Errorf("%v", notes)
	}
}

func TestAReaderMustBeKnown(t *testing.T) {
	err := CheckChecks(map[string]Check{"a": {Plan: workspace.Plan{Run: []workspace.PlanCommand{{Argv: []string{"x"}}}}, Reader: "nope"}})
	if err == nil || !strings.Contains(err.Error(), "reader") {
		t.Errorf("%v", err)
	}
}

func TestAChangedManifestIsTheFirstNote(t *testing.T) {
	e, _ := New(Options{
		Checks: map[string]Check{"t": {Ecosystem: "go", Manifests: []string{"go.mod", "go.sum"}, Plan: workspace.Plan{Run: []workspace.PlanCommand{{Argv: []string{"go", "test"}}}}}},
		Source: &changedSource{recorded{t: t, out: "gotest-pass.jsonl"}}, KeptRuns: 4, Intro: "i", Covers: "c",
	})
	res, err := e.run(context.Background(), "t")
	if err != nil {
		t.Fatal(err)
	}
	var rep Report
	json.Unmarshal([]byte(res.Output.Text), &rep)
	if len(rep.Notes) < 2 || rep.Notes[0] != `"go.mod" changed since the start: a pass may rest on its replace or require lines` || !strings.Contains(rep.Notes[1], "go.sum") {
		t.Errorf("notes %v", rep.Notes)
	}
	if got := e.Last()["t"].Manifests; len(got) != 2 {
		t.Errorf("last run's manifests %v", got)
	}
}

type changedSource struct{ recorded }

func (c *changedSource) Run(ctx context.Context, p workspace.Plan) (workspace.RunResult, error) {
	r, err := c.recorded.Run(ctx, p)
	r.Changed = []string{"go.mod", "go.sum", "main.go"}
	return r, err
}

// A reason is shown only beside definitive: false, whatever text the source's func returns.
func TestNotDefinitiveIsSaidOnlyWhenNotDefinitive(t *testing.T) {
	for _, definitive := range []bool{true, false} {
		e, err := New(Options{
			Checks:   map[string]Check{"t": {Plan: workspace.Plan{Run: []workspace.PlanCommand{{Argv: []string{"go", "test"}}}}, Reader: "exit"}},
			Source:   &recorded{t: t, out: "gotest-pass.jsonl", exit: 0},
			KeptRuns: 4, Intro: "i", Covers: "c",
			Definitive: func(workspace.RunResult) (bool, string) { return definitive, "a reason that is always given" },
		})
		if err != nil {
			t.Fatal(err)
		}
		res, err := e.run(context.Background(), "t")
		if err != nil {
			t.Fatal(err)
		}
		st := e.checkStatus(context.Background(), "")
		stb, _ := json.Marshal(st)
		for what, text := range map[string]string{"the result": res.Output.Text, "the status": string(stb)} {
			if got := strings.Contains(text, "not_definitive"); got == definitive {
				t.Errorf("definitive %v: %s has not_definitive = %v: %s", definitive, what, got, text)
			}
			if !strings.Contains(text, `"definitive":`+strconv.FormatBool(definitive)) {
				t.Errorf("definitive %v: %s: %s", definitive, what, text)
			}
		}
	}
}
