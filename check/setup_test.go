package check

import (
	"context"
	"encoding/json"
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

func (installer) Tree(context.Context) ([]workspace.RepoTree, error) { return nil, nil }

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
	if rep.Definitive || !strings.HasPrefix(rep.NotDefinitive, "the dependencies could not be installed, so no test was judged: a package is not in the cache") {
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

func TestOnlyACacheMissIsSaidToBeOneAndTheReasonComesFirst(t *testing.T) {
	ck := FromDerived(nodeDerived("npm ci", "node --test"), false)
	ck.Unproven = []string{"the tests of web are not run"}
	for out, miss := range map[string]bool{
		"npm error code ENOTCACHED\n":    true,
		" ERR_PNPM_NO_OFFLINE_TARBALL\n": true,
		"npm error code EUSAGE\n":        false,
		"":                               false,
	} {
		e, err := New(Options{Checks: map[string]Check{"t": ck}, Source: installer{t, out, 1}, KeptRuns: 4, Intro: "i", Covers: "c"})
		if err != nil {
			t.Fatal(err)
		}
		rep := runNamed(t, e, "t")
		if got := strings.Contains(rep.NotDefinitive, "not in the cache"); got != miss {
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
	if rep.State != StateFailed || !rep.Definitive || rep.Why != "build command 1 (pnpm) exited 2" || rep.Tests == nil {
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
