package language

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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
	r    *connect.Remote
}

func newKit(t *testing.T, edit func(*Options)) *kit {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte(aGo), 0o644); err != nil {
		t.Fatal(err)
	}
	// The servers are told of what changed through git, so the place is a repository.
	for _, args := range [][]string{{"init", "-q"}, {"add", "."}, {"-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "-m", "init"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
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
	return &kit{t: t, dir: dir, prov: prov, r: r}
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
	if text != "started: go . (start 1)\na.go:2:6: func Hello() string { return \"\" }" {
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
		{"references", "references", `{"file":"a.go","line":2,"symbol":"Hello","include_declaration":true}`, []string{`a.go:2:6: func Hello() string { return "" }`, `a.go:3:9: var x = Hello()`}},
		{"hover", "hover", `{"file":"a.go","line":2,"column":6}`, []string{"hover text:", "  | func Hello() string", "  | Says hello."}},
		{"symbols of a file", "symbols", `{"file":"a.go"}`, []string{"a.go:2:6: function Hello"}},
		{"symbols by query", "symbols", `{"query":"World"}`, []string{"a.go:3:5: function World"}},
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

func TestDiagnosticsReadAFileAndThePlaceAndNothingIsPushed(t *testing.T) {
	k := newKit(t, nil)
	k.write("b.go", "package a\nBAD line\nok\n")
	text := k.must("diagnostics", `{"file":"b.go"}`)
	if text != "started: go . (start 1)\nb.go:2:1: error: bad thing [fake E1]" {
		t.Errorf("diagnostics of a file: %q", text)
	}
	// With no file: the whole place, from the servers that are running.
	if text := k.must("diagnostics", `{}`); text != "b.go:2:1: error: bad thing [fake E1]" {
		t.Errorf("diagnostics of the place: %q", text)
	}
	// A write through the standard tool answers with nothing of the server's.
	res := k.must("write", `{"path":"b.go","content":"package a\nfine\n"}`)
	if strings.Contains(res, "bad thing") || strings.Contains(res, "diagnostic") {
		t.Errorf("a write's result carries diagnostics: %q", res)
	}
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

func TestArgumentsAreChecked(t *testing.T) {
	k := newKit(t, nil)
	for _, tc := range []struct{ tool, args, want string }{
		{"definition", `{"file":"a.go","line":2}`, "column or symbol"},
		{"definition", `{"file":"a.go","line":2,"column":3,"symbol":"x"}`, "column or symbol"},
		{"definition", `{"file":"../x.go","line":2,"column":3}`, "outside"},
		{"definition", `{"file":"a.go","line":2,"column":3,"Symbol":"x"}`, "another case"},
		{"rename", `{"file":"a.go","line":2,"column":3}`, "new_name"},
		{"symbols", `{}`, "file or query"},
		{"symbols", `{"file":"a.go","query":"x"}`, "file or query"},
		{"language_server", `{"action":"restart"}`, "status, start or stop"},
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
	if err != nil || len(f.Calls) != 0 {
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
	prov, err := New(Options{Enabled: []string{"go", "rust"}})
	if err != nil {
		t.Fatal(err)
	}
	defer prov.Close()
	ws, err := workspace.NewLocal(t.TempDir(), tools.DefaultEnv(nil))
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	var all []string
	for _, n := range prov.Notes(ws) {
		all = append(all, n.Text)
		if n.Source != workspace.SourceMade {
			t.Errorf("note %q is %s, not made", n.Text, n.Source)
		}
	}
	text := strings.Join(all, "\n")
	for _, want := range []string{"language server go: gopls", "language server rust: rust-analyzer", "runs the project's code", "nothing starts one but a query or language_server start", "diagnostics are read with the diagnostics tool"} {
		if !strings.Contains(text, want) {
			t.Errorf("the notes lack %q:\n%s", want, text)
		}
	}
	p := workspace.Place{Notes: prov.Notes(ws)}
	if err := p.Validate(); err != nil {
		t.Errorf("the notes are not a valid made statement: %v", err)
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
	if text := k.must("hover", `{"file":"a.go","line":2,"symbol":"Hello"}`); !strings.HasPrefix(text, "started: go . (start 1)\n") {
		t.Errorf("the first query: %q", text)
	}
	if text := k.must("hover", `{"file":"a.go","line":2,"symbol":"Hello"}`); strings.Contains(text, "started:") {
		t.Errorf("a query of a running server: %q", text)
	}
	k.must("language_server", `{"action":"stop","ecosystem":"go"}`)
	if text := k.must("hover", `{"file":"a.go","line":2,"symbol":"Hello"}`); !strings.HasPrefix(text, "started: go . (start 2)\n") {
		t.Errorf("a query after a stop: %q", text)
	}
	// A start by language_server is not a query's: its own result says it.
	if got := stoppedLines([]string{"go . (idle)", "rust\n."}); strings.Join(got, "|") != "stopped: go . (idle)|stopped: rust ." {
		t.Errorf("stoppedLines = %q", got)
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
	k.must("hover", q)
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
	if got := subjects("language_server", `{"action":"status"}`); len(got) != 0 {
		t.Errorf("status claims %v", got)
	}
}

func TestCovers(t *testing.T) {
	p := lsp.PairStatus{Ecosystem: "ts", Dir: "web", Globs: []string{"**/*.{ts,tsx}", "src/*.js"}}
	for file, want := range map[string]bool{
		"web/a.ts": true, "web/x/y/b.tsx": true, "web/src/c.js": true, "web/src/d/c.js": false,
		"a.ts": false, "web2/a.ts": false, "web/a.go": false,
	} {
		if got := covers(p, file); got != want {
			t.Errorf("covers(%q) = %v; want %v", file, got, want)
		}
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
	m1, err := prov.manager(open())
	if err != nil {
		t.Fatal(err)
	}
	m2, err := prov.manager(open())
	if err != nil || m1 != m2 {
		t.Errorf("two workspace values over one root gave two managers (%v)", err)
	}
	// A workspace type that cannot be a map key does not panic.
	m3, err := prov.manager(uncomparable{Local: open(), x: []int{1}})
	if err != nil || m3 != m1 {
		t.Errorf("an uncomparable workspace: %v", err)
	}
	// Another root is another manager.
	other, err := workspace.NewLocal(t.TempDir(), tools.DefaultEnv(nil))
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if m4, err := prov.manager(other); err != nil || m4 == m1 {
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
