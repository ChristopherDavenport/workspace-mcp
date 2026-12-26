package check

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ChristopherDavenport/agentecosystem/checks"
	workspace "github.com/ChristopherDavenport/agentworkspace"

	"github.com/ChristopherDavenport/workspace-mcp/tools"
)

func nodeDerived(setup, run string) Derived {
	sh := func(script string) workspace.PlanCommand {
		return workspace.PlanCommand{Argv: []string{"sh", "-c", script}}
	}
	var d Derived
	d.Name, d.Ecosystem = "typescript-test", "typescript"
	d.Default.Setup = []workspace.PlanCommand{sh(setup)}
	d.Default.Plan = workspace.Plan{Run: []workspace.PlanCommand{sh(run)}}
	d.Default.Reader = "js-test"
	return d
}

func TestASetupGoesBeforeTheBuildOfAMadePlaceOnly(t *testing.T) {
	d := nodeDerived("npm ci", "node --test")
	d.Default.Plan.Build = []workspace.PlanCommand{{Argv: []string{"build"}}}
	d.Default.Unproven = []string{"a member\nis not run"}
	made := FromDerived(d, false)
	if made.Setup != 1 || len(made.Plan.Build) != 2 || made.Plan.Build[0].Argv[2] != "npm ci" || made.Plan.Build[1].Argv[0] != "build" {
		t.Errorf("made: setup %d, build %+v", made.Setup, made.Plan.Build)
	}
	in := FromDerived(d, true)
	if in.Setup != 0 || len(in.Plan.Build) != 1 || in.Plan.Build[0].Argv[0] != "build" {
		t.Errorf("in place: setup %d, build %+v", in.Setup, in.Plan.Build)
	}
	if !slices.Equal(made.Unproven, []string{"a member is not run"}) || !slices.Equal(in.Unproven, made.Unproven) {
		t.Errorf("unproven: %q and %q", made.Unproven, in.Unproven)
	}
	if len(d.Default.Plan.Build) != 1 || len(d.Default.Setup) != 1 {
		t.Errorf("the derived check was changed: %+v", d.Default)
	}
}

// The setup is what npm ci would do to the person's own directory: run in place, it must
// not run at all. The served directory is reached through a link, and the report's paths
// are read relative to the real one.
func TestInPlaceNeverRunsTheSetupAndNamesFilesFromTheRealPath(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "node_modules", "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "served")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	ws, err := workspace.NewLocal(link, tools.DefaultEnv(nil))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ws.Close() })
	report := `printf '{"numTotalTestSuites":1,"success":true,"testResults":[{"name":"%s/a.test.js","status":"passed","assertionResults":[{"ancestorTitles":[],"title":"adds","status":"passed"}]}]}\n' "$(pwd -P)"`
	d := nodeDerived("rm -rf node_modules; touch setup-ran", report)
	d.Default.Expect = []Expected{{Package: "a.test.js", Tests: []string{"adds"}, Any: true}}
	e, err := NewInPlaceEngine(tools.NewFiles(ws), nil, InPlaceOptions{Dir: link, StateDir: filepath.Join(t.TempDir(), "s"), Derived: []Derived{d}})
	if err != nil {
		t.Fatal(err)
	}
	rep := runNamed(t, e, "typescript-test")
	if rep.State != StatePassed || rep.Tests == nil || rep.Tests.Passed != 1 || len(rep.Tests.Missing) != 0 || rep.Steps.Build.Ran {
		t.Errorf("%+v, tests %+v", rep, rep.Tests)
	}
	if _, err := os.Stat(filepath.Join(dir, "node_modules", "x")); err != nil {
		t.Errorf("node_modules is gone: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "setup-ran")); !os.IsNotExist(err) {
		t.Errorf("the setup ran in place: %v", err)
	}
}

func runNamed(t *testing.T, e *Engine, name string) Report {
	t.Helper()
	res, err := e.run(context.Background(), name)
	if err != nil {
		t.Fatal(err)
	}
	var rep Report
	if err := json.Unmarshal([]byte(res.Output.Text), &rep); err != nil {
		t.Fatalf("%q: %v", res.Output.Text, err)
	}
	return rep
}

func TestEveryUnprovenReasonMakesAPassNotDefinitive(t *testing.T) {
	for name, ck := range map[string]Check{
		"no list":     {},
		"with a list": {Expect: expecting("TestA", "TestB")},
		"a guard off": {ExpectNotes: []string{"the list is off"}},
	} {
		ck.Unproven = []string{"the tests of web are not run", "only the exit status says how it went"}
		rep, _ := expectRun(t, ck, "gotest-pass.jsonl", 0, nil)
		if rep.State != StatePassed || rep.Definitive {
			t.Errorf("%s: %+v", name, rep)
		}
		for _, u := range ck.Unproven {
			if !strings.Contains(rep.NotDefinitive, u) {
				t.Errorf("%s: %q does not say %q", name, rep.NotDefinitive, u)
			}
		}
	}
}

func TestAnUnprovenReasonLeavesAFailureDefinitive(t *testing.T) {
	ck := Check{Unproven: []string{"the tests of web are not run"}}
	for _, exit := range []int{0, 1} {
		if rep, _ := expectRun(t, ck, "gotest-fail.jsonl", exit, nil); rep.State != StateFailed || !rep.Definitive {
			t.Errorf("exit %d: %s, %v, %q", exit, rep.State, rep.Definitive, rep.NotDefinitive)
		} else if !slices.Contains(rep.Notes, "a pass would not be definitive: the tests of web are not run") {
			t.Errorf("exit %d: the notes do not say what was not run: %q", exit, rep.Notes)
		}
	}
}

func TestAPackageNamedLikePnpmsErrorIsNotALockfileOutOfStep(t *testing.T) {
	if lockfileBehind(" ERR_PNPM_NO_OFFLINE_TARBALL  https://registry.npmjs.org/ERR_PNPM_NO_LOCKFILE/-/x.tgz\n") {
		t.Error("a package's name is taken for pnpm's error")
	}
	for _, said := range []string{" ERR_PNPM_NO_LOCKFILE  Cannot install", "Scope: all\n[ERR_PNPM_OUTDATED_LOCKFILE] Cannot install"} {
		if !lockfileBehind(said) {
			t.Errorf("not seen: %q", said)
		}
	}
}

// installer answers a run whose setup command printed out and exited with exit; the run
// step runs all the same, as a maker's does, without what was to be installed.
type installer struct {
	t    *testing.T
	out  string
	exit int
}

func (i installer) Run(context.Context, workspace.Plan) (workspace.RunResult, error) {
	dir := i.t.TempDir()
	write := func(name, text string) string {
		f := filepath.Join(dir, name)
		if err := os.WriteFile(f, []byte(text), 0o644); err != nil {
			i.t.Fatal(err)
		}
		return f
	}
	step := func(name, text string, exit int) workspace.StepResult {
		return workspace.StepResult{Ran: true, Commands: []workspace.CommandResult{{Ran: true, Exit: exit, Output: write(name, text)}}}
	}
	return workspace.RunResult{Dir: dir, Build: step("build-1.out", i.out, i.exit), Run: step("run-1.out", "Error: Cannot find module vitest\n", 1)}, nil
}

func (installer) Tree(context.Context) func(workspace.Plan) ([]workspace.RepoTree, error) {
	return noTrees
}

func TestAFailedSetupIsSaidAsThatAndNotAsMissingTests(t *testing.T) {
	ck := FromDerived(nodeDerived("npm ci", "node --test"), false)
	ck.Expect = []Expected{{Package: "a.test.js", Tests: []string{"adds"}}}
	out := strings.Repeat("x", 2*maxFailureOutput) + "\nnpm error code ENOTCACHED\x1b[2J\n"
	e, err := New(Options{Checks: map[string]Check{"t": ck}, Source: installer{t, out, 1}, KeptRuns: 4, Intro: "i", Covers: "c"})
	if err != nil {
		t.Fatal(err)
	}
	rep := runNamed(t, e, "t")
	if rep.State != StateFailed || !strings.HasPrefix(rep.Why, "the dependencies could not be installed (build command 0 (sh) exited 1)") {
		t.Errorf("the verdict: %s %q", rep.State, rep.Why)
	}
	if rep.Definitive || !strings.HasPrefix(rep.NotDefinitive, "the dependencies could not be installed, so no test was judged: a package is not in the place's cache, and a check has no network; a fetch into the place brings it") {
		t.Errorf("definitive %v: %q", rep.Definitive, rep.NotDefinitive)
	}
	notes := strings.Join(rep.Notes, "\n")
	if rep.Tests != nil || strings.Contains(notes+rep.Why, "did not run") {
		t.Errorf("tests are judged: %+v, %q, %q", rep.Tests, rep.Why, notes)
	}
	if !strings.Contains(notes, "  | npm error code ENOTCACHED") || strings.Contains(notes, "\x1b") || len(notes) > 2*maxFailureOutput {
		t.Errorf("the end of the install's output: %q", notes)
	}
	// An install that worked is judged as any run.
	e, err = New(Options{Checks: map[string]Check{"t": ck}, Source: installer{t, out, 0}, KeptRuns: 4, Intro: "i", Covers: "c"})
	if err != nil {
		t.Fatal(err)
	}
	if rep = runNamed(t, e, "t"); rep.Tests == nil || !strings.Contains(rep.Why, "did not run") {
		t.Errorf("an install that worked: %q, %+v", rep.Why, rep.Tests)
	}
}

func TestANodeCheckIsToldOfInNodesWords(t *testing.T) {
	if got := missingCauses("typescript"); strings.Contains(got, "TestMain") || !strings.Contains(got, "unbuilt or unresolved") {
		t.Errorf("causes: %s", got)
	}
	got := strings.Join(manifestNotes([]string{"package.json", "web/package-lock.json", "pnpm-lock.yaml", "vite.config.ts", "go.mod"}), "\n")
	for _, want := range []string{
		`"package.json" changed since the start: a pass may rest on its dependencies, scripts or test settings`,
		`"web/package-lock.json" changed since the start: a pass may rest on the dependencies it lists`,
		`"pnpm-lock.yaml" changed since the start: a pass may rest on the dependencies it lists`,
		`"vite.config.ts" changed since the start: a pass may rest on its settings`,
		`"go.mod" changed since the start: a pass may rest on its replace or require lines`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in:\n%s", want, got)
		}
	}
}

func TestAProjectWithNoCheckIsNamedWithWhy(t *testing.T) {
	got := SkippedNotes(checks.Report{Skipped: []string{"web\nforged\u202e: it has no lockfile this knows"}})
	want := []string{"ecosystem checks: no check for web forged: it has no lockfile this knows"}
	if !slices.Equal(got, want) {
		t.Errorf("%q", got)
	}
}

func TestAFileWhoseTestsAreMissingIsNotCountedAsOneMore(t *testing.T) {
	expect := []checks.Expected{{Package: "a.test.js", Tests: []string{"one", "two"}, Any: true}, {Package: "b.test.js", Any: true}}
	got := withoutRedundant([]string{"a.test.js", "a.test.js.one", "a.test.js.two", "b.test.js"}, expect)
	if want := []string{"a.test.js.one", "a.test.js.two", "b.test.js"}; !slices.Equal(got, want) {
		t.Errorf("%q, want %q", got, want)
	}
}

func TestInPlaceACheckSaysThatNothingIsInstalled(t *testing.T) {
	const said = "; nothing is installed first (a made place runs sh -c npm ci)"
	d := nodeDerived("npm ci", "node --test")
	if ck := FromDerived(d, true); !strings.HasSuffix(ck.Origin, said) {
		t.Errorf("in place: %q", ck.Origin)
	}
	if ck := FromDerived(d, false); strings.Contains(ck.Origin, "installed") {
		t.Errorf("in a made place: %q", ck.Origin)
	}
	if why := uninstalledReason("ERR_PNPM_NO_OFFLINE_TARBALL"); !strings.Contains(why, "pnpm 11") {
		t.Errorf("pnpm's miss: %q", why)
	}
	if why := uninstalledReason("Network connectivity is disabled"); !strings.HasSuffix(why, "a fetch into the place brings it") {
		t.Errorf("uv's miss: %q", why)
	}
}

func TestOnlyACacheMissIsSaidToBeOneAndTheReasonComesFirst(t *testing.T) {
	ck := FromDerived(nodeDerived("npm ci", "node --test"), false)
	ck.Unproven = []string{"the tests of web are not run"}
	for out, miss := range map[string]bool{
		"npm error code ENOTCACHED\n":    true,
		" ERR_PNPM_NO_OFFLINE_TARBALL\n": true,
		"  × Failed to download `x==1`\n  ╰─▶ Network connectivity is disabled, but the\n      requested data wasn't found in the cache for:\n": true,
		"npm error code EINTEGRITY\n": false,
		"":                            false,
	} {
		e, err := New(Options{Checks: map[string]Check{"t": ck}, Source: installer{t, out, 1}, KeptRuns: 4, Intro: "i", Covers: "c"})
		if err != nil {
			t.Fatal(err)
		}
		rep := runNamed(t, e, "t")
		if got := strings.Contains(rep.NotDefinitive, "not in the place's cache"); got != miss {
			t.Errorf("%q: %q", out, rep.NotDefinitive)
		}
		if rep.State != StateFailed || rep.Definitive || !strings.HasPrefix(rep.NotDefinitive, "the dependencies could not be installed") || !strings.HasSuffix(rep.NotDefinitive, "; the tests of web are not run") {
			t.Errorf("%q: %s, %v, %q", out, rep.State, rep.Definitive, rep.NotDefinitive)
		}
	}
}

// A build step of the plan's own that fails is of the tree: it does not build.
func TestAFailedBuildAfterTheSetupIsDefinitive(t *testing.T) {
	d := nodeDerived("npm ci", "node --test")
	d.Default.Plan.Build = []workspace.PlanCommand{{Argv: []string{"pnpm", "run", "build"}}}
	ck := FromDerived(d, false)
	e, err := New(Options{Checks: map[string]Check{"t": ck}, Source: builder{installer{t, "ok\n", 0}}, KeptRuns: 4, Intro: "i", Covers: "c"})
	if err != nil {
		t.Fatal(err)
	}
	rep := runNamed(t, e, "t")
	if rep.State != StateFailed || !rep.Definitive || rep.Why != "the build failed (build command 1 (pnpm) exited 2)" || rep.Tests == nil {
		t.Errorf("%s, %v, %q, %+v", rep.State, rep.Definitive, rep.Why, rep.Tests)
	}
}

// builder answers a run whose setup ended well and whose build command then failed.
type builder struct{ installer }

func (b builder) Run(ctx context.Context, p workspace.Plan) (workspace.RunResult, error) {
	r, err := b.installer.Run(ctx, p)
	r.Build.Commands = append(r.Build.Commands, workspace.CommandResult{Ran: true, Exit: 2})
	return r, err
}

func TestANodeTestIsNamedByItsFileThenItsTitle(t *testing.T) {
	expect := []checks.Expected{{Package: "test/a.test.js", Tests: []string{"add > adds"}}}
	for ecosystem, want := range map[string]string{"typescript": "test/a.test.js > add > adds", "go": "test/a.test.js.add > adds"} {
		if got := renamed([]string{"test/a.test.js.add > adds"}, expect, ecosystem); !slices.Equal(got, []string{want}) {
			t.Errorf("%s: %q", ecosystem, got)
		}
		brief := (&Tests{Failures: []TestFailure{{Package: "test/a.test.js", Test: "add > adds"}}}).brief(ecosystem)
		if !slices.Equal(brief.FailingTests, []string{want}) {
			t.Errorf("%s: %q", ecosystem, brief.FailingTests)
		}
	}
}

// answers is a source whose run is the same whatever the plan: each command's output and
// exit status, and the paths that changed.
type answers struct {
	t          *testing.T
	build, run []answer
	changed    []string
}

type answer struct {
	out  string
	exit int
}

func (a answers) Run(context.Context, workspace.Plan) (workspace.RunResult, error) {
	dir := a.t.TempDir()
	step := func(name string, as []answer) workspace.StepResult {
		st := workspace.StepResult{Ran: len(as) > 0}
		for i, c := range as {
			f := filepath.Join(dir, fmt.Sprintf("%s-%d.out", name, i))
			if err := os.WriteFile(f, []byte(c.out), 0o644); err != nil {
				a.t.Fatal(err)
			}
			st.Commands = append(st.Commands, workspace.CommandResult{Ran: true, Exit: c.exit, Output: f})
		}
		return st
	}
	return workspace.RunResult{Dir: dir, Build: step("build", a.build), Run: step("run", a.run), Changed: a.changed}, nil
}

func (answers) Tree(context.Context) func(workspace.Plan) ([]workspace.RepoTree, error) {
	return noTrees
}

func answered(t *testing.T, cs map[string]Check, src answers) Report {
	t.Helper()
	e, err := New(Options{Checks: cs, Source: src, KeptRuns: 4, Intro: "i", Covers: "c"})
	if err != nil {
		t.Fatal(err)
	}
	return runNamed(t, e, "t")
}

// report is a js-test report of one passing test of a.test.js.
const report = `{"numTotalTestSuites":1,"success":true,"testResults":[{"name":"a.test.js","status":"passed","assertionResults":[{"ancestorTitles":[],"title":"adds","status":"passed"}]}]}
`

func TestAFailedBuildIsSaidBeforeTheMissingTests(t *testing.T) {
	d := nodeDerived("npm ci", "node --test")
	d.Default.Plan.Build = []workspace.PlanCommand{{Argv: []string{"pnpm", "run", "build"}}}
	d.Default.Expect = []Expected{{Package: "a.test.js", Tests: []string{"adds", "gone"}}}
	rep := answered(t, map[string]Check{"t": FromDerived(d, false)}, answers{t: t,
		build: []answer{{"ok\n", 0}, {"src/x.ts: error TS2322\n", 2}}, run: []answer{{report, 0}}})
	want := "the build failed (build command 1 (pnpm) exited 2); the end of its output is in notes; 1 of the tests you started with did not run"
	if rep.State != StateFailed || !rep.Definitive || rep.Why != want {
		t.Errorf("%s, %v, %q", rep.State, rep.Definitive, rep.Why)
	}
	if notes := strings.Join(rep.Notes, "\n"); !strings.Contains(notes, "  | src/x.ts: error TS2322") {
		t.Errorf("notes: %q", notes)
	}
}

func TestARustCompileErrorIsSaidBeforeTheMissingTests(t *testing.T) {
	ck := Check{
		Plan:      workspace.Plan{Run: []workspace.PlanCommand{{Argv: []string{"cargo", "test"}}}},
		Reader:    "cargo-test",
		Ecosystem: "rust",
		Expect:    []checks.Expected{{Package: "p-a", Tests: []string{"adds"}}},
	}
	compile := "   Compiling p-a v0.1.0 (/w/a)\nerror[E0308]: mismatched types\n --> a/src/lib.rs:2:5\nerror: could not compile `p-a` (lib test) due to 1 previous error\n"
	rep := answered(t, map[string]Check{"t": ck}, answers{t: t, run: []answer{{compile, 101}}})
	want := "the build failed (run command 0 (cargo) exited 101): a package did not compile; the compiler's errors are in tests.failures; 1 of the tests you started with did not run"
	if rep.State != StateFailed || !rep.Definitive || rep.Why != want {
		t.Errorf("%s, %v, %q", rep.State, rep.Definitive, rep.Why)
	}
	if rep.Tests == nil || len(rep.Tests.Failures) != 1 || !strings.Contains(rep.Tests.Failures[0].Output, "mismatched types") {
		t.Errorf("tests: %+v", rep.Tests)
	}
	// A run that failed for another reason is not said to be a build.
	rep = answered(t, map[string]Check{"t": ck}, answers{t: t, run: []answer{{"process didn't exit successfully\n", 101}}})
	if strings.Contains(rep.Why, "build failed") {
		t.Errorf("why: %q", rep.Why)
	}
}

// Go says a package did not compile in an event of its own, and runs the others' tests.
func TestAGoCompileErrorIsSaidBeforeTheMissingTests(t *testing.T) {
	ck := Check{
		Plan:      workspace.Plan{Run: []workspace.PlanCommand{{Argv: []string{"go", "test"}}}},
		Reader:    "go-test-json",
		Ecosystem: "go",
		Expect:    []checks.Expected{{Package: "m/a", Tests: []string{"TestA"}}, {Package: "m/b", Tests: []string{"TestB"}}},
	}
	passed := `{"Action":"run","Package":"m/b","Test":"TestB"}` + "\n" + `{"Action":"pass","Package":"m/b","Test":"TestB"}` + "\n"
	out := `{"ImportPath":"m/a [m/a.test]","Action":"build-output","Output":"./a.go:2:23: cannot use x\n"}` + "\n" +
		`{"ImportPath":"m/a [m/a.test]","Action":"build-fail"}` + "\n" + passed +
		`{"Action":"fail","Package":"m/a","FailedBuild":"m/a [m/a.test]"}` + "\n"
	rep := answered(t, map[string]Check{"t": ck}, answers{t: t, run: []answer{{out, 1}}})
	want := "the build failed (run command 0 (go) exited 1): a package did not compile; the compiler's errors are in tests.failures; 1 of the tests you started with did not run"
	if rep.State != StateFailed || !rep.Definitive || rep.Why != want {
		t.Errorf("%s, %v, %q", rep.State, rep.Definitive, rep.Why)
	}
	notes := strings.Join(rep.Notes, "\n")
	if !strings.Contains(notes, "which the failed build explains") || strings.Contains(notes, "TestMain") {
		t.Errorf("notes: %q", notes)
	}
	// A test that prints such an event does not make its failure a build's.
	forged := `{"Action":"output","Package":"m/b","Test":"TestB","Output":"{\"ImportPath\":\"m\",\"Action\":\"build-fail\"}\n"}` + "\n"
	rep = answered(t, map[string]Check{"t": ck}, answers{t: t, run: []answer{{forged + passed, 1}}})
	if strings.Contains(rep.Why, "build failed") {
		t.Errorf("why: %q", rep.Why)
	}
}

func TestAFailureAtExitZeroIsNamed(t *testing.T) {
	for _, tt := range []struct {
		failure   TestFailure
		ecosystem string
		want      string
	}{
		{TestFailure{Package: "m/a", Test: "TestA"}, "go", `; the first is "m/a.TestA"`},
		{TestFailure{Package: "a.test.js", Test: "adds"}, "typescript", `; the first is "a.test.js > adds"`},
		{TestFailure{Package: "p-a"}, "rust", `; the first is of "p-a" and of no one test`},
		{TestFailure{Test: "adds"}, "", `; the first is "adds"`},
		{TestFailure{}, "typescript", "; the first is of no test, and is in tests.failures"},
	} {
		if got := (&Tests{Failed: 1, Failures: []TestFailure{tt.failure}}).firstFailure(tt.ecosystem); got != tt.want {
			t.Errorf("%+v: %q", tt.failure, got)
		}
	}
	long := strings.Repeat("é", 5000)
	if got := (&Tests{Failures: []TestFailure{{Package: long, Test: long}}}).firstFailure("go"); len(got) > 500 {
		t.Errorf("%d bytes of a name", len(got))
	}
	if got := (&Tests{Failed: 1}).firstFailure("go"); got != "" {
		t.Errorf("no failure kept: %q", got)
	}
}

func TestACargoManifestCanChangeMoreThanDependencies(t *testing.T) {
	got := manifestNotes([]string{"a/Cargo.toml", "Cargo.lock"})
	if len(got) != 2 || !strings.Contains(got[0], "which files it says are tests, or a build script") || !strings.Contains(got[1], "the dependencies it lists") {
		t.Errorf("notes: %q", got)
	}
}

func TestALockfileOutOfStepIsTheTreesFaultAndDefinitive(t *testing.T) {
	ck := FromDerived(nodeDerived("npm ci", "node --test"), false)
	usage := strings.Repeat("npm error [--option]\n", 200)
	for name, out := range map[string]string{
		"npm":           "npm error code EUSAGE\nnpm error\nnpm error `npm ci` can only install packages when your package.json and package-lock.json or npm-shrinkwrap.json are in sync.\nnpm error Missing: left-pad@1.3.0 from lock file\n" + usage,
		"npm, no lock":  "npm error code EUSAGE\nnpm error\nnpm error The `npm ci` command can only install with an existing package-lock.json or\n" + usage,
		"pnpm":          " ERR_PNPM_OUTDATED_LOCKFILE  Cannot install with \"frozen-lockfile\"\n",
		"pnpm, no lock": " ERR_PNPM_NO_LOCKFILE  Cannot install with \"frozen-lockfile\" because pnpm-lock.yaml is absent\n",
	} {
		rep := answered(t, map[string]Check{"t": ck}, answers{t: t, build: []answer{{out, 1}}, run: []answer{{"", 1}}})
		if rep.State != StateFailed || !rep.Definitive || !strings.Contains(rep.Why, "the lockfile is not in step with package.json") || rep.Tests != nil {
			t.Errorf("%s: %s, %v, %q", name, rep.State, rep.Definitive, rep.Why)
		}
		// What says why is at the start of it, not the end.
		if notes := strings.Join(rep.Notes, "\n"); !strings.Contains(notes, "the start of what the install printed:\n  | "+strings.SplitN(out, "\n", 2)[0]) {
			t.Errorf("%s: notes %q", name, notes)
		}
	}
	// npm may say that the cache lacks a package's metadata where the lockfile is behind.
	miss := "npm error code ENOTCACHED\nnpm error request to https://registry.npmjs.org/left-pad failed\n"
	rep := answered(t, map[string]Check{"t": ck}, answers{t: t, build: []answer{{miss, 1}}})
	if rep.Definitive || !strings.Contains(rep.NotDefinitive, "not in step with package.json") {
		t.Errorf("%v, %q", rep.Definitive, rep.NotDefinitive)
	}
}

func TestAPackageJSONNoCheckWasMadeFromMakesAPassNotDefinitive(t *testing.T) {
	ck := FromDerived(nodeDerived("npm ci", "node --test"), false)
	ck.Setup, ck.Plan.Build, ck.Manifests = 0, nil, []string{"package.json", "web/package.json"}
	other := Check{Plan: ck.Plan, Ecosystem: "typescript", Manifests: []string{"tool/package.json"}}
	both := map[string]Check{"t": ck, "u": other}
	said := `"packages/new/package.json": no check was made from it: its tests may not run`
	changed := []string{"package.json", "web/package.json", "tool/package.json", "node_modules/x/package.json", "packages/new/package.json", "src/a.js"}
	rep := answered(t, both, answers{t: t, run: []answer{{report, 0}}, changed: changed})
	if rep.State != StatePassed || rep.Definitive || rep.NotDefinitive != said {
		t.Errorf("%s, %v, %q", rep.State, rep.Definitive, rep.NotDefinitive)
	}
	// A failure stays one, and says it too.
	rep = answered(t, both, answers{t: t, run: []answer{{report, 1}}, changed: changed})
	if !rep.Definitive || !strings.Contains(strings.Join(rep.Notes, "\n"), said) {
		t.Errorf("%v, %v", rep.Definitive, rep.Notes)
	}
	// Node alone.
	ck.Ecosystem = "go"
	rep = answered(t, map[string]Check{"t": ck}, answers{t: t, run: []answer{{report, 0}}, changed: changed})
	if !rep.Definitive {
		t.Errorf("another ecosystem: %q", rep.NotDefinitive)
	}
}
