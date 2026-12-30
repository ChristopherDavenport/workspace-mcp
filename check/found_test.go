package check_test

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

	"github.com/ChristopherDavenport/agenttool"
	workspace "github.com/ChristopherDavenport/agentworkspace"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/check"
	"github.com/ChristopherDavenport/workspace-mcp/connect"
	"github.com/ChristopherDavenport/workspace-mcp/offer"
	"github.com/ChristopherDavenport/workspace-mcp/tools"
	"github.com/ChristopherDavenport/workspace-mcp/toolset"
)

// files is a directory holding files, and repos of it the repositories.
func files(t *testing.T, content map[string]string, repos ...string) string {
	t.Helper()
	dir := t.TempDir()
	k := &kit{t: t, dir: dir}
	for name, text := range content {
		k.write(name, text)
	}
	for _, r := range repos {
		k.repo(r)
	}
	return dir
}

// newFound serves the in-place engine over dir that finds the ecosystems' checks.
func newFound(t *testing.T, dir string, ecosystems ...string) *kit {
	t.Helper()
	return newEngineKit(t, dir, nil, check.InPlaceOptions{Find: ecosystems})
}

// newEngineKit serves the in-place engine over dir with the person's checks, made
// with o.
func newEngineKit(t *testing.T, dir string, own map[string]check.Check, o check.InPlaceOptions) *kit {
	t.Helper()
	// A check's go runs on the module it finds, not on this test's flags.
	t.Setenv("GOFLAGS", "")
	t.Setenv("GOWORK", "off")
	ws, err := workspace.NewLocal(dir, tools.DefaultEnv(nil))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ws.Close() })
	return newKitOver(t, ws, dir, own, o)
}

// newKitOver is newEngineKit over ws, whose directory is dir.
func newKitOver(t *testing.T, ws workspace.Workspace, dir string, own map[string]check.Check, o check.InPlaceOptions) *kit {
	t.Helper()
	f := tools.NewFiles(ws)
	state := filepath.Join(t.TempDir(), "state")
	o.Dir, o.StateDir = dir, state
	eng, err := check.NewInPlaceEngine(f, own, o)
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
	return &kit{t: t, dir: dir, state: state, r: r}
}

// claims are the subjects of a call.
func (k *kit) claims(tool, args string) []string {
	k.t.Helper()
	f, err := k.r.Facts(context.Background(), connect.Call{Tool: tool, Call: agenttool.Call{ID: "x", Args: json.RawMessage(args)}})
	if err != nil {
		k.t.Fatalf("facts %s %s: %v", tool, args, err)
	}
	var out []string
	for _, c := range f.Calls {
		out = append(out, c.Text)
	}
	return out
}

const gomod = "module m\ngo 1.21\n"

const alone = "done and definitive are of these checks alone"

func TestACheckStatusFindsTheProjectOfADirectory(t *testing.T) {
	dir := files(t, map[string]string{
		"app/go.mod": gomod, "app/m.go": "package m\n",
		"lib/tool/go.mod": gomod, "lib/tool/pkg/x.go": "package pkg\n",
	}, "app", "lib")
	gitIn(t, filepath.Join(dir, "app"), "worktree", "add", "-q", "-b", "wt", "../.worktrees/wt")
	k := newFound(t, dir, "go")
	if st := k.status(); len(st.Checks) != 0 {
		t.Fatalf("at the start: %s", entries(st))
	}
	for _, tc := range []struct{ name, dir, want, note string }{
		{"a sibling repository", "app", "go-test-app go-vet-app", alone},
		{"a worktree under a dot directory", ".worktrees/wt", "go-test-worktrees-wt go-vet-worktrees-wt", alone},
		{"below a project", "lib/tool/pkg", "go-test-lib-tool go-vet-lib-tool", `the project is in "lib/tool"; ` + alone},
		{"below a known project, which adds nothing", "lib/tool/pkg", "go-test-lib-tool go-vet-lib-tool", `the project is in "lib/tool"; ` + alone},
		{"a directory with its check", "lib/tool", "go-test-lib-tool go-vet-lib-tool", "done and definitive are of the checks at or below dir alone"},
	} {
		st := k.statusOf(tc.dir)
		if entries(st) != tc.want || st.Note != tc.note {
			t.Errorf("%s: %q, note %q", tc.name, entries(st), st.Note)
		}
	}
	st := k.statusOf("app")
	if o := st.Checks[0].Origin; !strings.Contains(o, "found when its directory was asked about, at ") || !strings.Contains(o, " UTC, its tests listed then and not at the start") {
		t.Errorf("origin %q", o)
	}
	if st := k.status(); len(st.Checks) != 6 {
		t.Errorf("all: %s", entries(st))
	}
}

func TestACheckStatusSaysWhyNothingIsFound(t *testing.T) {
	dir := files(t, map[string]string{
		"app/go.mod": gomod, "app/.gitignore": "out/\n", "app/f": "",
		"plain/go.mod":     gomod,
		"lfs/go.mod":       gomod,
		"empty/f":          "",
		"web/x/f":          "",
		"web/package.json": `{"name":"w","scripts":{"test":"node --test"}}`,
		"a:b/go.mod":       gomod,
		"a(b)/go.mod":      gomod,
	}, "app", "lfs", "empty", "web", "a(b)", "a:b")
	(&kit{t: t, dir: dir}).write("app/out/go.mod", gomod)
	gitIn(t, filepath.Join(dir, "lfs"), "config", "filter.lfs.clean", "git-lfs clean -- %f")
	k := newFound(t, dir, "go", "typescript")
	const (
		relative = "dir is a path inside the workspace, relative to its root"
		unnamed  = "the project's directory cannot be named in a permission rule, so its checks are not added"
		missing  = "there is no such directory in the workspace"
		noRepo   = "the directory is in no git repository of the workspace, so no checks are looked for"
		none     = "no project of the enabled ecosystems holds the directory"
	)
	for _, tc := range []struct{ name, dir, note string }{
		{"no directory", "nope", missing},
		{"a file", "app/f", missing},
		{"outside", "../elsewhere", relative},
		{"an absolute path", filepath.Join(dir, "app"), relative},
		{"no repository", "plain", noRepo},
		{"the folder itself", ".", noRepo},
		{"ignored", "app/out", "the repository ignores the directory, so no checks are looked for"},
		{"configuration", "lfs", "the repository's configuration would run a program or move its work tree, so no checks are looked for"},
		{"no project", "empty", none},
		{"node", "web/x", "ecosystem checks: no check for \"web\": a Node project's check is derived only by Discover, since its plan is read from a script that may have changed since"},
		{"a name no rule can hold", "a(b)", unnamed},
		{"a name a rule would read as another's", "a:b", unnamed},
	} {
		st := k.statusOf(tc.dir)
		if len(st.Checks) != 0 || st.Note != tc.note {
			t.Errorf("%s: %q, note %q", tc.name, entries(st), st.Note)
		}
	}
	// What is known below dir is given as before, with why.
	k.statusOf("app")
	(&kit{t: t, dir: dir}).write("app/sub/f", "")
	if st := k.statusOf("."); len(st.Checks) != 2 || st.Note != "done and definitive are of the checks at or below dir alone; "+noRepo {
		t.Errorf("known below: %q, note %q", entries(st), st.Note)
	}
}

func TestAFoundChecksClaims(t *testing.T) {
	dir := files(t, map[string]string{"app/go.mod": gomod}, "app")
	k := newFound(t, dir, "go")
	abs := filepath.Join(dir, "app")
	for args, want := range map[string]string{
		`{}`:                    "check:status",
		`{"dir":"./app/"}`:      "check:status:app",
		`{"dir":"` + abs + `"}`: "check:status:" + abs,
		`{"dir":"."}`:           "check:status:.",
		`{"dir":"a\nb"}`:        "check:status:a b",
	} {
		if got := k.claims("check_status", args); !slices.Equal(got, []string{want}) {
			t.Errorf("check_status %s claims %v", args, got)
		}
	}
	k.statusOf("app")
	got := k.claims("check", `{"name":"go-test-app"}`)
	if !slices.Equal(got, []string{"check:run:go-test-app", "check:found:app:test"}) {
		t.Errorf("a found check's run claims %v", got)
	}
}

func TestAFoundCheckRunsInItsRepositoryWithTheProgramOfTheStart(t *testing.T) {
	planted := t.TempDir()
	t.Setenv("PATH", planted+string(os.PathListSeparator)+os.Getenv("PATH"))
	dir := files(t, map[string]string{"lib/go.mod": gomod, "lib/m_test.go": "package m\nimport \"testing\"\nfunc TestM(t *testing.T) {}\n"}, "lib")
	k := newFound(t, dir, "go")
	// A go planted on the PATH after the start is not the one a find runs.
	if err := os.WriteFile(filepath.Join(planted, "go"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	st := k.statusOf("lib")
	if entries(st) != "go-test-lib go-vet-lib" || strings.Contains(st.Checks[0].Origin, planted) {
		t.Fatalf("%q, origin %q", entries(st), st.Checks[0].Origin)
	}
	rep := k.report("go-test-lib")
	if rep.State != check.StatePassed || treePaths(rep) != "lib" || rep.Definitive {
		t.Errorf("state %s (%s), trees %q, definitive %v", rep.State, rep.Why, treePaths(rep), rep.Definitive)
	}
	if st := k.statusOf("lib"); strings.Join(st.Done, " ") != "go-test-lib" {
		t.Errorf("done %v", st.Done)
	}
}

func TestANameStaysWithItsDirectory(t *testing.T) {
	content := map[string]string{"r/a-b/go.mod": gomod, "r/a/b/go.mod": gomod}
	for i := range 16 {
		content[fmt.Sprintf("r/m%02d/go.mod", i)] = gomod
	}
	k := newFound(t, files(t, content, "r"), "go")
	taken := "go-test-r-a-b is already the name of another check, so this one is not added"
	k.statusOf("r/a-b")
	if st := k.statusOf("r/a/b"); len(st.Checks) != 0 || !strings.Contains(st.Note, taken) {
		t.Errorf("a name taken: %q, note %q", entries(st), st.Note)
	}
	// 15 more fill the 32; the 16th drops the oldest, whose names stay its own.
	for i := range 16 {
		st := k.statusOf(fmt.Sprintf("r/m%02d", i))
		if dropped := strings.Contains(st.Note, "dropped to make room, and found again by asking for their directory: go-test-r-a-b, go-vet-r-a-b"); dropped != (i == 15) {
			t.Errorf("m%02d: %q", i, st.Note)
		}
	}
	if st := k.status(); len(st.Checks)+len(st.NotRun) != 32 || slices.Contains(st.NotRun, "go-test-r-a-b") {
		t.Errorf("%d checks", len(st.Checks)+len(st.NotRun))
	}
	if st := k.statusOf("r/a/b"); !strings.Contains(st.Note, taken) {
		t.Errorf("after the drop: %q", st.Note)
	}
	if st := k.statusOf("r/a-b"); entries(st) != "go-test-r-a-b go-vet-r-a-b" {
		t.Errorf("found again: %q, %q", entries(st), st.Note)
	}
}

// A claim made before its check is found names no directory, so it asks; the call
// made on it runs the check of that name, or nothing.
func TestAClaimMadeBeforeTheFindStillAsks(t *testing.T) {
	k := newFound(t, files(t, map[string]string{"app/go.mod": gomod, "app/m.go": "package m\n"}, "app"), "go")
	const args = `{"name":"go-test-app"}`
	if got := k.claims("check", args); !slices.Equal(got, []string{"check:run:go-test-app", "check:found:?:go-test-app"}) {
		t.Errorf("claims %v", got)
	}
	if got := k.claims("check", `{"name":"a\nb"}`); got[1] != "check:found:?:a b" {
		t.Errorf("claims %v", got)
	}
	if text, isErr := k.call("check", args, false); !isErr || !strings.Contains(text, "no check named") {
		t.Errorf("before the find: %q, %v", text, isErr)
	}
	k.statusOf("app")
	if rep := k.report("go-test-app"); rep.Check != "go-test-app" || treePaths(rep) != "app" {
		t.Errorf("after it: %s in %q", rep.Check, treePaths(rep))
	}
}

// The person's own check in a directory does not hide its project.
func TestTheirOwnCheckDoesNotHideAProject(t *testing.T) {
	dir := files(t, map[string]string{"go.mod": gomod}, ".")
	k := newEngineKit(t, dir, map[string]check.Check{"unit": {Plan: run(sh("true"))}}, check.InPlaceOptions{Find: []string{"go"}})
	if st := k.statusOf("."); entries(st) != "go-test go-vet unit" {
		t.Errorf("%q, note %q", entries(st), st.Note)
	}
}

// What was derived at the start is not found again, also where its name was made
// apart from another's.
func TestAProjectListedAtTheStartIsNotFoundAgain(t *testing.T) {
	dir := files(t, map[string]string{"a-b/go.mod": gomod, "a-b/m.go": "package m\n", "a/b/go.mod": gomod, "a/b/m.go": "package m\n", "a-b/sub/f": "", "a/b/sub/f": ""}, ".")
	derived, _, err := check.DiscoverEcosystem(context.Background(), os.DirFS(dir), check.EcosystemOptions{Enabled: []string{"go"}})
	if err != nil || len(derived) != 4 {
		t.Fatalf("derived %d, %v", len(derived), err)
	}
	k := newEngineKit(t, dir, nil, check.InPlaceOptions{Derived: derived, Find: []string{"go"}})
	all := entries(k.status())
	for _, d := range []string{"a-b/sub", "a/b/sub"} {
		st := k.statusOf(d)
		if len(st.Checks) != 2 || st.Note != fmt.Sprintf("the project is in %q; ", strings.TrimSuffix(d, "/sub"))+alone {
			t.Errorf("%s: %q, note %q", d, entries(st), st.Note)
		}
		if got := k.claims("check", `{"name":"`+st.Checks[0].Check+`"}`); got[1] != "check:derived:go" {
			t.Errorf("%s: claims %v", d, got)
		}
	}
	if got := entries(k.status()); got != all {
		t.Errorf("after: %q, before %q", got, all)
	}
}

func TestTwoFindsAtOnce(t *testing.T) {
	k := newFound(t, files(t, map[string]string{"a/go.mod": gomod, "b/go.mod": gomod}, "a", "b"), "go")
	var wg sync.WaitGroup
	for _, d := range []string{"a", "a", "b", "b"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if text, isErr := k.call("check_status", `{"dir":"`+d+`"}`, false); isErr || !strings.Contains(text, "go-test-"+d) {
				t.Errorf("%s: %s", d, text)
			}
		}()
	}
	wg.Wait()
	if st := k.status(); entries(st) != "go-test-a go-test-b go-vet-a go-vet-b" {
		t.Errorf("after both: %q", entries(st))
	}
}
