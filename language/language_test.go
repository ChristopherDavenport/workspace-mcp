package language

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agentecosystem/lsp"
	"github.com/ChristopherDavenport/agenttool"
	workspace "github.com/ChristopherDavenport/agentworkspace"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/connect"
	"github.com/ChristopherDavenport/workspace-mcp/offer"
	"github.com/ChristopherDavenport/workspace-mcp/tools"
	"github.com/ChristopherDavenport/workspace-mcp/toolset"
)

const aGo = "package a\nfunc Hello() string { return \"\" }\nvar x = Hello()\n"

// fakePairs are a go pair and a rust pair, both the scripted server.
func fakePairs(workspace.Workspace, []string) []lsp.Pair {
	self, _ := os.Executable()
	return []lsp.Pair{
		{Ecosystem: "go", Command: []string{self, fakeFlag}, Globs: []string{"**/*.go"}, LanguageID: "go"},
		{Ecosystem: "rust", Command: []string{self, fakeFlag}, Globs: []string{"**/*.rs"}, LanguageID: "rust"},
	}
}

// kit is a served workspace with the standard and the language sets, and a
// client.
type kit struct {
	t    *testing.T
	dir  string
	prov *Provider
	env  toolset.Env
	r    *connect.Remote
}

func newKit(t *testing.T, edit func(*Options)) *kit {
	t.Helper()
	return newKitFiles(t, map[string]string{"a.go": aGo}, edit)
}

// discovering makes a kit find its pairs by discovery, every Go server the scripted one.
func discovering(o *Options) {
	self, _ := os.Executable()
	o.pairs = nil
	o.overrides = map[string][]string{"go": {self, fakeFlag}}
}

// newKitFiles is newKit over a repository holding files.
func newKitFiles(t *testing.T, content map[string]string, edit func(*Options)) *kit {
	t.Helper()
	dir := t.TempDir()
	for name, text := range content {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// The servers are told of what changed through git, so the place is a repository.
	initRepo(t, dir)
	return newKitAt(t, dir, edit)
}

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func initRepo(t *testing.T, dir string) {
	t.Helper()
	git(t, dir, "init", "-q")
	git(t, dir, "add", ".")
	git(t, dir, "commit", "-q", "--allow-empty", "-m", "init")
}

// newKitAt is a kit that serves dir as it is.
func newKitAt(t *testing.T, dir string, edit func(*Options)) *kit {
	t.Helper()
	ws, err := workspace.NewLocal(dir, tools.DefaultEnv(nil))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ws.Close() })
	o := Options{Enabled: []string{"go"}, pairs: fakePairs}
	o.LSP = lsp.Options{SettleTimeout: 300 * time.Millisecond}
	if edit != nil {
		edit(&o)
	}
	prov, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { prov.Close() })
	files := tools.NewFiles(ws)
	sets := []toolset.Builder{toolset.Standard()}
	if prov.Offered(ws) {
		sets = append(sets, prov.Builder())
	}
	srv, err := offer.NewServer(offer.ServeOptions{Name: "t", Version: "1", Processes: true}, toolset.Env{Workspace: ws, Files: files}, sets...)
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
	return &kit{t: t, dir: dir, prov: prov, r: r, env: toolset.Env{Workspace: ws, Files: files}}
}

func (k *kit) bounded() context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	k.t.Cleanup(cancel)
	return ctx
}

// do calls a tool and gives its text and whether it was an error.
func (k *kit) do(tool, args string) (string, bool) {
	k.t.Helper()
	res, err := k.r.Call(k.bounded(), connect.Call{Tool: tool, Call: agenttool.Call{ID: tool, Args: json.RawMessage(args)}})
	if err != nil {
		return err.Error(), true
	}
	return tools.Text(res), false
}

func (k *kit) must(tool, args string) string {
	k.t.Helper()
	text, isErr := k.do(tool, args)
	if isErr {
		k.t.Fatalf("%s %s: %s", tool, args, text)
	}
	return text
}

func (k *kit) write(name, content string) {
	k.t.Helper()
	if err := os.MkdirAll(filepath.Dir(filepath.Join(k.dir, name)), 0o755); err != nil {
		k.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(k.dir, name), []byte(content), 0o644); err != nil {
		k.t.Fatal(err)
	}
}

func hasLine(text, want string) bool {
	for _, l := range strings.Split(text, "\n") {
		if strings.Contains(l, want) {
			return true
		}
	}
	return false
}

func TestTheSetIsAbsentUnlessEnabled(t *testing.T) {
	k := newKit(t, func(o *Options) { o.Enabled = nil })
	for _, s := range k.r.Sets() {
		if s.ID == ID {
			t.Errorf("the language set is offered with nothing enabled: %v", k.r.Sets())
		}
	}
	if _, isErr := k.do("definition", `{"file":"a.go","line":2,"symbol":"Hello"}`); !isErr {
		t.Error("a language tool answered with nothing enabled")
	}
	// Enabled: the set is there with its seven tools, in order.
	k = newKit(t, nil)
	var names []string
	tl, err := k.r.Tools(k.bounded())
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range tl {
		if strings.HasPrefix(x.Set, ID) || x.Set == ID {
			names = append(names, x.Name())
		}
	}
	want := "language_server definition references hover symbols rename diagnostics"
	if strings.Join(names, " ") != want {
		t.Errorf("language tools = %v; want %s", names, want)
	}
}

func TestTheSetIsNotOfferedOverAWorkspaceThatCannotStartAProcess(t *testing.T) {
	prov, err := New(Options{Enabled: []string{"go"}})
	if err != nil {
		t.Fatal(err)
	}
	defer prov.Close()
	if prov.Offered(noStart{}) {
		t.Error("offered over a workspace that is not a Starter")
	}
	if _, err := prov.Builder()(toolset.Env{Workspace: noStart{}}); err == nil {
		t.Error("the builder made a set over a workspace that is not a Starter")
	}
	if _, err := New(Options{Enabled: []string{"cobol"}}); err == nil || !strings.Contains(err.Error(), "cobol") {
		t.Errorf("an ecosystem with no shipped server gave %v", err)
	}
}

// noStart is a workspace that is not a Starter.
type noStart struct{ workspace.Workspace }

func TestResolve(t *testing.T) {
	all, err := Resolve([]string{"all"})
	if err != nil || len(all) != len(lsp.Shipped()) {
		t.Errorf("all = %v, %v", all, err)
	}
	got, err := Resolve([]string{"go", " rust", "go", ""})
	if err != nil || strings.Join(got, ",") != "go,rust" {
		t.Errorf("got %v, %v", got, err)
	}
	if none, err := Resolve(nil); err != nil || len(none) != 0 {
		t.Errorf("none = %v, %v", none, err)
	}
}

func TestTheFirstQueryStartsTheServerAndStatusShowsIt(t *testing.T) {
	k := newKit(t, nil)
	text := k.must("language_server", `{"action":"status"}`)
	if !hasLine(text, "go dir=. state=off starts=0") || !hasLine(text, "rust dir=. state=off starts=0") {
		t.Errorf("status before: %s", text)
	}
	text = k.must("definition", `{"file":"a.go","line":3,"symbol":"Hello"}`)
	if text != "started during this call: go . (start 1)\na.go:2:6: func Hello() string { return \"\" }" {
		t.Errorf("definition: %q", text)
	}
	text = k.must("language_server", `{"action":"status"}`)
	if !hasLine(text, "go dir=. state=ready starts=1") || !hasLine(text, "rust dir=. state=off starts=0") {
		t.Errorf("status after: %s", text)
	}
}

func TestKilledServerFailsAndOnlyStartRestartsIt(t *testing.T) {
	k := newKit(t, nil)
	k.write("die.go", "package a\nvar DIE = 1\n")
	text := k.must("definition", `{"file":"die.go","line":2,"column":5}`)
	if !hasLine(text, "not answered: ") || !strings.Contains(text, "language_server (action start)") || strings.Contains(text, "with Start;") {
		t.Errorf("the query that finds it dead: %q", text)
	}
	// The next query says failed and names the tool that starts it.
	text = k.must("hover", `{"file":"a.go","line":2,"symbol":"Hello"}`)
	if !strings.HasPrefix(text, "not answered: ") || !strings.Contains(text, "failed") || !strings.Contains(text, "language_server (action start)") {
		t.Errorf("a query of a failed server: %q", text)
	}
	if st := k.must("language_server", `{"action":"status"}`); !hasLine(st, "go dir=. state=failed starts=1") {
		t.Errorf("status of a failed server: %s", st)
	}
	// Start works again.
	text = k.must("language_server", `{"action":"start","ecosystem":"go"}`)
	if !hasLine(text, "go dir=. state=ready starts=2") {
		t.Errorf("start: %s", text)
	}
	if text := k.must("hover", `{"file":"a.go","line":2,"symbol":"Hello"}`); !strings.Contains(text, "func Hello() string") {
		t.Errorf("hover after a start: %q", text)
	}
}

func TestStopLeavesItOffAndTheNextQueryStartsItAgain(t *testing.T) {
	k := newKit(t, nil)
	k.must("hover", `{"file":"a.go","line":2,"symbol":"Hello"}`)
	if text := k.must("language_server", `{"action":"stop","ecosystem":"go"}`); !hasLine(text, "go dir=. state=off starts=1") {
		t.Errorf("stop: %s", text)
	}
	k.must("hover", `{"file":"a.go","line":2,"symbol":"Hello"}`)
	if text := k.must("language_server", `{"action":"status"}`); !hasLine(text, "go dir=. state=ready starts=2") {
		t.Errorf("after the next query: %s", text)
	}
	// stop with no name stops every server.
	text := k.must("language_server", `{"action":"stop"}`)
	if !hasLine(text, "go dir=. state=off") || !hasLine(text, "rust dir=. state=off") {
		t.Errorf("stop all: %s", text)
	}
}

func TestAFileNoPairCoversNamesThePairs(t *testing.T) {
	k := newKit(t, nil)
	k.write("notes.txt", "x\n")
	text := k.must("hover", `{"file":"notes.txt","line":1,"column":1}`)
	if !strings.HasPrefix(text, "not answered: no language server covers notes.txt") || !hasLine(text, "language servers:") || !hasLine(text, "go dir=. state=off") {
		t.Errorf("a file no pair covers: %q", text)
	}
}

func TestAStartThatIsNotAllowedNamesTheFlag(t *testing.T) {
	k := newKit(t, nil)
	k.write("lib.rs", "fn main() {}\n")
	text := k.must("hover", `{"file":"lib.rs","line":1,"column":1}`)
	if !strings.Contains(text, "not answered: ") || !strings.Contains(text, "--language-servers=rust") {
		t.Errorf("a query for a server that is not enabled: %q", text)
	}
	text = k.must("language_server", `{"action":"start","ecosystem":"rust"}`)
	if !strings.Contains(text, "--language-servers=rust") || !hasLine(text, "rust dir=. state=off starts=0") {
		t.Errorf("start of a server that is not enabled: %q", text)
	}
}

func TestACallersOwnPolicyDecidesEveryStart(t *testing.T) {
	var asked []string
	k := newKit(t, func(o *Options) {
		o.AllowStart = func(_ context.Context, p lsp.Pair) error {
			asked = append(asked, p.Ecosystem)
			return nil
		}
	})
	k.must("hover", `{"file":"a.go","line":2,"symbol":"Hello"}`)
	k.write("lib.rs", "fn main() {}\n")
	if text := k.must("hover", `{"file":"lib.rs","line":1,"column":1}`); strings.HasPrefix(text, "not answered") {
		t.Errorf("a policy that allows refused: %q", text)
	}
	if strings.Join(asked, ",") != "go,rust" {
		t.Errorf("the policy saw %v", asked)
	}
}

func TestEachToolsText(t *testing.T) {
	k := newKit(t, nil)
	k.must("hover", `{"file":"a.go","line":2,"symbol":"Hello"}`) // starts the server
	for _, tc := range []struct {
		name, tool, args string
		want             []string // lines, in order, as the text is
	}{
		{"definition", "definition", `{"file":"a.go","line":3,"symbol":"Hello"}`, []string{`a.go:2:6: func Hello() string { return "" }`}},
		{"references", "references", `{"file":"a.go","line":2,"symbol":"Hello","include_declaration":true}`, []string{`a.go:2:6: func Hello() string { return "" }  [in Hello]`, `a.go:3:9: var x = Hello()`}},
		{"hover", "hover", `{"file":"a.go","line":2,"column":6}`, []string{"hover text:", "  | func Hello() string", "  | Says hello."}},
		{"symbols of a file", "symbols", `{"file":"a.go"}`, []string{"a.go:2:6: function Hello"}},
		{"symbols by query", "symbols", `{"query":"World"}`, []string{"a.go:3:5: function World: var x = Hello()"}},
		{"rename", "rename", `{"file":"a.go","line":2,"symbol":"Hello","new_name":"Hi"}`, []string{
			"rename plan: 2 edits in 1 files; nothing was applied: apply each with the edit tool, last edit of a file first",
			`a.go:2:6-2:11: replace with "Hi"  (line now: func Hello() string { return "" })`,
			`a.go:3:9-3:14: replace with "Hi"  (line now: var x = Hello())`}},
		{"diagnostics of a clean file", "diagnostics", `{"file":"a.go"}`, []string{"no diagnostics"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := k.must(tc.tool, tc.args)
			if got != strings.Join(tc.want, "\n") {
				t.Errorf("%s gave\n%s\nwant\n%s", tc.tool, got, strings.Join(tc.want, "\n"))
			}
		})
	}
}

func TestRenameWritesNothing(t *testing.T) {
	k := newKit(t, nil)
	before, _ := os.ReadFile(filepath.Join(k.dir, "a.go"))
	k.must("rename", `{"file":"a.go","line":2,"symbol":"Hello","new_name":"Hi"}`)
	after, err := os.ReadFile(filepath.Join(k.dir, "a.go"))
	if err != nil || string(after) != string(before) || string(before) != aGo {
		t.Errorf("rename changed the file: %q -> %q (%v)", before, after, err)
	}
	if d := descOf(t, k, "rename"); !strings.Contains(d, "applies nothing") || !strings.Contains(d, "edit tool") {
		t.Errorf("the rename description: %s", d)
	}
}

func descOf(t *testing.T, k *kit, name string) string {
	t.Helper()
	tl, err := k.r.Tools(k.bounded())
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range tl {
		if x.Name() == name {
			b, _ := json.Marshal(x.Definition)
			var d struct {
				Description string `json:"description"`
			}
			_ = json.Unmarshal(b, &d)
			return d.Description
		}
	}
	t.Fatalf("no tool %s", name)
	return ""
}

func TestDiagnosticsReadAFileAndThePlace(t *testing.T) {
	k := newKit(t, nil)
	k.write("b.go", "package a\nBAD line\nok\n")
	text := k.must("diagnostics", `{"file":"b.go"}`)
	if text != "started during this call: go . (start 1)\nb.go:2:1: error: bad thing [fake E1]" {
		t.Errorf("diagnostics of a file: %q", text)
	}
	// With no file: the whole place, from the servers that are running.
	if text := k.must("diagnostics", `{}`); text != "b.go:2:1: error: bad thing [fake E1]" {
		t.Errorf("diagnostics of the place: %q", text)
	}
	k.must("write", `{"path":"b.go","content":"package a\nfine\n"}`)
	if text := k.must("diagnostics", `{"file":"b.go"}`); text != "no diagnostics" {
		t.Errorf("after the fix: %q", text)
	}
}

func TestAnUnsettledFileIsNamed(t *testing.T) {
	k := newKit(t, nil)
	k.write("slow.go", "package a\nSLOW\n")
	text := k.must("diagnostics", `{"file":"slow.go"}`)
	if !strings.Contains(text, "unsettled: slow.go") || !strings.HasSuffix(text, "no diagnostics") {
		t.Errorf("an unsettled file: %q", text)
	}
}

func TestACutListOfUnsettledFilesSaysHowManyMore(t *testing.T) {
	r := lsp.DiagnosticsResult{Meta: lsp.Meta{Answered: true}, Unsettled: []lsp.Unsettled{{File: "a.go"}, {File: "b.go"}}}
	const whole = "unsettled: a.go, b.go (the server"
	if text := strings.Join(diagnosticLines(r), "\n"); !strings.HasPrefix(text, whole) {
		t.Errorf("a whole list: %q", text)
	}
	r.UnsettledOmitted = 7
	if text := strings.Join(diagnosticLines(r), "\n"); !strings.HasPrefix(text, "unsettled: a.go, b.go, and 7 more not listed (the server") {
		t.Errorf("a cut list: %q", text)
	}
}

func TestPlaceDiagnosticsStartNoServer(t *testing.T) {
	k := newKit(t, nil)
	text := k.must("diagnostics", `{}`)
	if strings.Contains(text, "bad thing") {
		t.Errorf("diagnostics of the place: %q", text)
	}
	if st := k.must("language_server", `{"action":"status"}`); !hasLine(st, "go dir=. state=off starts=0") {
		t.Errorf("a place read started a server: %s", st)
	}
}

func TestNothingFoundSaysWhichServersLookedAtAPart(t *testing.T) {
	k := newKit(t, func(o *Options) { o.Enabled = []string{"go", "rust"} })
	k.must("diagnostics", `{"file":"a.go"}`)
	if text := k.must("diagnostics", `{}`); text != "no diagnostics" {
		t.Errorf("gopls alone, which judges every file: %q", text)
	}
	k.write("lib.rs", "fn main() {}\n")
	k.must("diagnostics", `{"file":"lib.rs"}`)
	if text := k.must("diagnostics", `{}`); !strings.HasPrefix(text, "note: for rust only the files that changed") || !strings.HasSuffix(text, "\nno diagnostics") {
		t.Errorf("with a server that judges what it is shown: %q", text)
	}
	if text := k.must("diagnostics", `{"file":"lib.rs"}`); text != "no diagnostics" {
		t.Errorf("a file named: %q", text)
	}
}

func TestArgumentsAreChecked(t *testing.T) {
	k := newKit(t, nil)
	for _, tc := range []struct{ tool, args, want string }{
		{"definition", `{"file":"a.go","line":2}`, "give symbol"},
		{"definition", `{}`, "give symbol"},
		{"references", `{"symbol":"Hello","line":2}`, "line needs file"},
		{"hover", `{"symbol":"()"}`, "is no name"},
		{"definition", `{"file":"a.go","line":2,"column":3,"symbol":"x"}`, "column or symbol"},
		{"definition", `{"file":"../x.go","line":2,"column":3}`, "outside"},
		{"definition", `{"file":"a.go","line":2,"column":3,"Symbol":"x"}`, "another case"},
		{"rename", `{"file":"a.go","line":2,"column":3}`, "new_name"},
		{"symbols", `{}`, "file or query"},
		{"symbols", `{"file":"a.go","query":"x"}`, "file or query"},
		{"language_server", `{"action":"restart"}`, "status, start, stop or rescan"},
		{"language_server", `{"action":"start","dir":"x"}`, "ecosystem"},
		{"language_server", `{"action":"start","ecosystem":"cobol"}`, "no language server"},
	} {
		if text, isErr := k.do(tc.tool, tc.args); !isErr || !strings.Contains(text, tc.want) {
			t.Errorf("%s %s gave %q, error %v; want an error holding %q", tc.tool, tc.args, text, isErr, tc.want)
		}
	}
	// A position the server cannot use is an answer, not an error.
	text := k.must("definition", `{"file":"a.go","line":99,"column":1}`)
	if !hasLine(text, "not answered: a.go has") || !strings.Contains(text, "99") {
		t.Errorf("a line past the end: %q", text)
	}
}

func TestResultsAreBounded(t *testing.T) {
	k := newKit(t, func(o *Options) { o.MaxResultBytes = 60 })
	k.must("language_server", `{"action":"start","ecosystem":"go"}`)
	text := k.must("references", `{"file":"a.go","line":2,"symbol":"Hello"}`)
	if len(text) > 120 || !strings.HasSuffix(text, "truncated: 1 more lines not shown") {
		t.Errorf("a bounded result: %q", text)
	}
	if got := capLines([]string{strings.Repeat("x", 50), strings.Repeat("y", 50), strings.Repeat("z", 50)}, 120); got != strings.Repeat("x", 50)+"\n"+strings.Repeat("y", 50)+"\ntruncated: 1 more lines not shown" {
		t.Errorf("capLines = %q", got)
	}
}

func TestTheClaimNamesTheFileAndTheStampIsChecked(t *testing.T) {
	k := newKit(t, nil)
	f, err := k.r.Facts(k.bounded(), connect.Call{Tool: "definition", Call: agenttool.Call{ID: "d", Args: json.RawMessage(`{"file":"a.go","line":2,"column":6}`)}})
	if err != nil || len(f.Calls) == 0 || !strings.Contains(string(f.Calls[0].Args), `"a.go"`) {
		t.Fatalf("facts: %+v, %v", f, err)
	}
	if f.Rewrite == nil || !strings.Contains(string(f.Rewrite), "stamp") {
		t.Errorf("the claim gave no stamp: %s", f.Rewrite)
	}
	// A stamp for another file is refused when the call runs.
	args := json.RawMessage(`{"file":"b.go","line":2,"column":6,"stamp":` + string(mustStamp(t, f.Rewrite)) + `}`)
	if _, err := k.r.Call(k.bounded(), connect.Call{Tool: "definition", Call: agenttool.Call{ID: "d", Args: args}}); err == nil {
		t.Error("a stamp of another file was accepted")
	}
	// The server tool claims the ecosystems it would start or stop.
	f, err = k.r.Facts(k.bounded(), connect.Call{Tool: "language_server", Call: agenttool.Call{ID: "s", Args: json.RawMessage(`{"action":"start","ecosystem":"go"}`)}})
	if err != nil || len(f.Calls) != 1 || f.Calls[0].Text != "language_server:start:go:." {
		t.Errorf("language_server facts: %+v, %v", f, err)
	}
	f, err = k.r.Facts(k.bounded(), connect.Call{Tool: "language_server", Call: agenttool.Call{ID: "s", Args: json.RawMessage(`{"action":"status"}`)}})
	if err != nil || len(f.Calls) != 1 || f.Calls[0].Text != "language_server:status" {
		t.Errorf("status facts: %+v, %v", f, err)
	}
}

func mustStamp(t *testing.T, args json.RawMessage) json.RawMessage {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal(args, &m); err != nil {
		t.Fatal(err)
	}
	return m["stamp"]
}

func TestNotesSayWhatAServerDoes(t *testing.T) {
	k := newKitFiles(t, map[string]string{"go.mod": "module m\n", "a.go": aGo, "go.work": "go 1.21\n// " + strings.Repeat("x", 70<<10) + "\n"},
		func(o *Options) { discovering(o); o.Enabled = []string{"go", "rust"} })
	ws, err := workspace.NewLocal(k.dir, tools.DefaultEnv(nil))
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	var all []string
	notes := k.prov.Notes(context.Background(), ws)
	for _, n := range notes {
		all = append(all, n.Text)
		if n.Source != workspace.SourceMade {
			t.Errorf("note %q is %s, not made", n.Text, n.Source)
		}
	}
	text := strings.Join(all, "\n")
	for _, want := range []string{"language server go in \".\":", "off until a query or language_server start asks for it", "language server discovery: ", "go.work", "runs the project's code", "nothing starts one but a query or language_server start", "by a symbol's name rather than grep", "ends with the errors not there at the last look"} {
		if !strings.Contains(text, want) {
			t.Errorf("the notes lack %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "language server rust in") {
		t.Errorf("a note for a pair discovery did not find:\n%s", text)
	}
	p := workspace.Place{Notes: notes}
	if err := p.Validate(); err != nil {
		t.Errorf("the notes are not a valid made statement: %v", err)
	}
	// Status says the same, a line each, and starts nothing.
	st := k.must("language_server", `{"action":"status"}`)
	if !hasLine(st, "language server discovery: ") || !hasLine(st, "go dir=. state=off starts=0") {
		t.Errorf("status: %s", st)
	}
	// No project at all is said.
	empty := newKitFiles(t, map[string]string{"x.txt": "x"}, func(o *Options) { discovering(o) })
	ews, _ := workspace.NewLocal(empty.dir, tools.DefaultEnv(nil))
	defer ews.Close()
	var en []string
	for _, n := range empty.prov.Notes(context.Background(), ews) {
		en = append(en, n.Text)
	}
	if !strings.Contains(strings.Join(en, "\n"), "no project of the enabled ecosystems (go) was found") {
		t.Errorf("an empty place: %v", en)
	}
}

func TestCloseEndsTheServers(t *testing.T) {
	k := newKit(t, nil)
	k.must("hover", `{"file":"a.go","line":2,"symbol":"Hello"}`)
	if err := k.prov.Close(); err != nil {
		t.Fatal(err)
	}
	if text, isErr := k.do("hover", `{"file":"a.go","line":2,"symbol":"Hello"}`); !isErr || !strings.Contains(text, "not available") {
		t.Errorf("a query after Close: %q, %v", text, isErr)
	}
}

// outsideBlocks are the lines of text that a model would read as the tool's own:
// those not in a block of server text.
func outsideBlocks(text string) []string {
	var out []string
	for _, l := range strings.Split(text, "\n") {
		if !strings.HasPrefix(l, blockPrefix) {
			out = append(out, l)
		}
	}
	return out
}

// noLineStartsWith fails when a line outside the blocks begins with any of words.
func noLineStartsWith(t *testing.T, text string, words ...string) {
	t.Helper()
	for _, l := range outsideBlocks(text) {
		for _, w := range words {
			if strings.HasPrefix(l, w) {
				t.Errorf("a line the tool did not write begins with %q: %q\nin: %s", w, l, text)
			}
		}
	}
}

func noControl(t *testing.T, text string) {
	t.Helper()
	for _, r := range text {
		if r != '\n' && r != '\t' && unwanted(r) {
			t.Errorf("a control or bidi character %U is in the result: %q", r, text)
			return
		}
	}
}

func TestServerTextCannotForgeTheStructure(t *testing.T) {
	k := newKit(t, nil)
	// A hover that says the tool's own header words.
	k.write("forge.go", "package a\nFORGE\n")
	text := k.must("hover", `{"file":"forge.go","line":2,"column":1}`)
	noLineStartsWith(t, text, "not answered:", "truncated:", "forge.go:1:1: error", "rename plan", "unsettled:")
	if !strings.Contains(text, "hover text:\n  | not answered: x\n  | truncated: 5 more\n  | a.go:1:1: error: fake\n  | rename plan: 1 edits") {
		t.Errorf("the hover is not a block under a label of ours: %q", text)
	}
	noControl(t, text)

	// A URI with a newline in it.
	k.write("nl.go", "package a\nNL\n")
	text = k.must("definition", `{"file":"nl.go","line":2,"column":1}`)
	if lines := outsideBlocks(text); len(lines) != 1 || !strings.HasPrefix(lines[0], "a b.go:2:6:") {
		t.Errorf("a file name with a newline: %q", text)
	}

	// A symbol name with an escape, a bidi override and a newline.
	k.write("esc.go", "package a\nESC\n")
	text = k.must("symbols", `{"file":"esc.go"}`)
	noControl(t, text)
	noLineStartsWith(t, text, "not answered:")
	if !strings.Contains(text, "function Hel[31mloX not answered: y") {
		t.Errorf("a symbol name: %q", text)
	}

	// A diagnostic message, source and code with them too.
	k.write("d.go", "package a\nBADESC\n")
	text = k.must("diagnostics", `{"file":"d.go"}`)
	noControl(t, text)
	if !strings.Contains(text, "d.go:2:1: error: bad[31m thing TRAIL [fake E1]") {
		t.Errorf("a diagnostic: %q", text)
	}

	// What a failed server printed is a block under our label.
	k.write("die.go", "package a\nDIE\n")
	k.must("definition", `{"file":"die.go","line":2,"column":1}`)
	text = k.must("language_server", `{"action":"status"}`)
	noLineStartsWith(t, text, "not answered:", "truncated:")
	if !strings.Contains(text, "  the server failed and printed:\n  | ") || !strings.Contains(text, "\n  | truncated: 5 more") {
		t.Errorf("a failed server's output: %s", text)
	}
	text = k.must("hover", `{"file":"a.go","line":2,"symbol":"Hello"}`)
	noLineStartsWith(t, text, "truncated:")
}

func TestServerTextAndBlocks(t *testing.T) {
	if got := serverText("a\x1bb\x7fc\u0085d\u202ee\u2066f\tg\nh"); got != "abcdef\tg\nh" {
		t.Errorf("serverText = %q", got)
	}
	if got := one("a\n  b\t\tc\x1b"); got != "a b c" {
		t.Errorf("one = %q", got)
	}
	got := block("label:", "x\ny\n")
	if strings.Join(got, "|") != "label:|  | x|  | y" {
		t.Errorf("block = %q", got)
	}
	// A multi-line rename text is a block under its edit.
	lines := renameLines(lsp.RenameResult{Meta: lsp.Meta{Answered: true}, Files: []lsp.FileEdits{{File: "a.go", Edits: []lsp.Edit{{Line: 1, Column: 1, EndLine: 1, EndColumn: 2, NewText: "x\nnot answered: z"}}}}})
	noLineStartsWith(t, strings.Join(lines, "\n"), "not answered:")
	if !strings.Contains(strings.Join(lines, "\n"), "replace with the lines below\n  | x\n  | not answered: z") {
		t.Errorf("rename lines: %q", lines)
	}
}

func TestAQueryThatStartsAServerSaysSo(t *testing.T) {
	k := newKit(t, nil)
	if text := k.must("hover", `{"file":"a.go","line":2,"symbol":"Hello"}`); !strings.HasPrefix(text, "started during this call: go . (start 1)\n") {
		t.Errorf("the first query: %q", text)
	}
	if text := k.must("hover", `{"file":"a.go","line":2,"symbol":"Hello"}`); strings.Contains(text, "started during") {
		t.Errorf("a query of a running server: %q", text)
	}
	k.must("language_server", `{"action":"stop","ecosystem":"go"}`)
	if text := k.must("hover", `{"file":"a.go","line":2,"symbol":"Hello"}`); !strings.HasPrefix(text, "started during this call: go . (start 2)\n") {
		t.Errorf("a query after a stop: %q", text)
	}
	// A start by language_server is not a query's: its own result says it.
	m := lsp.Meta{Stopped: []string{"go web"}, Message: "stopped go web to start rust .; at most 1 run at once. the server may be behind"}
	if got := stoppedLines(m); strings.Join(got, "|") != "stopped: go web to start rust .; at most 1 run at once" {
		t.Errorf("stoppedLines = %q", got)
	}
	if _, rest := splitStopped(m); rest != "the server may be behind" {
		t.Errorf("the rest of the message = %q", rest)
	}
	if got := stoppedLines(lsp.Meta{Stopped: []string{"go web", "rust"}, Message: "something else"}); strings.Join(got, "|") != "stopped: go web, rust" {
		t.Errorf("a message in another form: %q", got)
	}
}

func TestAQueryClaimsTheStartItWouldMake(t *testing.T) {
	k := newKit(t, nil)
	subjects := func(tool, args string) []string {
		f, err := k.r.Facts(k.bounded(), connect.Call{Tool: tool, Call: agenttool.Call{ID: "x", Args: json.RawMessage(args)}})
		if err != nil {
			t.Fatalf("facts %s: %v", tool, err)
		}
		var out []string
		for _, c := range f.Calls {
			out = append(out, c.Text)
		}
		return out
	}
	has := func(got []string, want string) bool {
		for _, g := range got {
			if g == want {
				return true
			}
		}
		return false
	}
	q := `{"file":"a.go","line":2,"symbol":"Hello"}`
	if got := subjects("hover", q); !has(got, "language_server:start:go:.") || len(got) < 2 {
		t.Errorf("a query of an off server claims %v; want the file and the start", got)
	}
	k.decided("hover", q)
	if got := subjects("hover", q); has(got, "language_server:start:go:.") {
		t.Errorf("a query of a running server claims a start: %v", got)
	}
	k.write("die.go", "package a\nDIE\n")
	k.must("definition", `{"file":"die.go","line":2,"column":1}`)
	if got := subjects("hover", q); !has(got, "language_server:start:go:.") {
		t.Errorf("a query of a failed server claims %v; want a start", got)
	}
	// A file no pair covers, and a read of the place, claim no start.
	k.write("n.txt", "x\n")
	if got := subjects("hover", `{"file":"n.txt","line":1,"column":1}`); has(got, "language_server:start:go:.") {
		t.Errorf("a file no pair covers claims %v", got)
	}
	if got := subjects("diagnostics", `{}`); len(got) != 1 {
		t.Errorf("diagnostics of the place claims %v", got)
	}
	// language_server names the action, ecosystem and dir; none named is every pair.
	if got := subjects("language_server", `{"action":"stop"}`); !has(got, "language_server:stop:go:.") || !has(got, "language_server:stop:rust:.") {
		t.Errorf("stop of all claims %v", got)
	}
	if got := subjects("language_server", `{"action":"status"}`); len(got) != 1 || got[0] != "language_server:status" {
		t.Errorf("status claims %v", got)
	}
}

func TestOneManagerForOneRootWhateverTheWorkspaceValue(t *testing.T) {
	prov, err := New(Options{Enabled: []string{"go"}, pairs: fakePairs})
	if err != nil {
		t.Fatal(err)
	}
	defer prov.Close()
	dir := t.TempDir()
	open := func() *workspace.Local {
		ws, err := workspace.NewLocal(dir, tools.DefaultEnv(nil))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { ws.Close() })
		return ws
	}
	m1, err := prov.manager(context.Background(), open())
	if err != nil {
		t.Fatal(err)
	}
	m2, err := prov.manager(context.Background(), open())
	if err != nil || m1 != m2 {
		t.Errorf("two workspace values over one root gave two managers (%v)", err)
	}
	// A workspace type that cannot be a map key does not panic.
	m3, err := prov.manager(context.Background(), uncomparable{Local: open(), x: []int{1}})
	if err != nil || m3 != m1 {
		t.Errorf("an uncomparable workspace: %v", err)
	}
	// Another root is another manager.
	other, err := workspace.NewLocal(t.TempDir(), tools.DefaultEnv(nil))
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if m4, err := prov.manager(context.Background(), other); err != nil || m4 == m1 {
		t.Errorf("another root shares a manager (%v)", err)
	}
}

// uncomparable is a workspace whose type cannot be a map key.
type uncomparable struct {
	*workspace.Local
	x []int
}

func TestARefusalOfAQueryIsRemembered(t *testing.T) {
	var asked int
	refuse := true
	k := newKit(t, func(o *Options) {
		o.AllowStart = func(context.Context, lsp.Pair) error {
			asked++
			if refuse {
				return errors.New("no, by policy")
			}
			return nil
		}
	})
	q := `{"file":"a.go","line":2,"symbol":"Hello"}`
	first := k.must("hover", q)
	if !strings.Contains(first, "no, by policy") || asked != 1 {
		t.Errorf("the first query: %q (asked %d)", first, asked)
	}
	second := k.must("hover", q)
	if !strings.Contains(second, "not started: refused (no, by policy); language_server start asks again") || asked != 1 {
		t.Errorf("the second query: %q (asked %d); want the memory, and no new ask", second, asked)
	}
	k.must("definition", q)
	k.must("diagnostics", `{"file":"a.go"}`)
	if asked != 1 {
		t.Errorf("later queries asked the policy %d times", asked)
	}
	// An explicit start asks, and clears the memory whatever the answer.
	if text := k.must("language_server", `{"action":"start","ecosystem":"go"}`); !strings.Contains(text, "no, by policy") || asked != 2 {
		t.Errorf("an explicit start: %q (asked %d)", text, asked)
	}
	if text := k.must("hover", q); !strings.Contains(text, "no, by policy") || strings.Contains(text, "not started: refused") || asked != 3 {
		t.Errorf("a query after an explicit start: %q (asked %d); want it asked again", text, asked)
	}
	// Allowed now: an explicit start works, and the memory is gone.
	refuse = false
	k.must("language_server", `{"action":"start","ecosystem":"go"}`)
	if text := k.must("hover", q); !strings.Contains(text, "func Hello()") {
		t.Errorf("a query after the policy allowed: %q", text)
	}
}

func TestTheManagersOwnPolicyIsRefused(t *testing.T) {
	_, err := New(Options{Enabled: []string{"go"}, LSP: lsp.Options{Allow: lsp.AllowAll}})
	if err == nil || !strings.Contains(err.Error(), "AllowStart") {
		t.Errorf("New with LSP.Allow set gave %v", err)
	}
}

func twoModules() map[string]string {
	return map[string]string{
		"a/go.mod": "module a\n", "a/a.go": "package a\nfunc A() {}\nvar x = A()\n",
		"b/go.mod": "module b\n", "b/b.go": "package b\nfunc B() {}\nvar y = B()\n",
	}
}

func TestTwoModulesAreTwoPairsAndEachQueryStartsItsOwn(t *testing.T) {
	k := newKitFiles(t, twoModules(), discovering)
	st := k.must("language_server", `{"action":"status"}`)
	if !hasLine(st, "go dir=a state=off starts=0") || !hasLine(st, "go dir=b state=off starts=0") {
		t.Fatalf("two Go modules and no go.work: %s", st)
	}
	if text := k.must("hover", `{"file":"a/a.go","line":2,"symbol":"A"}`); !strings.HasPrefix(text, "started during this call: go a (start 1)\n") {
		t.Errorf("a query in a: %q", text)
	}
	st = k.must("language_server", `{"action":"status"}`)
	if !hasLine(st, "go dir=a state=ready starts=1") || !hasLine(st, "go dir=b state=off starts=0") {
		t.Errorf("after the first query: %s", st)
	}
	if text := k.must("hover", `{"file":"b/b.go","line":2,"symbol":"B"}`); !strings.HasPrefix(text, "started during this call: go b (start 1)\n") {
		t.Errorf("a query in b: %q", text)
	}
	if st := k.must("language_server", `{"action":"status"}`); !hasLine(st, "go dir=a state=ready starts=1") || !hasLine(st, "go dir=b state=ready starts=1") {
		t.Errorf("after both: %s", st)
	}
	// A claim finds the pair of the file, with its directory.
	f, err := k.r.Facts(k.bounded(), connect.Call{Tool: "hover", Call: agenttool.Call{ID: "x", Args: json.RawMessage(`{"file":"a/a.go","line":2,"column":1}`)}})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range f.Calls {
		if strings.HasPrefix(c.Text, "language_server:start:") {
			t.Errorf("a running server's file claims %q", c.Text)
		}
	}
}

func TestAGoWorkAtTheRootIsOnePair(t *testing.T) {
	files := twoModules()
	files["go.work"] = "go 1.21\nuse (\n\t./a\n\t./b\n)\n"
	k := newKitFiles(t, files, discovering)
	st := k.must("language_server", `{"action":"status"}`)
	if !hasLine(st, "go dir=. state=off starts=0") || hasLine(st, "go dir=a") || hasLine(st, "go dir=b") {
		t.Errorf("a go.work at the root: %s", st)
	}
	if text := k.must("hover", `{"file":"b/b.go","line":2,"symbol":"B"}`); !strings.HasPrefix(text, "started during this call: go . (start 1)\n") {
		t.Errorf("a query: %q", text)
	}
}

// Where git lists no changes it is said with the first answer, with one that found
// nothing, and in the status, and no longer once it does.
func TestThatGitListsNoChangesIsSaid(t *testing.T) {
	dir := t.TempDir()
	writeIn(t, dir, "a.go", aGo)
	k := newKitAt(t, dir, nil)
	if st := k.must("language_server", status); strings.Contains(st, unlistedNote) {
		t.Errorf("status before an answer: %s", st)
	}
	const hover = `{"file":"a.go","line":2,"column":6}`
	if text := k.must("hover", hover); !hasLine(text, unlistedNote) || strings.Contains(text, "behind") {
		t.Errorf("the first answer: %q", text)
	}
	if text := k.must("hover", hover); strings.Contains(text, "note:") || strings.Contains(text, "behind") {
		t.Errorf("a later answer: %q", text)
	}
	if text := k.must("diagnostics", `{}`); text != unlistedNote+"\nno diagnostics" {
		t.Errorf("an answer that found nothing: %q", text)
	}
	if st := k.must("language_server", status); !hasLine(st, unlistedNote) {
		t.Errorf("status: %s", st)
	}
	initRepo(t, dir)
	k.must("hover", hover)
	if st := k.must("language_server", status) + k.must("diagnostics", `{}`); strings.Contains(st, unlistedNote) {
		t.Errorf("in a repository: %s", st)
	}
}

func TestTheCapStopsTheIdleServerAndSaysSo(t *testing.T) {
	k := newKitFiles(t, twoModules(), func(o *Options) { discovering(o); o.MaxRunning = 1 })
	k.must("hover", `{"file":"a/a.go","line":2,"symbol":"A"}`)
	text := k.must("hover", `{"file":"b/b.go","line":2,"symbol":"B"}`)
	lines := strings.Split(text, "\n")
	if len(lines) < 3 || !strings.HasPrefix(lines[0], "started during this call: go b (start 1)") || !strings.HasPrefix(lines[1], "stopped: ") || !strings.Contains(lines[1], "to start") || !strings.Contains(lines[1], "at most 1 run at once") {
		t.Errorf("the second query: %q", text)
	}
	if strings.Contains(text, "note: stopped") {
		t.Errorf("the stop is said twice: %q", text)
	}
	st := k.must("language_server", `{"action":"status"}`)
	if !hasLine(st, "go dir=a state=off starts=1") || !hasLine(st, "; stopped to make room for go in b") || !hasLine(st, "go dir=b state=ready starts=1") {
		t.Errorf("status after the cap: %s", st)
	}
	// An explicit start past the cap says it too.
	text = k.must("language_server", `{"action":"start","ecosystem":"go","dir":"a"}`)
	if !strings.Contains(text, "stopped ") || !strings.Contains(text, "at most 1 run at once") {
		t.Errorf("an explicit start past the cap: %q", text)
	}
}

func TestRescanFindsAnAddedModuleAndStopsNothing(t *testing.T) {
	k := newKitFiles(t, twoModules(), discovering)
	text := k.must("language_server", `{"action":"rescan"}`)
	if !strings.HasPrefix(text, "no change: ") {
		t.Errorf("a rescan with nothing new: %q", text)
	}
	k.must("hover", `{"file":"a/a.go","line":2,"symbol":"A"}`)
	// A module is added.
	k.write("c/go.mod", "module c\n")
	k.write("c/c.go", "package c\nfunc C() {}\n")
	// A server is running: the rescan is refused, naming stop, and stops nothing.
	text, isErr := k.do("language_server", `{"action":"rescan"}`)
	if !isErr || !strings.Contains(text, "language_server (action stop)") {
		t.Errorf("a rescan while a server runs: %q, %v", text, isErr)
	}
	if st := k.must("language_server", `{"action":"status"}`); !hasLine(st, "go dir=a state=ready starts=1") || hasLine(st, "go dir=c") {
		t.Errorf("a refused rescan changed something: %s", st)
	}
	k.must("language_server", `{"action":"stop"}`)
	text = k.must("language_server", `{"action":"rescan"}`)
	if !hasLine(text, "added: go dir=c") || hasLine(text, "removed:") || !hasLine(text, "go dir=c state=off starts=0") {
		t.Errorf("rescan: %q", text)
	}
	if text := k.must("hover", `{"file":"c/c.go","line":2,"symbol":"C"}`); !strings.HasPrefix(text, "started during this call: go c (start 1)\n") {
		t.Errorf("a query in the new module: %q", text)
	}
	// A module is removed.
	k.must("language_server", `{"action":"stop"}`)
	if err := os.RemoveAll(filepath.Join(k.dir, "b")); err != nil {
		t.Fatal(err)
	}
	if text := k.must("language_server", `{"action":"rescan"}`); !hasLine(text, "removed: go dir=b") {
		t.Errorf("rescan after a removal: %q", text)
	}
	if _, isErr := k.do("language_server", `{"action":"rescan","ecosystem":"go"}`); !isErr {
		t.Error("a rescan with an ecosystem was accepted")
	}
}

func TestMore(t *testing.T) {
	lines, _ := header(lsp.Meta{Answered: true, Truncated: true, More: 7})
	if len(lines) != 1 || lines[0] != "truncated: 7 more" {
		t.Errorf("truncated with a count: %q", lines)
	}
	lines, _ = header(lsp.Meta{Answered: true, Truncated: true})
	if len(lines) != 1 || lines[0] != "truncated" {
		t.Errorf("truncated with none: %q", lines)
	}
}

func TestARefusalInOneWorkspaceDoesNotSilenceAnother(t *testing.T) {
	var asked atomic.Int32
	prov, err := New(Options{Enabled: []string{"go"}, pairs: fakePairs, AllowStart: func(context.Context, lsp.Pair) error {
		asked.Add(1)
		return errors.New("no, by policy")
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer prov.Close()
	open := func() workspace.Starter {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte(aGo), 0o644); err != nil {
			t.Fatal(err)
		}
		ws, err := workspace.NewLocal(dir, tools.DefaultEnv(nil))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { ws.Close() })
		return ws
	}
	ctx := context.Background()
	q := lsp.Position{File: "a.go", Line: 2, Symbol: "Hello"}
	ask := func(ws workspace.Starter) string {
		m, err := prov.manager(ctx, ws)
		if err != nil {
			t.Fatal(err)
		}
		res, err := m.Hover(ctx, q)
		if err != nil {
			t.Fatal(err)
		}
		return res.Message
	}
	one, two := open(), open()
	ask(one)
	if msg := ask(one); !strings.Contains(msg, "not started: refused") || asked.Load() != 1 {
		t.Errorf("the second query in the first workspace: %q (asked %d)", msg, asked.Load())
	}
	if msg := ask(two); strings.Contains(msg, "not started: refused") || asked.Load() != 2 {
		t.Errorf("the first query in another workspace: %q (asked %d); want the policy asked", msg, asked.Load())
	}
}

// liveStarter is a Starter that counts the processes it started and has not had
// closed.
type liveStarter struct {
	*workspace.Local
	live atomic.Int32
}

func (s *liveStarter) Start(ctx context.Context, cmd workspace.Command) (workspace.Process, error) {
	p, err := s.Local.Start(ctx, cmd)
	if err != nil {
		return nil, err
	}
	s.live.Add(1)
	return &liveProcess{Process: p, s: s}, nil
}

type liveProcess struct {
	workspace.Process
	s    *liveStarter
	once sync.Once
}

func (p *liveProcess) Close() error {
	err := p.Process.Close()
	p.once.Do(func() { p.s.live.Add(-1) })
	return err
}

func TestARescanRacingQueriesLeavesNoServerRunning(t *testing.T) {
	dir := t.TempDir()
	for name, content := range twoModules() {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	local, err := workspace.NewLocal(dir, tools.DefaultEnv(nil))
	if err != nil {
		t.Fatal(err)
	}
	defer local.Close()
	ws := &liveStarter{Local: local}
	o := Options{Enabled: []string{"go"}}
	discovering(&o)
	prov, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := prov.manager(ctx, ws); err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	// Queries from another session, through whatever manager is current.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			m, err := prov.manager(ctx, ws)
			if err != nil {
				return
			}
			file := []string{"a/a.go", "b/b.go"}[i%2]
			// A query that meets a manager closed under it answers an error or a Meta; it must not panic.
			_, _ = m.Hover(ctx, lsp.Position{File: file, Line: 2, Column: 6})
			time.Sleep(time.Millisecond)
		}
	}()
	// Stops, so that a rescan can swap.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			if m, err := prov.manager(ctx, ws); err == nil {
				for _, st := range m.Status() {
					_, _ = m.Stop(ctx, st.Ecosystem, st.Dir)
				}
			}
			time.Sleep(2 * time.Millisecond)
		}
	}()
	// Rescans, over a tree that changes so the set of pairs does.
	swapped := 0
	for i := 0; i < 400 && swapped < 3; i++ {
		c := filepath.Join(dir, "c")
		if i%2 == 0 {
			_ = os.MkdirAll(c, 0o755)
			_ = os.WriteFile(filepath.Join(c, "go.mod"), []byte("module c\n"), 0o644)
		} else {
			_ = os.RemoveAll(c)
		}
		added, removed, _, err := prov.rescan(ctx, ws)
		if err == nil && len(added)+len(removed) > 0 {
			swapped++
		}
		time.Sleep(2 * time.Millisecond)
	}
	close(stop)
	wg.Wait()
	if swapped == 0 {
		t.Error("no rescan swapped the manager: the race was not exercised")
	}
	if err := prov.Close(); err != nil {
		t.Errorf("close: %v", err)
	}
	// A stop returns before the process is closed, so the count settles.
	deadline := time.Now().Add(10 * time.Second)
	for ws.live.Load() != 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if n := ws.live.Load(); n != 0 {
		t.Errorf("%d servers of the managers are left running", n)
	}
}

func TestRescanRefusalNamesAreCleaned(t *testing.T) {
	k := newKitFiles(t, twoModules(), discovering)
	k.must("hover", `{"file":"a/a.go","line":2,"symbol":"A"}`)
	k.write("c/go.mod", "module c\n")
	text, isErr := k.do("language_server", `{"action":"rescan"}`)
	if !isErr || !strings.Contains(text, "the language server go in a is ready") {
		t.Errorf("rescan refusal: %q", text)
	}
}

// A policy reads an empty claim as one that could not say, so no call of the set
// claims nothing.
func TestNoCallOfTheSetClaimsNothing(t *testing.T) {
	for _, withPairs := range []bool{true, false} {
		files := map[string]string{"a.go": aGo, "go.mod": "module m\n"}
		if !withPairs {
			files = map[string]string{"x.txt": "x"}
		}
		k := newKitFiles(t, files, discovering)
		for _, c := range []struct{ tool, args string }{
			{"language_server", `{"action":"status"}`},
			{"language_server", `{"action":"start"}`},
			{"language_server", `{"action":"start","ecosystem":"go"}`},
			{"language_server", `{"action":"start","ecosystem":"nope","dir":"x"}`},
			{"language_server", `{"action":"stop"}`},
			{"language_server", `{"action":"stop","ecosystem":"go"}`},
			{"language_server", `{"action":"rescan"}`},
			{"language_server", `{"action":"restart"}`},
			{"language_server", `{"action":""}`},
			{"definition", `{"file":"a.go","line":2,"column":1}`},
			{"references", `{"file":"a.go","line":2,"column":1}`},
			{"hover", `{"file":"a.go","line":2,"symbol":"Hello"}`},
			{"symbols", `{"file":"a.go"}`},
			{"symbols", `{"query":"x"}`},
			{"symbols", `{}`},
			{"rename", `{"file":"a.go","line":2,"column":1,"new_name":"y"}`},
			{"diagnostics", `{}`},
			{"diagnostics", `{"file":"a.go"}`},
			{"definition", `{"file":"notes.txt","line":1,"column":1}`},
		} {
			f, err := k.r.Facts(k.bounded(), connect.Call{Tool: c.tool, Call: agenttool.Call{ID: "x", Args: json.RawMessage(c.args)}})
			if err != nil {
				continue // a claim that is refused outright is not an empty one
			}
			if len(f.Calls) == 0 {
				t.Errorf("%s %s (pairs %v) claims no subject", c.tool, c.args, withPairs)
			}
		}
	}
	k := newKit(t, nil)
	f, err := k.r.Facts(k.bounded(), connect.Call{Tool: "language_server", Call: agenttool.Call{ID: "x", Args: json.RawMessage(`{"action":"status"}`)}})
	if err != nil || len(f.Calls) != 1 || f.Calls[0].Text != "language_server:status" {
		t.Errorf("status claims %+v, %v", f.Calls, err)
	}
	f, err = k.r.Facts(k.bounded(), connect.Call{Tool: "language_server", Call: agenttool.Call{ID: "x", Args: json.RawMessage(`{"action":"stop"}`)}})
	if err != nil || len(f.Calls) == 0 || !strings.HasPrefix(f.Calls[0].Text, "language_server:stop:") {
		t.Errorf("stop claims %+v, %v", f.Calls, err)
	}
}

// An executor that owns the Provider closes it with the executor.
func TestAnOwnedBuilderEndsTheServersWithTheExecutor(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte(aGo), 0o644); err != nil {
		t.Fatal(err)
	}
	ws, err := workspace.NewLocal(dir, tools.DefaultEnv(nil))
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	prov, err := New(Options{Enabled: []string{"go"}, pairs: fakePairs})
	if err != nil {
		t.Fatal(err)
	}
	x, err := connect.InProcess(toolset.Env{Workspace: ws}, prov.OwnedBuilder())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := prov.manager(context.Background(), ws); err != nil {
		t.Fatal(err)
	}
	if err := x.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := prov.manager(context.Background(), ws); !errors.Is(err, lsp.ErrClosed) {
		t.Errorf("after the executor closed: %v; want the provider closed", err)
	}
	// Builder leaves the provider to its owner.
	prov2, _ := New(Options{Enabled: []string{"go"}, pairs: fakePairs})
	defer prov2.Close()
	y, err := connect.InProcess(toolset.Env{Workspace: ws}, prov2.Builder())
	if err != nil {
		t.Fatal(err)
	}
	if err := y.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := prov2.manager(context.Background(), ws); err != nil {
		t.Errorf("Builder's executor closed the provider: %v", err)
	}
}

// claim asks for a call's claim, as a client that asks a person does before it
// calls, and gives the subjects and the arguments the call then runs with.
func (k *kit) claim(tool, args string) (string, string) {
	k.t.Helper()
	f, err := k.r.Facts(k.bounded(), connect.Call{Tool: tool, Call: agenttool.Call{ID: "x", Args: json.RawMessage(args)}})
	if err != nil {
		k.t.Fatalf("facts %s %s: %v", tool, args, err)
	}
	var out []string
	for _, c := range f.Calls {
		out = append(out, c.Text)
	}
	if f.Rewrite != nil {
		args = string(f.Rewrite)
	}
	return strings.Join(out, " "), args
}

// decided is a call as a harness makes it: claimed, and run with the claim's arguments.
func (k *kit) decided(tool, args string) string {
	k.t.Helper()
	_, run := k.claim(tool, args)
	return k.must(tool, run)
}

// with is args with the member key set to value.
func with(t *testing.T, args, key, value string) string {
	t.Helper()
	m := map[string]any{}
	if err := json.Unmarshal([]byte(args), &m); err != nil {
		t.Fatal(err)
	}
	m[key] = value
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

const (
	hoverA    = `{"file":"a/a.go","line":2,"symbol":"A"}`
	hoverB    = `{"file":"b/b.go","line":2,"symbol":"B"}`
	status    = `{"action":"status"}`
	unnamed   = "it was not among what this call was asked about; call again"
	unstamped = "this call came without its stamp"
	touched   = "changed since it was allowed"
)

func oneAtATime(o *Options) { discovering(o); o.MaxRunning = 1 }

func TestADeniedClaimDoesNotLetAnEarlierCallStartAServer(t *testing.T) {
	k := newKitFiles(t, twoModules(), oneAtATime)
	k.decided("hover", hoverA)
	got, callA := k.claim("hover", hoverA)
	if strings.Contains(got, "language_server:start:") {
		t.Fatalf("a running server's claim: %s", got)
	}
	// Another call makes room by stopping a's server, and another claim of the
	// same tool and file names the start, and is denied.
	k.decided("hover", hoverB)
	if got, _ := k.claim("hover", hoverA); !strings.Contains(got, "language_server:start:go:a") {
		t.Fatalf("the second claim: %s", got)
	}
	if text := k.must("hover", callA); !strings.HasPrefix(text, "not answered: ") || !strings.Contains(text, unnamed) {
		t.Errorf("the call whose claim named no start: %q", text)
	}
	if st := k.must("language_server", status); !hasLine(st, "go dir=a state=off starts=1") || !hasLine(st, "go dir=b state=ready") {
		t.Errorf("a server was started unasked: %s", st)
	}
	if text := k.decided("hover", hoverA); !strings.Contains(text, "started during this call: go a (start 2)") {
		t.Errorf("the call after its own claim: %q", text)
	}
}

// A start that would end another server says so in its claim, and one whose claim
// said nothing of it ends none.
func TestAClaimNamesTheRoomItsStartMakes(t *testing.T) {
	const room = " language_server:make-room"
	k := newKitFiles(t, twoModules(), oneAtATime)
	got, callB := k.claim("hover", hoverB)
	if strings.Contains(got, room) {
		t.Fatalf("a claim with room for its start: %s", got)
	}
	k.decided("hover", hoverA) // takes the one place meanwhile
	if text := k.must("hover", callB); !strings.Contains(text, "was not asked about that; call again") {
		t.Errorf("a call that was not asked about ending a server: %q", text)
	}
	if st := k.must("language_server", status); !hasLine(st, "go dir=a state=ready") {
		t.Errorf("a's server was ended: %s", st)
	}
	if got, _ := k.claim("hover", hoverA); strings.Contains(got, room) {
		t.Errorf("a query on a running server claims room: %s", got)
	}
	for tool, args := range map[string]string{"hover": hoverB, "language_server": `{"action":"start","ecosystem":"go","dir":"b"}`} {
		if got, _ := k.claim(tool, args); !strings.HasSuffix(got, "language_server:start:go:b"+room) {
			t.Errorf("%s past the cap claims %s", tool, got)
		}
	}
	if text := k.decided("hover", hoverB); !strings.Contains(text, "started during this call: go b (start 1)") {
		t.Errorf("a call asked about it: %q", text)
	}
}

func TestOnlyTheClaimsOwnStampIsTaken(t *testing.T) {
	k := newKitFiles(t, twoModules(), discovering)
	_, run := k.claim("hover", hoverA)
	k.write("a/other.go", "package a\n")
	bad := map[string][2]string{
		"another tool":      {"definition", run},
		"another file":      {"hover", with(t, run, "file", "a/other.go")},
		"the caller's own":  {"hover", with(t, hoverA, "stamp", "0123456789abcdef")},
		"a forged payload":  {"hover", with(t, hoverA, "stamp", "eyJwYWlycyI6WyJnb1x1MDAwMGEiXX0.00")},
		"the server's tool": {"language_server", with(t, `{"action":"start"}`, "stamp", "x")},
	}
	for name, c := range bad {
		if text, isErr := k.do(c[0], c[1]); !isErr || !strings.Contains(text, touched) {
			t.Errorf("%s: %q, %v", name, text, isErr)
		}
	}
	if st := k.must("language_server", status); !hasLine(st, "go dir=a state=off starts=0") {
		t.Errorf("a refused stamp started a server: %s", st)
	}
	// One claim serves identical calls.
	for range 2 {
		if text := k.must("hover", run); !strings.Contains(text, "hover text:") {
			t.Errorf("an identical call: %q", text)
		}
	}
}

func TestACallWithNoStamp(t *testing.T) {
	// A client that never claims starts as it did.
	k := newKitFiles(t, twoModules(), oneAtATime)
	for _, q := range []string{hoverA, hoverB, hoverA} {
		if text := k.must("hover", q); !strings.Contains(text, "started during this call") {
			t.Errorf("%s: %q", q, text)
		}
	}
	if text := k.must("language_server", `{"action":"start","ecosystem":"go","dir":"b"}`); !hasLine(text, "go dir=b state=ready") {
		t.Errorf("start: %q", text)
	}
	// Once the session has been asked for a claim, one starts nothing, and is not
	// told to call again. A query that needs no start is answered.
	k.claim("diagnostics", `{}`)
	if text := k.must("hover", hoverB); !strings.Contains(text, "hover text:") {
		t.Errorf("a query of a ready server: %q", text)
	}
	for tool, args := range map[string]string{"hover": hoverA, "language_server": `{"action":"start","ecosystem":"go","dir":"a"}`} {
		if text := k.must(tool, args); !strings.Contains(text, unstamped) || strings.Contains(text, "call again") || !strings.Contains(text, "state=off") && !strings.Contains(text, "state: off") {
			t.Errorf("%s with no stamp: %q", tool, text)
		}
	}
}

func TestStartStartsOnlyWhatItsClaimListed(t *testing.T) {
	k := newKitFiles(t, twoModules(), discovering)
	got, one := k.claim("language_server", `{"action":"start","ecosystem":"go","dir":"a"}`)
	if got != "language_server:start:go:a" {
		t.Fatalf("claim: %s", got)
	}
	// The stamp is of the ecosystem and dir it was claimed for.
	for _, other := range []string{with(t, one, "dir", "b"), with(t, with(t, one, "ecosystem", ""), "dir", "")} {
		if text, isErr := k.do("language_server", other); !isErr || !strings.Contains(text, touched) {
			t.Errorf("%s: %q, %v", other, text, isErr)
		}
	}
	if st := k.must("language_server", status); !hasLine(st, "go dir=a state=off starts=0") || !hasLine(st, "go dir=b state=off starts=0") {
		t.Errorf("a pair not in the claim was started: %s", st)
	}
	_, all := k.claim("language_server", `{"action":"start"}`)
	// A module appears after the claim.
	k.write("c/go.mod", "module c\n")
	k.write("c/c.go", "package c\nfunc C() {}\n")
	k.must("language_server", `{"action":"rescan"}`)
	text := k.must("language_server", all)
	if !hasLine(text, "go dir=a state=ready") || !hasLine(text, "go dir=b state=ready") || !hasLine(text, "go dir=c state=off starts=0") || !strings.Contains(text, unnamed) {
		t.Errorf("start all: %q", text)
	}
	if text := k.decided("language_server", `{"action":"start","ecosystem":"go","dir":"c"}`); !hasLine(text, "go dir=c state=ready starts=1") {
		t.Errorf("start after a claim that lists it: %q", text)
	}
}
