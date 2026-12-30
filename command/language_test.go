package command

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

	"github.com/ChristopherDavenport/workspace-mcp/connect"
	"github.com/ChristopherDavenport/workspace-mcp/tools"
)

// languageSetID is the language set's identity, as a client lists it.
const languageSetID = "workspace-mcp/language"

func hasSet(r *connect.Remote, id string) bool {
	for _, s := range r.Sets() {
		if s.ID == id {
			return true
		}
	}
	return false
}

// TestServeOffersNoLanguageToolsByDefault: with no --language-servers there is
// no language set.
func TestServeOffersNoLanguageToolsByDefault(t *testing.T) {
	s := startServer(t, "--dir", t.TempDir())
	if hasSet(s.r, languageSetID) {
		t.Errorf("the language set is offered by default: %v", s.r.Sets())
	}
}

// TestServeOffersTheLanguageToolsWhenEnabled: the flag offers the set, and the
// place statement lists the pairs and says what a server does. Nothing is
// started by listing.
func TestServeOffersTheLanguageToolsWhenEnabled(t *testing.T) {
	dir := t.TempDir()
	for name, content := range map[string]string{"go.mod": "module m\n\ngo 1.21\n", "Cargo.toml": "[package]\nname = \"m\"\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	s := startServer(t, "--dir", dir, "--language-servers", "go,rust")
	if !hasSet(s.r, languageSetID) {
		t.Fatalf("the language set is not offered: %v", s.r.Sets())
	}
	tl, err := s.r.Tools(s.ctx)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, x := range tl {
		if x.Set == languageSetID {
			names = append(names, x.Name())
		}
	}
	if got := strings.Join(names, " "); got != "language_server definition references hover symbols rename diagnostics" {
		t.Errorf("language tools: %s", got)
	}
	p, err := s.r.Place(s.ctx)
	if err != nil || p == nil {
		t.Fatalf("place: %+v, %v", p, err)
	}
	var texts []string
	for _, n := range p.Notes {
		texts = append(texts, n.Text)
	}
	joined := strings.Join(texts, "\n")
	for _, want := range []string{"language server go in \".\": gopls", "language server rust in \".\": rust-analyzer", "runs the project's code", "nothing starts one but a query or language_server start", "by a symbol's name rather than grep"} {
		if !strings.Contains(joined, want) {
			t.Errorf("the statement lacks %q: %s", want, joined)
		}
	}
	// Status lists every pair off, starting nothing.
	res, err := s.r.Call(s.ctx, connect.Call{Tool: "language_server", Call: agenttool.Call{ID: "s", Args: json.RawMessage(`{"action":"status"}`)}})
	if err != nil {
		t.Fatal(err)
	}
	if text := tools.Text(res); !strings.Contains(text, "go dir=. state=off starts=0") || !strings.Contains(text, "rust dir=. state=off starts=0") {
		t.Errorf("status: %s", text)
	}
}

func TestServeRefusesANegativeLanguageServersMax(t *testing.T) {
	var out strings.Builder
	code := Serve(context.Background(), []string{"--dir", t.TempDir(), "--language-servers", "go", "--language-servers-max", "-1"}, Stdio{In: strings.NewReader(""), Out: &out, Err: &out}, Options{})
	if code != 2 || !strings.Contains(out.String(), "--language-servers-max") {
		t.Errorf("exit %d, output %q", code, out.String())
	}
}

func TestServeRefusesAnEcosystemWithNoLanguageServer(t *testing.T) {
	var out strings.Builder
	code := Serve(context.Background(), []string{"--dir", t.TempDir(), "--language-servers", "cobol"}, Stdio{In: strings.NewReader(""), Out: &out, Err: &out}, Options{})
	if code != 2 || !strings.Contains(out.String(), `"cobol"`) {
		t.Errorf("exit %d, output %q; want a usage error naming cobol", code, out.String())
	}
}

// TestServeLetsAGoCallerSetThePolicy: Options.AllowStart decides every start.
func TestServeLetsAGoCallerSetThePolicy(t *testing.T) {
	var asked []string
	policyDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(policyDir, "go.mod"), []byte("module m\n\ngo 1.21\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := startServerWith(t, Options{AllowStart: func(_ context.Context, p lsp.Pair) error {
		asked = append(asked, p.Ecosystem)
		return errors.New("the caller's policy says no")
	}}, "--dir", policyDir, "--language-servers", "go")
	res, err := s.r.Call(s.ctx, connect.Call{Tool: "language_server", Call: agenttool.Call{ID: "s", Args: json.RawMessage(`{"action":"start","ecosystem":"go"}`)}})
	if err != nil {
		t.Fatal(err)
	}
	if text := tools.Text(res); !strings.Contains(text, "the caller's policy says no") || !strings.Contains(text, "state=off") {
		t.Errorf("start: %s", text)
	}
	if len(asked) != 1 || asked[0] != "go" {
		t.Errorf("the policy saw %v", asked)
	}
}

// TestServeRealGoplsTwoModules: two Go modules side by side and no go.work are two
// servers, each started by a query in its own module, and with
// --language-servers-max 1 the second stops the first and says so.
func TestServeRealGoplsTwoModules(t *testing.T) {
	needGopls(t)
	dir := t.TempDir()
	for name, content := range map[string]string{
		"a/go.mod": "module example.com/a\n\ngo 1.21\n", "a/a.go": "package a\n\nfunc A() int { return 1 }\n\nvar x = A()\n",
		"b/go.mod": "module example.com/b\n\ngo 1.21\n", "b/b.go": "package b\n\nfunc B() int { return 2 }\n\nvar y = B()\n",
	} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gitInit(t, dir)
	s := startServer(t, "--dir", dir, "--language-servers", "go", "--language-servers-max", "1")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	call := func(tool, args string) string {
		t.Helper()
		res, err := s.r.Call(ctx, connect.Call{Tool: tool, Call: agenttool.Call{ID: tool, Args: json.RawMessage(args)}})
		if err != nil {
			t.Fatalf("%s %s: %v", tool, args, err)
		}
		return tools.Text(res)
	}
	st := call("language_server", `{"action":"status"}`)
	if !strings.Contains(st, "go dir=a state=off") || !strings.Contains(st, "go dir=b state=off") {
		t.Fatalf("status: %s", st)
	}
	if text := call("definition", `{"file":"a/a.go","line":5,"symbol":"A"}`); !strings.HasPrefix(text, "started during this call: go a (start 1)\n") || !strings.Contains(text, "a/a.go:3:6:") {
		t.Errorf("a query in a: %q", text)
	}
	text := call("definition", `{"file":"b/b.go","line":5,"symbol":"B"}`)
	if !strings.Contains(text, "started during this call: go b (start 1)\n") || !strings.Contains(text, "stopped: ") || !strings.Contains(text, "at most 1 run at once") || !strings.Contains(text, "b/b.go:3:6:") {
		t.Errorf("a query in b under a cap of one: %q", text)
	}
	if st := call("language_server", `{"action":"status"}`); !strings.Contains(st, "go dir=a state=off starts=1") || !strings.Contains(st, "stopped to make room for") || !strings.Contains(st, "go dir=b state=ready starts=1") {
		t.Errorf("status: %s", st)
	}
}

func needGopls(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("gopls"); err != nil {
		if home, herr := os.UserHomeDir(); herr == nil {
			if _, serr := os.Stat(filepath.Join(home, "go", "bin", "gopls")); serr == nil {
				t.Setenv("PATH", os.Getenv("PATH")+string(os.PathListSeparator)+filepath.Join(home, "go", "bin"))
			}
		}
		if _, err := exec.LookPath("gopls"); err != nil {
			t.Skip("gopls is not on PATH")
		}
	}
}

func gitInit(t *testing.T, dir string) {
	t.Helper()
	for _, args := range [][]string{{"init", "-q"}, {"add", "."}, {"-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "-m", "init"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
}

// TestServeRealGopls runs gopls over a Go module through serve and an MCP
// client: definition and references by name, then a type error in another package,
// made with the write tool, is told in its result and by diagnostics, and fixed it
// is gone. Skipped without gopls on PATH.
func TestServeRealGopls(t *testing.T) {
	needGopls(t)
	dir := t.TempDir()
	const src = "package m\n\n// Add adds.\nfunc Add(a, b int) int { return a + b }\n\nfunc use() int { return Add(1, 2) }\n"
	for name, content := range map[string]string{"go.mod": "module example.com/m\n\ngo 1.21\n", "m.go": src, "sub/s.go": "package sub\n\nimport \"example.com/m\"\n\nvar S = m.Add(1, 2)\n"} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gitInit(t, dir)
	s := startServer(t, "--dir", dir, "--language-servers", "go")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	call := func(tool, args string) string {
		t.Helper()
		res, err := s.r.Call(ctx, connect.Call{Tool: tool, Call: agenttool.Call{ID: tool, Args: json.RawMessage(args)}})
		if err != nil {
			t.Fatalf("%s %s: %v", tool, args, err)
		}
		return tools.Text(res)
	}
	if text := call("definition", `{"symbol":"m.Add"}`); !strings.Contains(text, "m.go:4:6:") || !strings.Contains(text, "// Add adds.") {
		t.Errorf("definition: %q", text)
	}
	text := call("references", `{"symbol":"Add","include_declaration":true}`)
	if !strings.Contains(text, "m.go:4:6:") || !strings.Contains(text, "[in use]") || !strings.Contains(text, "sub/s.go:5:") {
		t.Errorf("references: %q", text)
	}
	if st := call("language_server", `{"action":"status"}`); !strings.Contains(st, "go dir=. state=ready starts=1") {
		t.Errorf("status: %s", st)
	}
	// A type error, introduced with the write tool.
	bad := `{"path":"m.go","content":` + quote(strings.Replace(src, "a, b int)", "a, b, c int)", 1)+"\nvar bad int = \"text\"\n") + `}`
	// Again and again, since a busy machine may not say it in time.
	for text = call("write", bad); !strings.Contains(text, "\nm.go:8:"); text = call("write", bad) {
		call("write", `{"path":"m.go","content":`+quote(src)+`}`)
	}
	if here, there := strings.Index(text, "\nm.go:8:"), strings.Index(text, "\nsub/s.go:5:"); here < 0 || there < here {
		t.Errorf("a write that breaks its own file and another package: %q", text)
	}
	text = call("diagnostics", `{"file":"m.go"}`)
	if !strings.Contains(text, "m.go:8:") || !strings.Contains(text, "error") {
		t.Errorf("diagnostics of a type error: %q", text)
	}
	// Fixed: none.
	call("write", `{"path":"m.go","content":`+quote(src)+`}`)
	if text := call("diagnostics", `{"file":"m.go"}`); strings.Contains(text, "error") {
		t.Errorf("diagnostics after the fix: %q", text)
	}
	// An error a command made in a file no call named: listed at once, or unsettled.
	if err := os.WriteFile(filepath.Join(dir, "sub/new.go"), []byte("package sub\n\nvar N int = \"text\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for text = call("diagnostics", `{}`); strings.Contains(text, "unsettled: "); text = call("diagnostics", `{}`) {
		time.Sleep(50 * time.Millisecond)
	}
	if !strings.Contains(text, "sub/new.go:3:") {
		t.Errorf("diagnostics after a command made a file with an error: %q", text)
	}
}

func quote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
