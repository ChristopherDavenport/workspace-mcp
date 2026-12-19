package box

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	workspace "github.com/ChristopherDavenport/agentworkspace"

	"github.com/ChristopherDavenport/workspace-mcp/check"
)

func writeTree(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for n, c := range files {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, n)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, n), []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// ecoKit is a box over a place holding files, deriving the checks of the enabled ecosystems.
func ecoKit(t *testing.T, files map[string]string, enabled []string, edit func(*Options)) (*checkMaker, cli) {
	t.Helper()
	m := newCheckMaker(t)
	writeTree(t, m.dir, files)
	c := madeCheckBox(t, m, false, func(o *Options) {
		o.Checks = nil
		o.EcosystemChecks = EcosystemChecks{Enabled: enabled}
		if edit != nil {
			edit(o)
		}
	})
	return m, c
}

func statusNames(t *testing.T, c cli) []string {
	t.Helper()
	var st check.StatusReport
	if err := json.Unmarshal([]byte(mustOK(t, c, toolCheckStatus)), &st); err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range st.Checks {
		out = append(out, e.Check)
	}
	return out
}

func statementText(t *testing.T, c cli) string {
	t.Helper()
	p, err := c.r.Place(bounded(t))
	if err != nil || p == nil {
		t.Fatalf("place: %v", err)
	}
	return notesOf(p)
}

func TestAGoProjectGetsItsChecksWithNoConfig(t *testing.T) {
	m, c := ecoKit(t, map[string]string{"go.mod": "module m\n"}, []string{"all"}, nil)
	if got := statusNames(t, c); !slices.Equal(got, []string{"go-test", "go-vet"}) {
		t.Fatalf("checks = %v", got)
	}
	text := statementText(t, c)
	want := "check go-test: go test over every package of the module, judged by the tests as they were at the start (from the go project in .; your tests are restored from the commit you started at: **/*_test.go, **/testdata/**)"
	if !strings.Contains(text, want) {
		t.Errorf("the statement lacks %q:\n%s", want, text)
	}
	if d := descriptionOf(t, c.r, toolCheck); !strings.Contains(d, "derived from the place's ecosystems are added when the place is made") {
		t.Errorf("the tool description: %s", d)
	}
	// Running one passes the ecosystem's plan, with its tests restored, to the maker.
	rep := decodeAs[check.Report](t, mustOK(t, c, toolCheck, `{"name":"go-test"}`))
	m.cmu.Lock()
	plan := m.plans[0]
	m.cmu.Unlock()
	if rep.State != check.StatePassed || !slices.Contains(plan.Restore, "**/*_test.go") || len(plan.Run) == 0 || plan.Run[0].Argv[0] != "go" {
		t.Errorf("run %+v, plan %+v", rep, plan)
	}
	// refuse_writes stays off: the tests are protected by restoring alone.
	if text, isErr := c.do("write", `{"path":"x_test.go","content":"package m"}`); isErr {
		t.Errorf("a write to a test file was refused: %q", text)
	}
}

func TestAConfiguredCheckReplacesADerivedOne(t *testing.T) {
	_, c := ecoKit(t, map[string]string{"go.mod": "module m\n"}, []string{"go"}, func(o *Options) {
		o.Checks = map[string]Check{"go-test": {Description: "mine", RefuseWrites: true, Plan: workspace.Plan{
			Run: []workspace.PlanCommand{{Argv: []string{"make", "test"}}}, Restore: []string{"**/*_test.go"}}}}
		o.KeptRuns = 8
	})
	if got := statusNames(t, c); !slices.Equal(got, []string{"go-test", "go-vet"}) {
		t.Fatalf("checks = %v", got)
	}
	text := statementText(t, c)
	if !strings.Contains(text, "check go-test: mine") || strings.Contains(text, "from the go project in . ; ") {
		t.Errorf("the statement: %s", text)
	}
	if _, isErr := c.do("write", `{"path":"x_test.go","content":"package m"}`); !isErr {
		t.Error("a configured refuse_writes was not honoured")
	}
}

func TestEcosystemChecksOffNoProjectAndTwoModules(t *testing.T) {
	// off: none, and with no config the check set is not offered.
	m := newCheckMaker(t)
	writeTree(t, m.dir, map[string]string{"go.mod": "module m\n"})
	o := m.options()
	o.KeptRuns = 8
	for _, s := range client(t, newBox(t, o)).Sets() {
		if s.ID == check.SetID {
			t.Error("the check set is offered with no check and no ecosystem checks")
		}
	}
	// no project.
	_, c := ecoKit(t, map[string]string{"notes.txt": "x"}, []string{"all"}, nil)
	if got := statusNames(t, c); len(got) != 0 || !strings.Contains(statementText(t, c), "no project of the enabled ecosystems (all) was found") {
		t.Errorf("no project: %v", got)
	}
	// two modules: each its own, names that do not collide.
	_, c = ecoKit(t, map[string]string{"a/go.mod": "module a\n", "b/go.mod": "module b\n"}, []string{"go"}, nil)
	got := statusNames(t, c)
	if len(got) != 4 || !slices.Contains(got, "go-test-a") || !slices.Contains(got, "go-vet-b") {
		t.Errorf("two modules: %v", got)
	}
	// only the kind asked for.
	_, c = ecoKit(t, map[string]string{"go.mod": "module m\n"}, []string{"go"}, func(o *Options) { o.EcosystemChecks.Kinds = []string{"vet"} })
	if got := statusNames(t, c); !slices.Equal(got, []string{"go-vet"}) {
		t.Errorf("kinds: %v", got)
	}
}

func TestAPlaceFoundAgainIsReadAsFoundAndSaysSo(t *testing.T) {
	m := newCheckMaker(t)
	writeTree(t, m.dir, map[string]string{"go.mod": "module m\n"})
	o := m.options()
	o.KeptRuns = 8
	o.Allow.Persistent = true
	o.EcosystemChecks = EcosystemChecks{Enabled: []string{"go"}}
	o.Persistent = func(context.Context, string) (workspace.Made, bool, error) {
		return workspace.Made{ID: "0123456789ff", Workdir: "", Descriptor: workspace.Descriptor{Root: m.dir}, Place: fakePlace(), Persistent: true}, true, nil
	}
	r := client(t, newBox(t, o))
	c := cli{t: t, r: r}
	mustOK(t, c, "make", `{"persistent":true}`)
	if !strings.Contains(statementText(t, c), "found again, so its projects were read from its tree as found") {
		t.Errorf("the statement: %s", statementText(t, c))
	}
	if got := statusNames(t, c); len(got) != 2 {
		t.Errorf("checks: %v", got)
	}
}

func TestANoPinPlaceRunsADerivedCheckAndSaysTheTestsWereNotRestored(t *testing.T) {
	m, c := ecoKit(t, map[string]string{"go.mod": "module m\n"}, []string{"go"}, nil)
	calls := 0
	m.setRun(func(_ context.Context, p workspace.Plan) (workspace.RunResult, error) {
		calls++
		if len(p.Restore) > 0 {
			return workspace.RunResult{}, workspace.ErrNoPin
		}
		return m.result(p, func(r *workspace.RunResult) { r.NoPin = true }), nil
	})
	rep := decodeAs[check.Report](t, mustOK(t, c, toolCheck, `{"name":"go-test"}`))
	if calls != 2 || rep.Definitive || !rep.NoPin || !strings.Contains(strings.Join(rep.Notes, "\n"), "tests were NOT restored") {
		t.Errorf("calls %d, %+v", calls, rep)
	}
}

func TestAPlaceStartedBelowItsLocationDerivesNothing(t *testing.T) {
	m := newCheckMaker(t)
	m.workdir = "sub"
	writeTree(t, m.dir, map[string]string{"go.mod": "module m\n"})
	c := madeCheckBox(t, m, false, func(o *Options) {
		o.Checks = nil
		o.EcosystemChecks = EcosystemChecks{Enabled: []string{"go"}}
	})
	if got := statusNames(t, c); len(got) != 0 || !strings.Contains(statementText(t, c), "starts below its location") {
		t.Errorf("%v", got)
	}
}
