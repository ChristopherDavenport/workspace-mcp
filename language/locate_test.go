package language

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agenttool"
	workspace "github.com/ChristopherDavenport/agentworkspace"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/connect"
	"github.com/ChristopherDavenport/workspace-mcp/offer"
	"github.com/ChristopherDavenport/workspace-mcp/tools"
	"github.com/ChristopherDavenport/workspace-mcp/toolset"
)

func writeIn(t *testing.T, dir, name, content string) {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// module writes a Go module at at under dir.
func module(t *testing.T, dir, at string) {
	t.Helper()
	writeIn(t, dir, at+"/go.mod", "module m\n")
	writeIn(t, dir, at+"/m.go", "package m\nfunc M() {}\nvar x = M()\n")
}

func hoverOf(at string) string { return `{"file":"` + at + `/m.go","line":2,"symbol":"M"}` }

// folder is a directory that is no repository, holding as many modules as
// discovery lists, the least deep and first by name, and two repositories it
// then leaves out: a, with many modules, and b.
func folder(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for i := range 16 {
		module(t, dir, fmt.Sprintf("a%02d", i))
		module(t, dir, fmt.Sprintf("a/m%02d", i))
	}
	module(t, dir, "b")
	initRepo(t, filepath.Join(dir, "a"))
	initRepo(t, filepath.Join(dir, "b"))
	return dir
}

func TestAProjectTheCapLeftOutIsAddedByItsClaim(t *testing.T) {
	k := newKitAt(t, folder(t), discovering)
	if st := k.must("language_server", status); strings.Contains(st, "go dir=b ") || !strings.Contains(st, "more projects were found than are listed") {
		t.Fatalf("status at the start: %s", st)
	}
	got, run := k.claim("hover", hoverOf("b"))
	if !strings.Contains(got, "language_server:start:go:b") {
		t.Fatalf("claim: %s", got)
	}
	if st := k.must("language_server", status); !hasLine(st, "go dir=b state=off starts=0") || !strings.Contains(st, "; added when a file in it was asked about") {
		t.Errorf("status after the claim: %s", st)
	}
	if text := k.must("hover", run); !strings.Contains(text, "started during this call: go b (start 1)") {
		t.Errorf("the call: %q", text)
	}
}

func TestAPlainClientAddsAProjectAsItsCallRuns(t *testing.T) {
	k := newKitAt(t, folder(t), discovering)
	if text := k.must("hover", hoverOf("b")); !strings.Contains(text, "started during this call: go b (start 1)") {
		t.Errorf("the call: %q", text)
	}
	// An answer that was not given lists 12 servers, not the 17.
	writeIn(t, k.dir, "plain/m.go", "package m\n")
	text := k.must("hover", `{"file":"plain/m.go","line":1,"column":1}`)
	for _, want := range []string{"no language server covers plain/m.go", "language servers: 17, the first 12"} {
		if !strings.Contains(text, want) {
			t.Errorf("an uncovered file: no %q in %q", want, text)
		}
	}
	if n := strings.Count(text, " state="); n != 12 {
		t.Errorf("%d servers listed: %q", n, text)
	}
}

// A project that appears after the manager is made is found only by name.
func TestOnlyAProjectOfARepositoryThatDoesNotIgnoreItIsAdded(t *testing.T) {
	k := newKitFiles(t, map[string]string{"main/keep": "", ".gitignore": "out/\n"}, discovering)
	if err := os.RemoveAll(filepath.Join(k.dir, ".git")); err != nil {
		t.Fatal(err)
	}
	k.must("language_server", status)
	repo := filepath.Join(k.dir, "main")
	writeIn(t, repo, ".gitignore", "out/\n")
	initRepo(t, repo)
	git(t, repo, "worktree", "add", "-q", "-b", "wt", "../.worktrees/wt")
	for _, at := range []string{".worktrees/wt", "main/out", "main/junk", "fake", "gitfile", "plain", "main/.hidden"} {
		module(t, k.dir, at)
	}
	for _, d := range []string{"fake/.git", "main/junk/.git"} {
		if err := os.MkdirAll(filepath.Join(k.dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeIn(t, k.dir, "gitfile/.git", "gitdir: /nonexistent\n")
	for _, at := range []string{"main/out", "main/junk", "fake", "gitfile", "plain", "main/.hidden"} {
		if got, _ := k.claim("hover", hoverOf(at)); strings.Contains(got, "language_server:start:") {
			t.Errorf("%s: claim %s", at, got)
		}
	}
	// Another ecosystem's file is not looked for.
	writeIn(t, k.dir, "main/rs/Cargo.toml", "[package]\nname = \"r\"\n")
	writeIn(t, k.dir, "main/rs/lib.rs", "")
	k.claim("hover", `{"file":"main/rs/lib.rs","line":1,"column":1}`)
	if st := k.must("language_server", status); !strings.Contains(st, "no language server is configured") {
		t.Errorf("added: %s", st)
	}
	if got, _ := k.claim("hover", hoverOf(".worktrees/wt")); !strings.Contains(got, "language_server:start:go:.worktrees/wt") {
		t.Errorf("a worktree: claim %s", got)
	}
}

// session is another session of the same server's provider.
func (k *kit) session() *kit {
	k.t.Helper()
	ws, err := workspace.NewLocal(k.dir, tools.DefaultEnv(nil))
	if err != nil {
		k.t.Fatal(err)
	}
	k.t.Cleanup(func() { ws.Close() })
	srv, err := offer.NewServer(offer.ServeOptions{Name: "t", Version: "1", Processes: true}, toolset.Env{Workspace: ws, Files: tools.NewFiles(ws)}, k.prov.Builder())
	if err != nil {
		k.t.Fatal(err)
	}
	k.t.Cleanup(func() { srv.Close() })
	st, ct := sdk.NewInMemoryTransports()
	if _, err := srv.Connect(context.Background(), st, nil); err != nil {
		k.t.Fatal(err)
	}
	r, err := connect.Connect(context.Background(), ct, connect.ConnectOptions{Name: "c", Version: "1"})
	if err != nil {
		k.t.Fatal(err)
	}
	k.t.Cleanup(func() { r.Close() })
	return &kit{t: k.t, dir: k.dir, prov: k.prov, r: r}
}

func TestAProjectAddedByADeniedClaimIsStartedOnlyByAnother(t *testing.T) {
	k := newKitAt(t, folder(t), discovering)
	other := k.session()
	k.claim("hover", hoverOf("b")) // denied: the call never runs
	// The same session's call with no stamp starts nothing.
	res, err := k.r.Call(k.bounded(), connect.Call{Tool: "hover", Call: agenttool.Call{ID: "x", Args: json.RawMessage(hoverOf("b"))}})
	if text := tools.Text(res); err != nil || !strings.Contains(text, unstamped) {
		t.Errorf("no stamp: %q, %v", text, err)
	}
	// Another agent's call is asked about as any other.
	got, run := other.claim("hover", hoverOf("b"))
	if !strings.Contains(got, "language_server:start:go:b") {
		t.Fatalf("the other's claim: %s", got)
	}
	if text := other.must("hover", run); !strings.Contains(text, "started during this call: go b (start 1)") {
		t.Errorf("the other's call: %q", text)
	}
}

// A directory names its project as a file in it does, one discovery left out too, and
// starts the servers of that project alone.
func TestADirectoryNamesItsProject(t *testing.T) {
	dir := folder(t)
	writeIn(t, dir, "b/cmd/x/x.go", "package main\nfunc Other() {}\n")
	writeIn(t, dir, "b/docs/a.txt", "x")
	writeIn(t, dir, "deep/go.mod", "module deep\n")
	writeIn(t, dir, "deep/pkg/p/p.go", "package p\nfunc P() {}\n") // no file beside its go.mod
	writeIn(t, dir, "deep/aside/go.mod", "module aside\n")
	writeIn(t, dir, "deep/aside/a.go", "package aside\n")
	initRepo(t, filepath.Join(dir, "deep"))
	for _, tc := range []struct{ in, symbol, project string }{
		{"b", "M", "b"}, {"b/cmd/x", "Other", "b"}, {"deep", "P", "deep"}, {"deep/pkg", "P", "deep"},
	} {
		k := newKitAt(t, dir, discovering)
		args := `{"file":"` + tc.in + `","symbol":"` + tc.symbol + `"}`
		got, run := k.claim("definition", args)
		if !strings.HasSuffix(got, " language_server:start:go:"+tc.project) || strings.Count(got, "language_server:start:") != 1 {
			t.Errorf("claim in %s: %s", tc.in, got)
		}
		if text := k.must("definition", run); !strings.Contains(text, "started during this call: go "+tc.project+" (start 1)") || !strings.Contains(text, "func "+tc.symbol) {
			t.Errorf("definition in %s: %q", tc.in, text)
		}
		// A directory of the project with no code in it is the project's too.
		if got, _ := k.claim("definition", `{"file":"b/docs","symbol":"M"}`); tc.in == "b/cmd/x" && strings.Contains(got, "language_server:start:") {
			t.Errorf("claim in b/docs with b's server running: %s", got)
		}
	}
	// One above the projects names none.
	k := newKitAt(t, dir, discovering)
	if got, _ := k.claim("definition", `{"file":"a","symbol":"M"}`); strings.Contains(got, "language_server:start:") {
		t.Errorf("claim in a directory of many modules: %s", got)
	}
}

// A stop ends the servers its claim named, and no other added since; and one
// action's stamp is not another's.
func TestAStopIsOfWhatItWasAskedAbout(t *testing.T) {
	k := newKitAt(t, folder(t), discovering)
	_, stop := k.claim("language_server", `{"action":"stop"}`)
	k.claimed("b")
	if text, isErr := k.do("language_server", stop); !isErr || !strings.Contains(text, "a server this call was not asked about; call again") {
		t.Errorf("a stop of one added since its claim: %q", text)
	}
	if text, isErr := k.do("language_server", `{"action":"stop"}`); !isErr {
		t.Errorf("a stop with no stamp in a session that claims: %q", text)
	}
	if text, isErr := k.do("language_server", with(t, stop, "action", "start")); !isErr {
		t.Errorf("a start with a stop's stamp: %q", text)
	}
	if st := k.must("language_server", status); !hasLine(st, "go dir=b state=ready") {
		t.Errorf("status: %s", st)
	}
	if text := k.decided("language_server", `{"action":"stop"}`); !hasLine(text, "go dir=b state=off") {
		t.Errorf("a stop as it was asked: %q", text)
	}
}

func TestRescanKeepsTheAddedServers(t *testing.T) {
	k := newKitFiles(t, map[string]string{"a/go.mod": "module a\n"}, discovering)
	k.must("language_server", status)
	module(t, k.dir, "late")
	k.must("hover", hoverOf("late"))
	// Discovery now finds the added one too: no change, though it runs.
	if text := k.must("language_server", `{"action":"rescan"}`); !strings.HasPrefix(text, "no change: ") {
		t.Errorf("rescan: %q", text)
	}
	k.must("language_server", `{"action":"stop"}`)
	// One discovery does not list, and one it now does.
	git(t, k.dir, "worktree", "add", "-q", "-b", "wt", ".worktrees/wt")
	module(t, k.dir, ".worktrees/wt/w")
	k.must("hover", hoverOf(".worktrees/wt/w"))
	k.must("language_server", `{"action":"stop"}`)
	// A second worktree, added and then deleted.
	git(t, k.dir, "worktree", "add", "-q", "-b", "gone", ".worktrees/gone")
	module(t, k.dir, ".worktrees/gone/w")
	k.must("hover", hoverOf(".worktrees/gone/w"))
	k.must("language_server", `{"action":"stop"}`)
	git(t, k.dir, "worktree", "remove", "--force", ".worktrees/gone")
	module(t, k.dir, "new")
	text := k.must("language_server", `{"action":"rescan"}`)
	if !hasLine(text, "added: go dir=new") || strings.Count(text, "removed:") != 1 || !hasLine(text, "removed: go dir=.worktrees/gone/w") ||
		hasLine(text, "go dir=.worktrees/gone/w state=") || !hasLine(text, "go dir=.worktrees/wt/w state=off starts=0") {
		t.Errorf("rescan: %q", text)
	}
	if !strings.Contains(text, "command: ") || !strings.Contains(text, "; added when a file in it was asked about") {
		t.Errorf("the carried one is not marked: %q", text)
	}
	// A worktree deleted when nothing else changed. While its server runs it
	// stays and is said to be gone.
	k.must("hover", hoverOf(".worktrees/wt/w"))
	git(t, k.dir, "worktree", "remove", "--force", ".worktrees/wt")
	text = k.must("language_server", `{"action":"rescan"}`)
	if !strings.Contains(text, "the directory .worktrees/wt/w of a running go server is gone") || strings.Contains(text, "removed:") || !hasLine(text, "go dir=.worktrees/wt/w state=ready") {
		t.Errorf("rescan with its server running: %q", text)
	}
	k.must("language_server", `{"action":"stop"}`)
	text = k.must("language_server", `{"action":"rescan"}`)
	if !hasLine(text, "removed: go dir=.worktrees/wt/w") || strings.Contains(text, "added:") || hasLine(text, "go dir=.worktrees/wt/w state=") || strings.Contains(text, "is gone") {
		t.Errorf("rescan after a stop: %q", text)
	}
}

// claimed checks that the claim of a hover on a file of at names the start of at
// and no other.
func (k *kit) claimed(at string) {
	k.t.Helper()
	got, run := k.claim("hover", hoverOf(at))
	if !strings.HasSuffix(got, " language_server:start:go:"+at) || strings.Count(got, "language_server:start:") != 1 {
		k.t.Fatalf("claim of %s: %s", at, got)
	}
	if text := k.must("hover", run); !strings.Contains(text, "started during this call: go "+at+" (start 1)") {
		k.t.Errorf("the call in %s: %q", at, text)
	}
}

// A project at the root covers every file below it: a worktree, and a module
// discovery did not reach, are served on their own all the same.
func TestAProjectDeeperThanTheOneThatCoversAFileIsAdded(t *testing.T) {
	const deep = "a/b/c/d/e/f/g/h/i/j/k/l/m" // below discovery's depth
	files := map[string]string{"go.mod": "module r\n", "m.go": "package r\n", deep + "/go.mod": "module deep\n",
		deep + "/m.go": "package m\nfunc M() {}\n"}
	for _, claims := range []bool{true, false} {
		k := newKitFiles(t, files, discovering)
		if st := k.must("language_server", status); !hasLine(st, "go dir=. ") || strings.Contains(st, "a/b/c") {
			t.Fatalf("status at the start: %s", st)
		}
		git(t, k.dir, "worktree", "add", "-q", "-b", "wt", ".worktrees/wt")
		writeIn(t, k.dir, ".worktrees/wt/m.go", "package r\nfunc M() {}\n")
		for _, at := range []string{".worktrees/wt", deep} {
			if claims {
				k.claimed(at)
			} else if text := k.must("hover", hoverOf(at)); !strings.Contains(text, "started during this call: go "+at+" (start 1)") {
				t.Errorf("a plain call in %s: %q", at, text)
			}
		}
	}
}

// counted counts the commands run in it.
type counted struct {
	*workspace.Local
	n *atomic.Int32
}

func (c counted) Exec(ctx context.Context, cmd workspace.Command) (*workspace.Output, error) {
	c.n.Add(1)
	return c.Local.Exec(ctx, cmd)
}

func TestAFileOfAKnownProjectAddsNothingAndRunsNoGit(t *testing.T) {
	dir := t.TempDir()
	for name, text := range map[string]string{
		"go.mod": "module r\n", "pkg/m.go": "package pkg\n",
		"Cargo.toml":        "[workspace]\nmembers = [\"member\"]\n",
		"member/Cargo.toml": "[package]\nname = \"m\"\n", "member/src/lib.rs": "",
		"go.work": "go 1.21\nuse (\n\t.\n\t./sub\n)\n", "sub/go.mod": "module sub\n", "sub/m.go": "package sub\n",
	} {
		writeIn(t, dir, name, text)
	}
	initRepo(t, filepath.Join(dir, "sub")) // a repository of its own, which the go.work lists
	initRepo(t, dir)
	prov, err := New(Options{Enabled: []string{"go", "rust"}})
	if err != nil {
		t.Fatal(err)
	}
	defer prov.Close()
	local, err := workspace.NewLocal(dir, tools.DefaultEnv(nil))
	if err != nil {
		t.Fatal(err)
	}
	defer local.Close()
	ws := counted{local, new(atomic.Int32)}
	m, err := prov.manager(context.Background(), ws)
	if err != nil {
		t.Fatal(err)
	}
	tk := &toolkit{p: prov, files: tools.NewFiles(ws), ws: ws}
	before := len(m.Pairs())
	for _, file := range []string{"pkg/m.go", "member/src/lib.rs", "sub/m.go"} {
		tk.locate(context.Background(), m, file)
		if best, ok := m.PairFor(file); !ok || best.Dir != "" {
			t.Errorf("%s is served by %q, %v", file, best.Dir, ok)
		}
	}
	if len(m.Pairs()) != before || ws.n.Load() != 0 {
		t.Errorf("%d pairs, %d commands", len(m.Pairs()), ws.n.Load())
	}
}

func TestAnAnswerSaysWhyAWithheldRepositoryHasNoServer(t *testing.T) {
	const why = "no language server is added for lfs: the repository's configuration would run a program or move its work tree"
	for _, root := range []bool{true, false} {
		dir := t.TempDir()
		if root {
			module(t, dir, ".")
			initRepo(t, dir)
		}
		module(t, dir, "lfs")
		initRepo(t, filepath.Join(dir, "lfs"))
		git(t, filepath.Join(dir, "lfs"), "config", "filter.lfs.clean", "git-lfs clean -- %f")
		k := newKitAt(t, dir, discovering)
		// Discovery lists what it finds; only a project found later is asked of git.
		if err := os.Rename(filepath.Join(dir, "lfs/go.mod"), filepath.Join(dir, "lfs/later")); err != nil {
			t.Fatal(err)
		}
		k.must("language_server", status)
		if err := os.Rename(filepath.Join(dir, "lfs/later"), filepath.Join(dir, "lfs/go.mod")); err != nil {
			t.Fatal(err)
		}
		// A plain client's call, then a claimed one.
		for _, claims := range []bool{false, true} {
			run := hoverOf("lfs")
			if claims {
				_, run = k.claim("hover", run)
			}
			if text := k.must("hover", run); !strings.Contains(text, why) || root == strings.Contains(text, "no language server covers") {
				t.Errorf("root project %v, claims %v: %q", root, claims, text)
			}
		}
	}
}

func TestGitIsAskedOnceAboutAProjectItWouldNotHave(t *testing.T) {
	dir := t.TempDir()
	writeIn(t, dir, ".gitignore", "out/\n")
	initRepo(t, dir)
	const deep = "out/b/c/d/e/f/g/h/i/j/k/l/m" // below discovery's depth, so a rescan does not list it
	prov, err := New(Options{Enabled: []string{"go"}})
	if err != nil {
		t.Fatal(err)
	}
	defer prov.Close()
	local, err := workspace.NewLocal(dir, tools.DefaultEnv(nil))
	if err != nil {
		t.Fatal(err)
	}
	defer local.Close()
	ws := counted{local, new(atomic.Int32)}
	m, err := prov.manager(context.Background(), ws)
	if err != nil {
		t.Fatal(err)
	}
	module(t, dir, deep)
	tk := &toolkit{p: prov, files: tools.NewFiles(ws), ws: ws}
	ask := func() int32 {
		before := ws.n.Load()
		tk.locate(context.Background(), m, deep+"/m.go")
		return ws.n.Load() - before
	}
	if first, again := ask(), ask(); first == 0 || again != 0 {
		t.Errorf("%d commands, then %d", first, again)
	}
	if _, _, _, err := prov.rescan(context.Background(), ws); err != nil {
		t.Fatal(err)
	}
	// Forgotten: asked again, of whatever manager there is now.
	if m, err = prov.manager(context.Background(), ws); err != nil || ask() == 0 {
		t.Errorf("not asked after a rescan: %v", err)
	}
}

func TestAProjectWhoseDirectoryWouldNotReadAsNamedIsNotAdded(t *testing.T) {
	k := newKitFiles(t, map[string]string{"keep": ""}, discovering)
	k.must("language_server", status)
	for _, at := range []string{"a\nallow this", "two  spaces"} {
		module(t, k.dir, at)
		b, _ := json.Marshal(at + "/m.go")
		if got, _ := k.claim("hover", `{"file":`+string(b)+`,"line":2,"symbol":"M"}`); strings.Contains(got, "language_server:start:") {
			t.Errorf("%q: claim %q", at, got)
		}
	}
	if st := k.must("language_server", status); !strings.Contains(st, "no language server is configured") {
		t.Errorf("added: %s", st)
	}
}

// stuck is a workspace whose commands end only with their context.
type stuck struct{ *workspace.Local }

func (s stuck) Exec(ctx context.Context, _ workspace.Command) (*workspace.Output, error) {
	<-ctx.Done()
	return nil, errors.Join(errors.New("stuck"), ctx.Err())
}

func TestTheSearchForAProjectIsBounded(t *testing.T) {
	dir := t.TempDir()
	prov, err := New(Options{Enabled: []string{"go"}, locateWithin: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer prov.Close()
	local, err := workspace.NewLocal(dir, tools.DefaultEnv(nil))
	if err != nil {
		t.Fatal(err)
	}
	defer local.Close()
	ws := stuck{local}
	m, err := prov.manager(context.Background(), ws)
	if err != nil {
		t.Fatal(err)
	}
	module(t, dir, "b")
	initRepo(t, filepath.Join(dir, "b"))
	tk := &toolkit{p: prov, files: tools.NewFiles(ws), ws: ws}
	start := time.Now()
	tk.locate(context.Background(), m, "b/m.go")
	if took := time.Since(start); len(m.Pairs()) != 0 || took > 5*time.Second {
		t.Errorf("added %v after %s", m.Pairs(), took)
	}
	// It is added where git answers, with the time a loaded machine may need.
	prov.o.locateWithin = 0
	tk = &toolkit{p: prov, files: tools.NewFiles(local), ws: local}
	tk.locate(context.Background(), m, "b/m.go")
	if len(m.Pairs()) != 1 {
		t.Errorf("with a git that answers: %v", m.Pairs())
	}
}
