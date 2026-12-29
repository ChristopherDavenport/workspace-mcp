package box

// A place found again runs the checks recorded when it was first made (ecochecks.go).

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	workspace "github.com/ChristopherDavenport/agentworkspace"

	"github.com/ChristopherDavenport/workspace-mcp/check"
)

// recordedTree is a Go, a Rust and a Node project, each with tests.
func recordedTree() map[string]string {
	return map[string]string{
		"go.mod":                "module m\n",
		"a_test.go":             "package m\n\nimport \"testing\"\n\nfunc TestA(t *testing.T) {}\n\nfunc TestSkips(t *testing.T) { t.Skip() }\n",
		"rs/Cargo.toml":         "[package]\nname = \"r\"\nversion = \"0.1.0\"\nedition = \"2021\"\n",
		"rs/Cargo.lock":         "version = 3\n",
		"rs/tests/it.rs":        "#[test]\nfn adds() {}\n\n#[test]\n#[ignore]\nfn slow() {}\n",
		"web/package.json":      `{"name":"web","scripts":{"test":"node --test"}}`,
		"web/package-lock.json": `{"name":"web","lockfileVersion":3,"requires":true,"packages":{"":{"name":"web"}}}`,
		"web/a.test.js":         "import { test } from 'node:test'\ntest('adds', () => {})\n",
	}
}

// reshaped is what an agent can write to change what a tree's checks are derived as.
func reshaped() map[string]string {
	return map[string]string{
		"go.work":          "go 1.26\n\nuse .\n",
		"vendor/x/x.go":    "package x\n",
		"web/package.json": `{"name":"web","scripts":{"test":"node --test a.test.js --test-only"}}`,
	}
}

func TestADerivedCheckSurvivesTheRecord(t *testing.T) {
	dir := t.TempDir()
	writeTree(t, dir, recordedTree())
	ds, _, err := check.DiscoverEcosystem(context.Background(), os.DirFS(dir), check.EcosystemOptions{Enabled: []string{"all"}})
	if err != nil {
		t.Fatal(err)
	}
	listed := map[string]bool{}
	for _, d := range ds {
		if len(d.Default.Expect) > 0 {
			listed[d.Ecosystem] = true
		}
	}
	if !listed["go"] || !listed["rust"] || !listed["typescript"] {
		t.Fatalf("not every ecosystem has a list of tests: %v", listed)
	}
	b, err := json.Marshal(newKeptRecord(ds))
	if err != nil {
		t.Fatal(err)
	}
	var rec keptRecord
	if err := json.Unmarshal(b, &rec); err != nil {
		t.Fatal(err)
	}
	if len(rec.Checks) != len(ds) {
		t.Fatalf("%d checks of %d", len(rec.Checks), len(ds))
	}
	for i := range ds {
		if !reflect.DeepEqual(ds[i], rec.Checks[i]) {
			t.Errorf("%s:\n derived  %#v\n recorded %#v", ds[i].Name, ds[i], rec.Checks[i])
		}
	}
}

// foundKit is one persistent place: the first make makes it, and each later one finds it.
type foundKit struct {
	t      *testing.T
	m      *checkMaker
	o      Options
	srv    *Server
	mu     sync.Mutex
	stored *workspace.Made
}

// newFoundKit makes the place over recordedTree and extra, and ends the session that made it.
func newFoundKit(t *testing.T, extra map[string]string) *foundKit {
	t.Helper()
	k := &foundKit{t: t, m: newCheckMaker(t)}
	writeTree(t, k.m.dir, recordedTree())
	writeTree(t, k.m.dir, extra)
	k.o = k.m.options()
	k.o.KeptRuns = 8
	k.o.Allow.Persistent = true
	k.o.StateDir = t.TempDir()
	k.o.EcosystemChecks = EcosystemChecks{Enabled: []string{"all"}}
	k.o.Persistent = func(context.Context, string) (workspace.Made, bool, error) {
		k.mu.Lock()
		defer k.mu.Unlock()
		if k.stored != nil {
			return *k.stored, true, nil
		}
		return workspace.Made{}, false, nil
	}
	k.srv = newBox(t, k.o)
	c := k.visit()
	made, _, _ := k.m.recorded()
	k.mu.Lock()
	k.stored = &workspace.Made{ID: made[0], Descriptor: workspace.Descriptor{Root: k.m.dir}, Place: fakePlace(), Persistent: true}
	k.mu.Unlock()
	k.leave(c)
	return k
}

// visit is a new session with the place.
func (k *foundKit) visit() cli {
	k.t.Helper()
	c := cli{t: k.t, r: client(k.t, k.srv)}
	mustOK(k.t, c, "make", `{"persistent":true}`)
	return c
}

func (k *foundKit) leave(c cli) {
	k.t.Helper()
	c.r.Close()
	eventually(k.t, "the hold", func() bool {
		k.srv.mu.Lock()
		defer k.srv.mu.Unlock()
		return k.srv.holds[k.o.Request.Location].by == nil
	})
}

func (k *foundKit) recordPath() string {
	return filepath.Join(k.o.StateDir, "box-kept", k.stored.ID+".json")
}

// sameChecks compares what two sessions' engines run and hold a run to.
func sameChecks(t *testing.T, what string, want, got map[string]check.Check) {
	t.Helper()
	if len(want) != 4 {
		t.Fatalf("%s: the first make has %d checks", what, len(want))
	}
	if !reflect.DeepEqual(want, got) {
		for n := range want {
			if !reflect.DeepEqual(want[n], got[n]) {
				t.Errorf("%s: %s:\n made  %#v\n found %#v", what, n, want[n], got[n])
			}
		}
		if len(got) != len(want) {
			t.Errorf("%s: %d checks, want %d", what, len(got), len(want))
		}
	}
}

func TestAPlaceFoundAgainRunsTheChecksRecordedForIt(t *testing.T) {
	for _, restart := range []bool{false, true} {
		k := newFoundKit(t, nil)
		made := lastEngineChecks(t, k.srv)
		if ck := made["go-test"]; !slices.Contains(ck.Plan.Remove, "go.work") || !slices.Contains(ck.Plan.Remove, "vendor/**") {
			t.Fatalf("the made place removes %v", ck.Plan.Remove)
		}
		writeTree(t, k.m.dir, reshaped())
		writeTree(t, k.m.dir, map[string]string{"new/go.mod": "module n\n", "new/n.go": "package n\n"})
		if restart {
			k.srv = newBox(t, k.o) // the record is read from the state directory
		}
		c := k.visit()
		sameChecks(t, "found again", made, lastEngineChecks(t, k.srv))
		text := statementText(t, c)
		if !strings.Contains(text, `the go project in "new" has no check here: none was recorded for it`) {
			t.Errorf("restart %v: the new project is not named: %s", restart, text)
		}
		for _, bad := range []string{"not from the tree as pinned", "marker is gone", `project in "." has no check`, `project in "web" has no check`} {
			if strings.Contains(text, bad) {
				t.Errorf("restart %v: the statement says %q: %s", restart, bad, text)
			}
		}
	}
}

func TestARecordedCheckOfAnEcosystemNoLongerEnabledIsNotOffered(t *testing.T) {
	k := newFoundKit(t, nil)
	k.o.EcosystemChecks = EcosystemChecks{Enabled: []string{"go", "rust"}, Kinds: []string{"test"}}
	k.srv = newBox(t, k.o)
	c := k.visit()
	if got := statusNames(t, c); !slices.Equal(got, []string{"go-test", "rust-test-rs"}) {
		t.Errorf("checks = %v", got)
	}
	if text := statementText(t, c); strings.Contains(text, "marker is gone") || strings.Contains(text, "has no check here") {
		t.Errorf("the statement: %s", text)
	}
}

// A record an earlier version wrote holds no checks: they are read from the place, unproven,
// while its project part is still used.
func TestARecordWithNoVersionHoldsNoChecks(t *testing.T) {
	k := newFoundKit(t, nil)
	writeTree(t, k.m.dir, map[string]string{"workspace.md": projectMD})
	old := `{"names":["go-test"],"guard":{"go-test":{"off":true,"count":2}},"project":{"in_force":true,"notes":["workspace.md: RECORDED-NOTE"]}}`
	if err := os.WriteFile(k.recordPath(), []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	k.srv = newBox(t, k.o)
	c := k.visit()
	cs := lastEngineChecks(t, k.srv)
	if ck := cs["go-test"]; len(cs) != 4 || !slices.Contains(ck.Unproven, foundCheck) || countTests(ck.Expect) != 2 {
		t.Errorf("%d checks, go-test %q, %d tests", len(cs), ck.Unproven, countTests(ck.Expect))
	}
	text := statementText(t, c)
	if !strings.Contains(text, "RECORDED-NOTE") || !strings.Contains(text, "not from the tree as pinned") {
		t.Errorf("the statement: %s", text)
	}
	// Finding it wrote nothing: what was read from the place is not trusted the next time.
	if b, err := os.ReadFile(k.recordPath()); err != nil || string(b) != old {
		t.Errorf("the record after a find: %s, %v", b, err)
	}
}

func TestADerivedPlaceRunsItsSourcesRecordedChecksAtAnyDepth(t *testing.T) {
	k := newPlacesKit(t, func(o *Options) { withChecks(t, o, recordedTree()) })
	a, aid := k.place()
	made := lastEngineChecks(t, k.srv)
	for name, content := range reshaped() {
		args, _ := json.Marshal(map[string]string{"path": name, "content": content})
		if name == "web/package.json" {
			mustOK(t, a, "read", `{"path":"web/package.json"}`)
		}
		mustOK(t, a, "write", string(args))
	}
	b, bid := k.derive(aid)
	sameChecks(t, "derived", made, lastEngineChecks(t, k.srv))
	_, cid := k.derive(bid)
	sameChecks(t, "derived from a derived one", made, lastEngineChecks(t, k.srv))
	b.r.Close()
	eventually(t, "the place to rest", func() bool { return k.state(bid) == workspace.StateResting })
	mustOK(t, k.session(), toolReopen, byID(bid))
	sameChecks(t, "reopened", made, lastEngineChecks(t, k.srv))
	if rec, ok := k.srv.keptChecks(cid); !ok || rec.Version != keptVersion {
		t.Errorf("the record at depth two: %+v, %v", rec, ok)
	}
}

// With no recorded checks, the environment of a project's check is layered from the tree as
// found, so no pass of it is definitive, though the check itself is the recorded one.
func TestAProjectCheckOfAPlaceWithNoRecordedChecksIsNotProof(t *testing.T) {
	for _, tc := range []struct {
		name            string
		recorded, off   bool
		wantsDefinitive bool
	}{
		{"recorded", true, false, true},
		{"no recorded checks", false, false, false},
		{"ecosystem checks off, so the tree gives no environment", false, true, true},
	} {
		k := newFoundKit(t, map[string]string{"workspace.md": projectMD})
		if !tc.recorded {
			rec, _ := k.srv.keptChecks(k.stored.ID)
			rec.Version, rec.Checks = 0, nil
			k.srv.storeKept(k.stored.ID, rec)
		}
		if tc.off {
			k.o.EcosystemChecks = EcosystemChecks{}
		}
		k.srv = newBox(t, k.o)
		c := k.visit()
		rep := decodeAs[check.Report](t, mustOK(t, c, toolCheck, `{"name":"unit"}`))
		if rep.State != check.StatePassed || rep.Definitive != tc.wantsDefinitive || strings.Contains(rep.NotDefinitive, foundCheck) == tc.wantsDefinitive {
			t.Errorf("%s: %+v", tc.name, rep)
		}
	}
}

// A place just made starts with no record, whatever was left under its id, also where
// nothing is derived for it.
func TestAFreshMakeStartsWithNoRecordOfChecks(t *testing.T) {
	for _, tc := range []struct {
		name, workdir string
		enabled       []string
	}{
		{"ecosystem checks off", "", nil},
		{"a place below its location", "sub", []string{"go"}},
	} {
		m := newCheckMaker(t)
		m.workdir = tc.workdir
		writeTree(t, m.dir, goModule())
		o := m.options()
		o.KeptRuns = 8
		o.EcosystemChecks = EcosystemChecks{Enabled: tc.enabled}
		srv := newBox(t, o)
		const id = "012345678901" // the fake maker's first
		srv.storeKept(id, keptRecord{Version: keptVersion, Checks: []check.Derived{{Name: "stale"}}})
		if made := got(t, cli{t: t, r: client(t, srv)}, toolMake, `{}`); made != id {
			t.Fatalf("%s: made %s", tc.name, made)
		}
		if rec, ok := srv.keptChecks(id); !ok || rec.Project == nil || rec.Version != 0 || len(rec.Checks) != 0 {
			t.Errorf("%s: the record: %+v, %v", tc.name, rec, ok)
		}
	}
}

// unchecked is a project in dir that gets no check: a Node one with yarn's
// lockfile, which a place cannot install from.
func unchecked(eco, dir, marker, content string) map[string]string {
	files := map[string]string{path.Join(dir, marker): content}
	if eco == "typescript" {
		files[path.Join(dir, "yarn.lock")] = ""
	}
	return files
}

// isSkipped rests on how agentecosystem words the entries of its list of skipped projects.
func TestTheLibrarysSkippedEntriesAreMatched(t *testing.T) {
	skippedOf := func(eco string, files map[string]string) []string {
		dir := t.TempDir()
		writeTree(t, dir, files)
		_, rep, err := check.DiscoverEcosystem(context.Background(), os.DirFS(dir), check.EcosystemOptions{Enabled: []string{eco}})
		if err != nil {
			t.Fatal(err)
		}
		return rep.Skipped
	}
	for _, tc := range []struct{ eco, marker, noLock string }{
		{"typescript", "package.json", `{"name":"m","scripts":{"test":"node --test"},"dependencies":{"x":"1.0.0"}}`},
		{"python", "pyproject.toml", "[project]\nname = \"m\"\n"},
	} {
		in := func(dir string) check.Derived { return check.Derived{Ecosystem: tc.eco, Dir: dir} }
		for _, dir := range []string{"", "web", "my web/app"} {
			skipped := skippedOf(tc.eco, unchecked(tc.eco, dir, tc.marker, tc.noLock))
			if at, ok := isSkipped(skipped, in(dir)); at != 0 || !ok {
				t.Errorf("%s %q: %d %v in %q", tc.eco, dir, at, ok, skipped)
			}
			if at, ok := isSkipped(skipped, in("other")); at != -1 || ok {
				t.Errorf("%s %q: another directory is in %q", tc.eco, dir, skipped)
			}
		}
		many := map[string]string{}
		for i := range 40 {
			maps.Copy(many, unchecked(tc.eco, fmt.Sprintf("p%02d", i), tc.marker, tc.noLock))
		}
		// Each ecosystem's list is cut on its own, so another's may follow.
		skipped := append(skippedOf(tc.eco, many), `"z": why`)
		if at, ok := isSkipped(skipped, in("p39")); at != -1 || !ok {
			t.Errorf("%s: a list cut short: %d %v in %q", tc.eco, at, ok, skipped)
		}
	}
}

// A place made from a branch reads its checks from what an agent may have written there, and
// keeps the reason in the record.
func TestAPlaceMadeFromABranchHasNoDefinitivePass(t *testing.T) {
	k := newPlacesKit(t, func(o *Options) {
		withChecks(t, o, goModule())
		o.Request.From = []workspace.ResumeFrom{{Path: ".", Branch: "work"}}
	})
	a, aid := k.place()
	b, _ := k.derive(aid)
	for what, c := range map[string]cli{"made": a, "derived": b} {
		rep := decodeAs[check.Report](t, mustOK(t, c, toolCheck, `{"name":"go-vet"}`))
		if rep.State != check.StatePassed || rep.Definitive || !strings.Contains(rep.NotDefinitive, resumedCheck) {
			t.Errorf("%s: %+v", what, rep)
		}
	}
	if rec, _ := k.srv.keptChecks(aid); !slices.Contains(rec.check("go-test").Default.Unproven, resumedCheck) {
		t.Errorf("the record: %+v", rec)
	}
}

// The checkout maker runs no plan over a place in mode rw (it refuses with ErrNotDerivable,
// not ErrNoPin), so a derived check there passes nothing, and the box does not try it again
// with less.
func TestADerivedCheckDoesNotPassInAPlaceInModeRW(t *testing.T) {
	m := newCheckMaker(t)
	writeTree(t, m.dir, goModule())
	runs := 0
	m.setRun(func(context.Context, workspace.Plan) (workspace.RunResult, error) {
		runs++
		return workspace.RunResult{}, workspace.ErrNotDerivable
	})
	o := m.options()
	o.KeptRuns = 8
	o.Allow.RW = true
	o.EcosystemChecks = EcosystemChecks{Enabled: []string{"go"}}
	c := cli{t: t, r: client(t, newBox(t, o))}
	mustOK(t, c, toolMake, `{"mode":"rw"}`)
	if text, isErr := c.do(toolCheck, `{"name":"go-test"}`); !isErr || !strings.Contains(text, "check go-test refused") || !strings.Contains(text, "in mode rw") || runs != 1 {
		t.Errorf("%d runs, %q", runs, text)
	}
}

// A recorded check whose project the search finds and skips is said once: why it is skipped,
// and that the recorded check runs. Its marker is not said to be gone.
func TestARecordedCheckOfAProjectNowSkippedIsNotSaidToBeGone(t *testing.T) {
	for _, dir := range []string{"", "web/"} {
		m := newCheckMaker(t)
		writeTree(t, m.dir, map[string]string{
			dir + "package.json":      `{"name":"web","scripts":{"test":"node --test"},"dependencies":{"x":"1.0.0"}}`,
			dir + "package-lock.json": `{"name":"web","lockfileVersion":3,"requires":true,"packages":{"":{"name":"web","dependencies":{"x":"1.0.0"}},"node_modules/x":{"version":"1.0.0"}}}`,
			dir + "a.test.js":         "import { test } from 'node:test'\ntest('adds', () => {})\n",
		})
		o := m.options()
		o.KeptRuns = 8
		o.Allow.Persistent = true
		o.StateDir = t.TempDir()
		o.EcosystemChecks = EcosystemChecks{Enabled: []string{"typescript"}}
		found := false
		o.Persistent = func(context.Context, string) (workspace.Made, bool, error) {
			return workspace.Made{ID: "0123456789ff", Descriptor: workspace.Descriptor{Root: m.dir}, Place: fakePlace(), Persistent: true}, found, nil
		}
		// The first server's make reads the tree and records; the second finds the place.
		first := cli{t: t, r: client(t, newBox(t, o))}
		mustOK(t, first, toolMake, `{"persistent":true}`)
		made := statusNames(t, first)
		if len(made) != 1 {
			t.Fatalf("%q: the first make: %v: %s", dir, made, statementText(t, first))
		}
		id, _, _ := m.recorded()
		b, err := os.ReadFile(filepath.Join(o.StateDir, "box-kept", id[0]+".json"))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(o.StateDir, "box-kept", "0123456789ff.json"), b, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(filepath.Join(m.dir, dir+"package-lock.json"), filepath.Join(m.dir, dir+"yarn.lock")); err != nil {
			t.Fatal(err)
		}
		found = true
		c := cli{t: t, r: client(t, newBox(t, o))}
		mustOK(t, c, toolMake, `{"persistent":true}`)
		if got := statusNames(t, c); !slices.Equal(got, made) {
			t.Errorf("%q: checks %v, made %v", dir, got, made)
		}
		text := statementText(t, c)
		if !strings.Contains(text, "it has no lockfile") || !strings.Contains(text, `; the check recorded when this place was first made ("`+made[0]+`") is the one that runs`) ||
			strings.Contains(text, "no check for") || strings.Contains(text, "marker is gone") {
			t.Errorf("%q: the statement: %s", dir, text)
		}
	}
}

// A source with no record gives a derived place none, at any depth.
func TestADerivedPlaceOfASourceWithNoRecordIsReadAsFound(t *testing.T) {
	k := newPlacesKit(t, func(o *Options) { withChecks(t, o, goModule()) })
	_, aid := k.place()
	k.srv.forgetChecks(aid)
	_, bid := k.derive(aid)
	_, cid := k.derive(bid)
	if ck := lastEngineChecks(t, k.srv)["go-test"]; !slices.Contains(ck.Unproven, foundCheck) {
		t.Errorf("at depth two: %q", ck.Unproven)
	}
	for _, id := range []string{bid, cid} {
		if rec, _ := k.srv.keptChecks(id); rec.Version != 0 {
			t.Errorf("a place read as found has a record of checks: %+v", rec)
		}
	}
}
