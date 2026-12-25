package check

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/ChristopherDavenport/agentecosystem/checks"
	workspace "github.com/ChristopherDavenport/agentworkspace"
)

// expectRun runs a check holding the person's tests, over a recorded output.
func expectRun(t *testing.T, ck Check, out string, exit int, edit func(*workspace.RunResult)) (Report, *Engine) {
	t.Helper()
	ck.Plan = workspace.Plan{Run: []workspace.PlanCommand{{Argv: []string{"go", "test"}}}, Remove: []string{"go.work", "vendor/**"}}
	ck.Reader, ck.Ecosystem = "go-test-json", "go"
	src := &editing{recorded: recorded{t: t, out: out, exit: exit}, edit: edit}
	e, err := New(Options{Checks: map[string]Check{"t": ck}, Source: src, KeptRuns: 4, Intro: "i", Covers: "c"})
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

type editing struct {
	recorded
	edit func(*workspace.RunResult)
}

func (e *editing) Run(ctx context.Context, p workspace.Plan) (workspace.RunResult, error) {
	r, err := e.recorded.Run(ctx, p)
	if e.edit != nil {
		e.edit(&r)
	}
	return r, err
}

func expecting(tests ...string) []checks.Expected {
	return []checks.Expected{{Package: "example.com/m", Tests: tests}}
}

func TestAMissingTestOfThePersonsFailsTheCheck(t *testing.T) {
	// Everything expected ran: passed, definitive as the source says.
	rep, e := expectRun(t, Check{Expect: expecting("TestA", "TestB")}, "gotest-pass.jsonl", 0, nil)
	if rep.State != StatePassed || !rep.Definitive || (rep.Tests != nil && len(rep.Tests.Missing) != 0) {
		t.Errorf("all ran: %+v", rep)
	}
	if got := e.checkStatus(context.Background(), "").Checks[0].Expects; got != 2 {
		t.Errorf("expects = %d", got)
	}
	// One never reported: failed, though the exit was 0 and nothing failed.
	rep, _ = expectRun(t, Check{Expect: expecting("TestA", "TestB", "TestGone")}, "gotest-pass.jsonl", 0, nil)
	if rep.State != StateFailed || rep.Why != "1 of the tests you started with did not run" || rep.Tests == nil || len(rep.Tests.Missing) != 1 || rep.Tests.Missing[0] != "example.com/m.TestGone" {
		t.Fatalf("a missing test: %v %q %+v", rep.State, rep.Why, rep.Tests)
	}
	if !strings.Contains(strings.Join(rep.Notes, "\n"), "TestMain that does not run them") {
		t.Errorf("no note on the causes: %v", rep.Notes)
	}
	// More than 20 missing: capped, with the count.
	var many []string
	for i := 0; i < 30; i++ {
		many = append(many, "TestM"+string(rune('a'+i%26))+string(rune('a'+i/26)))
	}
	rep, _ = expectRun(t, Check{Expect: expecting(many...)}, "gotest-pass.jsonl", 0, nil)
	if len(rep.Tests.Missing) != 20 || rep.Tests.MoreMissing != 10 || rep.Why != "30 of the tests you started with did not run" {
		t.Errorf("capped: %d, %d, %q", len(rep.Tests.Missing), rep.Tests.MoreMissing, rep.Why)
	}
}

// The note that the exit's verdict stands is of a command that failed, not of a run the
// list of tests failed though every command exited 0.
func TestAMissingTestIsNotSaidToBeTheExitsVerdict(t *testing.T) {
	for exit, want := range map[int]bool{0: false, 1: true} {
		rep, _ := expectRun(t, Check{Expect: expecting("TestA", "TestGone")}, "gotest-pass.jsonl", exit, nil)
		if got := strings.Contains(strings.Join(rep.Notes, "\n"), "the exit's verdict stands"); got != want || rep.State != StateFailed {
			t.Errorf("exit %d: %s, notes %v", exit, rep.State, rep.Notes)
		}
	}
}

func TestAGuardThatIsOffMakesAPassNotDefinitive(t *testing.T) {
	rep, _ := expectRun(t, Check{ExpectNotes: []string{"no test file could be listed: a test file is too large"}, Notes: []string{"no test file could be listed: a test file is too large"}}, "gotest-pass.jsonl", 0, nil)
	if rep.State != StatePassed || rep.Definitive || !strings.Contains(rep.NotDefinitive, "a test file is too large") {
		t.Errorf("%+v", rep)
	}
	// The notes are said once, in the first result.
	if !strings.Contains(strings.Join(rep.Notes, "\n"), "a test file is too large") {
		t.Errorf("notes %v", rep.Notes)
	}
	// Notes with a list (tests left out for build constraints) do not change definitive.
	rep, _ = expectRun(t, Check{Expect: expecting("TestA"), ExpectNotes: []string{"2 tests left out for build constraints"}}, "gotest-pass.jsonl", 0, nil)
	if !rep.Definitive {
		t.Errorf("%+v", rep)
	}
}

func TestACutListIsNotProvenAndAnInPlacePassSaysTheListCanChange(t *testing.T) {
	rep, _ := expectRun(t, Check{InPlace: true, Expect: expecting("TestA")}, "gotest-pass.jsonl", 0, nil)
	if rep.State != StatePassed || rep.Definitive || !strings.Contains(rep.NotDefinitive, "read from the served directory when the server started, which the session can write later") {
		t.Errorf("in place: %+v", rep)
	}
	// A reader that gave no output to hold the run to: not definitive, the verdict the exit's.
	rep, _ = expectRun(t, Check{Expect: expecting("TestA")}, "gotest-pass.jsonl", 0, func(r *workspace.RunResult) { r.Run.Commands[0].Output = "" })
	if rep.State != StatePassed || rep.Definitive || !strings.Contains(rep.NotDefinitive, "could not be read") {
		t.Errorf("unread: %+v", rep)
	}
}

func TestRemovedFilesAreSaidAndManifestsComeFromTheCheck(t *testing.T) {
	rep, _ := expectRun(t, Check{Expect: expecting("TestA"), Manifests: []string{"go.mod", "sub/go.mod"}}, "gotest-pass.jsonl", 0, func(r *workspace.RunResult) {
		r.Removed = []string{"vendor/modules.txt", "vendor/x/y.go", "go.work"}
		r.Changed = []string{"sub/go.mod", "go.sum"}
	})
	joined := strings.Join(rep.Notes, "\n")
	if !strings.Contains(joined, `"vendor/" did not exist when you started and was removed for the run`) || !strings.Contains(joined, `"go.work" did not exist`) || strings.Count(joined, `"vendor/"`) != 1 {
		t.Errorf("removed notes: %v", rep.Notes)
	}
	if rep.Notes[0] != `"sub/go.mod" changed since the start: a pass may rest on its replace or require lines` || strings.Contains(joined, "go.sum changed") {
		t.Errorf("manifests: %v", rep.Notes)
	}
}

func TestASkipTheTestDoesNotMakeOfItselfFailsTheCheck(t *testing.T) {
	// TestSkipped has no skip call in its own body: its skip is something it called.
	rep, _ := expectRun(t, Check{Expect: expecting("TestRan", "TestSkipped")}, "gotest-skip.jsonl", 0, nil)
	if rep.State != StateFailed || rep.Why != "1 of the tests you started with were skipped, which they do not do of themselves" ||
		rep.Tests == nil || len(rep.Tests.SkippedUnexpectedly) != 1 || rep.Tests.SkippedUnexpectedly[0] != "example.com/m.TestSkipped" {
		t.Fatalf("%v %q %+v", rep.State, rep.Why, rep.Tests)
	}
	if !strings.Contains(strings.Join(rep.Notes, "\n"), "skips through a helper the person wrote shows here too") {
		t.Errorf("no note: %v", rep.Notes)
	}
	// A test whose own body can skip is accepted when it skips.
	rep, _ = expectRun(t, Check{Expect: []checks.Expected{{Package: "example.com/m", Tests: []string{"TestRan", "TestSkipped"}, MaySkip: []string{"TestSkipped"}}}}, "gotest-skip.jsonl", 0, nil)
	if rep.State != StatePassed {
		t.Errorf("a test that may skip: %v %q", rep.State, rep.Why)
	}
}
