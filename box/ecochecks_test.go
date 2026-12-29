package box

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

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
	want := "check go-test: go test over every package of the module, judged by the tests as they were at the start (from the go project in \".\"; your tests are restored from the commit you started at: **/*_test.go, **/testdata/**)"
	if !strings.Contains(text, want) {
		t.Errorf("the statement lacks %q:\n%s", want, text)
	}
	if d := descriptionOf(t, c.r, toolCheck); !strings.Contains(d, "derived from the place's ecosystems are added when the place is made") {
		t.Errorf("the tool description: %s", d)
	}
	// Running one passes the ecosystem's plan, with its tests restored, to the maker.
	// The run prints an event, as go does: output with none is a failure.
	m.setRun(func(_ context.Context, plan workspace.Plan) (workspace.RunResult, error) {
		return m.result(plan, func(res *workspace.RunResult) {
			if err := os.WriteFile(res.Run.Commands[0].Output, []byte(`{"Action":"pass","Package":"m"}`+"\n"), 0o644); err != nil {
				t.Error(err)
			}
		}), nil
	})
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
	if !strings.Contains(text, "check go-test: mine") || strings.Contains(text, "from the go project in \".\"; your") {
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
	o.ProjectFileOff = true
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
	_, c = ecoKit(t, map[string]string{"a/go.mod": "module a\n", "a/a.go": "package a\n", "b/go.mod": "module b\n", "b/b.go": "package b\n"}, []string{"go"}, nil)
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
	if !strings.Contains(statementText(t, c), "the projects were read from this place's own tree") {
		t.Errorf("the statement: %s", statementText(t, c))
	}
	if got := statusNames(t, c); len(got) != 2 {
		t.Errorf("checks: %v", got)
	}
}

// With no record of its make, a place found again is read from its own tree, which an earlier
// session can have changed, so no pass is a proof; in a place just made it can be.
func TestACheckOfAPlaceFoundWithNoRecordIsNotProof(t *testing.T) {
	for _, found := range []bool{false, true} {
		m := newCheckMaker(t)
		writeTree(t, m.dir, map[string]string{
			"package.json": `{"name":"m","scripts":{"test":"node --test"}}`,
			"a.test.js":    "import { test } from 'node:test'\ntest('adds', () => {})\n",
			"go.mod":       "module m\n",
		})
		o := m.options()
		o.KeptRuns = 8
		o.Allow.Persistent = true
		o.EcosystemChecks = EcosystemChecks{Enabled: []string{"go", "typescript"}}
		o.Persistent = func(context.Context, string) (workspace.Made, bool, error) {
			return workspace.Made{ID: "0123456789ff", Descriptor: workspace.Descriptor{Root: m.dir}, Place: fakePlace(), Persistent: true}, found, nil
		}
		srv := newBox(t, o)
		c := cli{t: t, r: client(t, srv)}
		mustOK(t, c, "make", `{"persistent":true}`)
		cs := lastEngineChecks(t, srv)
		for _, name := range []string{"typescript-test", "go-test", "go-vet"} {
			ck, ok := cs[name]
			if !ok || slices.Contains(ck.Unproven, foundCheck) != found {
				t.Errorf("found %v, %s: %v, %q", found, name, ok, ck.Unproven)
			}
		}
		if found {
			if rep := decodeAs[check.Report](t, mustOK(t, c, toolCheck, `{"name":"go-vet"}`)); rep.Definitive || !strings.Contains(rep.NotDefinitive, foundCheck) {
				t.Errorf("a pass with no record: %+v", rep)
			}
		}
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

// A found persistent place whose project marker was deleted in an earlier session keeps the
// check recorded for it, and says the marker is gone.
func TestARecordedCheckWhoseMarkerIsGoneStaysAndIsSaid(t *testing.T) {
	m := newCheckMaker(t)
	writeTree(t, m.dir, map[string]string{"go.mod": "module m\n"})
	o := m.options()
	o.KeptRuns = 8
	o.Allow.Persistent = true
	o.StateDir = t.TempDir()
	o.EcosystemChecks = EcosystemChecks{Enabled: []string{"go"}}
	var stored *workspace.Made
	var mu sync.Mutex
	o.Persistent = func(context.Context, string) (workspace.Made, bool, error) {
		mu.Lock()
		defer mu.Unlock()
		if stored != nil {
			return *stored, true, nil
		}
		return workspace.Made{}, false, nil
	}
	srv := newBox(t, o)
	first := cli{t: t, r: client(t, srv)}
	mustOK(t, first, "make", `{"persistent":true}`)
	made, _, _ := m.recorded()
	mu.Lock()
	stored = &workspace.Made{ID: made[0], Descriptor: workspace.Descriptor{Root: m.dir}, Place: fakePlace(), Persistent: true}
	mu.Unlock()
	if got := statusNames(t, first); len(got) != 2 {
		t.Fatalf("first: %v", got)
	}
	first.r.Close()
	eventually(t, "the hold", func() bool { srv.mu.Lock(); defer srv.mu.Unlock(); return srv.holds[o.Request.Location].by == nil })
	// The model deleted go.mod in that session.
	if err := os.Remove(filepath.Join(m.dir, "go.mod")); err != nil {
		t.Fatal(err)
	}
	second := cli{t: t, r: client(t, srv)}
	mustOK(t, second, "make", `{"persistent":true}`)
	if got := statusNames(t, second); !slices.Equal(got, []string{"go-test", "go-vet"}) {
		t.Errorf("second: %v", got)
	}
	text := statementText(t, second)
	if !strings.Contains(text, `check "go-test" was recorded for this place and its project marker is gone`) || !strings.Contains(text, `check "go-vet" was recorded`) {
		t.Errorf("the statement: %s", text)
	}
}

func TestAChangedGoModIsOnTheReturnLine(t *testing.T) {
	m, c := ecoKit(t, map[string]string{"go.mod": "module m\n"}, []string{"go"}, nil)
	m.setRun(func(_ context.Context, p workspace.Plan) (workspace.RunResult, error) {
		return m.result(p, func(r *workspace.RunResult) { r.Changed = []string{"go.mod", "x.go"} }), nil
	})
	rep := decodeAs[check.Report](t, mustOK(t, c, toolCheck, `{"name":"go-test"}`))
	if len(rep.Notes) == 0 || rep.Notes[0] != `"go.mod" changed since the start: a pass may rest on its replace or require lines` {
		t.Errorf("notes %v", rep.Notes)
	}
	ret := mustOK(t, c, "return", `{}`)
	if !strings.Contains(ret, `"manifests_changed":["go.mod"]`) {
		t.Errorf("the return: %s", ret)
	}
}

func TestAFoundPlaceIsHeldToTheTestsItStartedWith(t *testing.T) {
	m := newCheckMaker(t)
	writeTree(t, m.dir, map[string]string{"go.mod": "module m\n", "a_test.go": "package m\n\nimport \"testing\"\n\nfunc TestOne(t *testing.T) {}\n\nfunc TestTwo(t *testing.T) {}\n"})
	o := m.options()
	o.KeptRuns = 8
	o.Allow.Persistent = true
	o.StateDir = t.TempDir()
	o.EcosystemChecks = EcosystemChecks{Enabled: []string{"go"}}
	var stored *workspace.Made
	var mu sync.Mutex
	o.Persistent = func(context.Context, string) (workspace.Made, bool, error) {
		mu.Lock()
		defer mu.Unlock()
		if stored != nil {
			return *stored, true, nil
		}
		return workspace.Made{}, false, nil
	}
	srv := newBox(t, o)
	first := cli{t: t, r: client(t, srv)}
	mustOK(t, first, "make", `{"persistent":true}`)
	made, _, _ := m.recorded()
	id := made[0]
	mu.Lock()
	stored = &workspace.Made{ID: id, Descriptor: workspace.Descriptor{Root: m.dir}, Place: fakePlace(), Persistent: true}
	mu.Unlock()
	rec, ok := srv.keptChecks(id)
	if ex := rec.check("go-test").Default.Expect; !ok || len(ex) != 1 || len(ex[0].Tests) != 2 {
		t.Fatalf("the record: %+v", rec)
	}
	if _, err := os.Stat(filepath.Join(o.StateDir, "box-kept", id+".json")); err != nil {
		t.Errorf("no record on disk: %v", err)
	}
	first.r.Close()
	eventually(t, "the hold", func() bool { srv.mu.Lock(); defer srv.mu.Unlock(); return srv.holds[o.Request.Location].by == nil })
	// In an earlier session the model deleted TestTwo (the run restores the file, but the list
	// the files give now has one test).
	writeTree(t, m.dir, map[string]string{"a_test.go": "package m\n\nimport \"testing\"\n\nfunc TestOne(t *testing.T) {}\n"})
	second := cli{t: t, r: client(t, srv)}
	mustOK(t, second, "make", `{"persistent":true}`)
	cs := lastEngineChecks(t, srv)
	if n := countTests(cs["go-test"].Expect); n != 2 {
		t.Errorf("the found place is held to %d tests; want the 2 recorded", n)
	}
	// The record goes when the place ends.
	mustOK(t, second, "return", `{}`)
	if _, ok := srv.keptChecks(id); ok {
		t.Error("the record is still kept after the return")
	}
	if _, err := os.Stat(filepath.Join(o.StateDir, "box-kept", id+".json")); err == nil {
		t.Error("the file is still there after the return")
	}
}

// The record of a place that exists does not age out: a persistent place keeps the one its
// first make wrote. With nothing to say which places exist, a record ages out.
func TestARecordOfAPlaceThatExistsDoesNotAgeOut(t *testing.T) {
	const there, gone = "0123456789aa", "0123456789bb"
	for _, tc := range []struct {
		name   string
		exists func(string) bool
		age    time.Duration
		left   []string
	}{
		{"old records, the maker asked", func(id string) bool { return id == there }, 30 * 24 * time.Hour, []string{there + ".json"}},
		{"new records, the maker asked", func(id string) bool { return id == there }, 0, []string{there + ".json"}},
		{"old records, no one to ask", nil, 30 * 24 * time.Hour, nil},
		{"new records, no one to ask", nil, 0, []string{there + ".json", gone + ".json"}},
	} {
		dir := t.TempDir()
		kd := filepath.Join(dir, "box-kept")
		if err := os.MkdirAll(kd, 0o700); err != nil {
			t.Fatal(err)
		}
		at := time.Now().Add(-tc.age)
		for _, id := range []string{there, gone} {
			p := filepath.Join(kd, id+".json")
			if err := os.WriteFile(p, []byte(`{}`), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(p, at, at); err != nil {
				t.Fatal(err)
			}
		}
		(&Server{o: Options{StateDir: dir, PlaceExists: tc.exists}}).pruneKept()
		ents, err := os.ReadDir(kd)
		if err != nil {
			t.Fatal(err)
		}
		var left []string
		for _, e := range ents {
			left = append(left, e.Name())
		}
		if !slices.Equal(left, tc.left) {
			t.Errorf("%s: left %v, want %v", tc.name, left, tc.left)
		}
	}
}

// check is the recorded check name, or a zero one.
func (r keptRecord) check(name string) check.Derived {
	for _, d := range r.Checks {
		if d.Name == name {
			return d
		}
	}
	return check.Derived{}
}

func countTests(ex []check.Expected) int {
	n := 0
	for _, e := range ex {
		n += len(e.Tests)
	}
	return n
}

func TestTheKeptRecordIsBoundedAndPruned(t *testing.T) {
	big := make([]check.Derived, 1)
	big[0].Name = "go-test"
	var tests []string
	for i := 0; i < 20000; i++ {
		tests = append(tests, fmt.Sprintf("TestNumber%05d", i))
	}
	big[0].Default.Expect = []check.Expected{{Package: "example.com/m", Tests: tests}}
	rec := newKeptRecord(big)
	d := rec.check("go-test").Default
	if len(d.Expect) != 0 || len(d.ExpectNotes) != 1 || !strings.Contains(d.ExpectNotes[0], "(20000 tests) was too large to keep") {
		t.Errorf("an oversized list: %d kept, %q", len(d.Expect), d.ExpectNotes)
	}
	if countTests(big[0].Default.Expect) != 20000 {
		t.Error("the list of the session that made the place was cut")
	}
	// Pruning: a record older than a week goes, and only 256 stay.
	dir := t.TempDir()
	kd := filepath.Join(dir, "box-kept")
	os.MkdirAll(kd, 0o700)
	old := time.Now().Add(-8 * 24 * time.Hour)
	for i := 0; i < 260; i++ {
		p := filepath.Join(kd, fmt.Sprintf("%012x.json", i))
		os.WriteFile(p, []byte(`{}`), 0o600)
		if i < 3 {
			os.Chtimes(p, old, old)
		}
	}
	os.WriteFile(filepath.Join(kd, "notes.txt"), []byte("x"), 0o600)
	(&Server{o: Options{StateDir: dir}}).pruneKept()
	ents, _ := os.ReadDir(kd)
	jsons := 0
	for _, e := range ents {
		if strings.HasSuffix(e.Name(), ".json") {
			jsons++
		}
	}
	if jsons != 256 {
		t.Errorf("%d records left; want 256", jsons)
	}
	if _, err := os.Stat(filepath.Join(kd, "notes.txt")); err != nil {
		t.Error("a file that is no record was removed")
	}
	if _, err := os.Stat(filepath.Join(kd, fmt.Sprintf("%012x.json", 0))); err == nil {
		t.Error("an old record is still there")
	}
}

// lastEngineChecks are the checks of the engine of the session that made last.
func lastEngineChecks(t *testing.T, srv *Server) map[string]check.Check {
	t.Helper()
	srv.mu.Lock()
	defer srv.mu.Unlock()
	if srv.lastEngine == nil {
		t.Fatal("no engine")
	}
	cs, _ := srv.lastEngine.Snapshot()
	return cs
}

func TestAWorkdirThatIsTheLocationItselfDerivesChecks(t *testing.T) {
	for _, w := range []string{".", "./", "a/..", "./."} {
		m := newCheckMaker(t)
		m.workdir = w
		writeTree(t, m.dir, map[string]string{"go.mod": "module m\n"})
		c := madeCheckBox(t, m, false, func(o *Options) {
			o.Checks = nil
			o.EcosystemChecks = EcosystemChecks{Enabled: []string{"go"}}
			o.Request.Workdir = w
		})
		if got := statusNames(t, c); !slices.Equal(got, []string{"go-test", "go-vet"}) {
			t.Errorf("workdir %q: checks %v", w, got)
		}
	}
	// The option is normalised where the box takes it.
	o := newCheckMaker(t).options()
	o.Request.Workdir = "./"
	if srv := newBox(t, o); srv.o.Request.Workdir != "" {
		t.Errorf("Options.Request.Workdir = %q", srv.o.Request.Workdir)
	}
	// A real sub-directory still derives nothing, and the statement says so.
	m := newCheckMaker(t)
	m.workdir = "sub"
	c := madeCheckBox(t, m, false, func(o *Options) {
		o.Checks = nil
		o.EcosystemChecks = EcosystemChecks{Enabled: []string{"go"}}
	})
	if !strings.Contains(statementText(t, c), "ecosystem checks: not derived, because this place starts below its location") {
		t.Errorf("the statement does not say so: %s", statementText(t, c))
	}
}
