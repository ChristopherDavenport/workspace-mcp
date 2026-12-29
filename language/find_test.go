package language

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/ChristopherDavenport/agentecosystem/lsp"
	"github.com/ChristopherDavenport/agenttool"
	workspace "github.com/ChristopherDavenport/agentworkspace"

	"github.com/ChristopherDavenport/workspace-mcp/connect"
	"github.com/ChristopherDavenport/workspace-mcp/tools"
)

// named are files where Open is one name of three symbols, and Close of one.
var openFiles = map[string]string{
	"files/files.go": "package files // ECHO\n\n// Open opens.\nfunc Open(name string) error {\n\tif name == \"\" {\n\t\treturn nil\n\t}\n\n\treturn nil\n}\n\nfunc (f *Files) Open() {}\n",
	"net/net.go":     "package net // ECHO\nfunc Open() {}\nfunc Close() {}\n",
}

func TestASymbolIsFoundByItsName(t *testing.T) {
	k := newKitFiles(t, openFiles, nil)
	// A bare name starts the server, and is found with no file.
	if text := k.must("definition", `{"symbol":"Close"}`); text != "started during this call: go . (start 1)\nnet/net.go:3:6: func Close() {}" {
		t.Errorf("a bare name: %q", text)
	}
	for _, tc := range []struct{ name, args, want string }{
		{"the package", `{"symbol":"net.Open"}`, "net/net.go:2:6: func Open() {}"},
		{"the type", `{"symbol":"Files.Open"}`, "files/files.go:12:17: func (f *Files) Open() {}"},
		{"a pointer's method", `{"symbol":"(*Files).Open"}`, "files/files.go:12:17: func (f *Files) Open() {}"},
		{"a directory", `{"symbol":"Open","file":"net"}`, "net/net.go:2:6: func Open() {}"},
		{"used in the file given, not declared there", `{"symbol":"name","file":"files/files.go"}`,
			"files/files.go:4:11: func Open(name string) error {\n     3\t// Open opens.\n     4\tfunc Open(name string) error {\n     5\t\tif name == \"\" {\n     6\t\t\treturn nil\n     7\t\t}\n     8\t\n     9\t\treturn nil\n    10\t}"},
	} {
		if text := k.must("definition", tc.args); text != tc.want {
			t.Errorf("%s: %s gave\n%s\nwant\n%s", tc.name, tc.args, text, tc.want)
		}
	}
	if text := k.must("symbols", `{"query":"Open","file":"net"}`); text != "net/net.go:2:6: function Open (in example.com/m/net): func Open() {}" {
		t.Errorf("a query in a directory: %q", text)
	}
	// Several of one name are the answer, each with its source line.
	text := k.must("references", `{"symbol":"Open"}`)
	if want := "3 symbols are named Open; ask again with one of them as Type.Method or pkg.Name, or with its file:\n" +
		"files/files.go:4:6: function Open (in example.com/m/files): func Open(name string) error {\n" +
		"files/files.go:12:17: function Files.Open (in example.com/m/files): func (f *Files) Open() {}\n" +
		"net/net.go:2:6: function Open (in example.com/m/net): func Open() {}"; text != want {
		t.Errorf("several: %s", text)
	}
	// A line that does not hold the name is said, not passed over.
	if text := k.must("references", `{"symbol":"Close","file":"net/net.go","line":2}`); !strings.HasPrefix(text, "net/net.go:2 does not hold Close: func Open() {}\n") {
		t.Errorf("a line without the name: %q", text)
	}
	// None is said, with the names like it and the servers that were not asked.
	text = k.must("hover", `{"symbol":"Files.Close"}`)
	for _, want := range []string{"no symbol named Files.Close", "names like it:", "net/net.go:3:6: function Close", "not asked, since they are not running: rust ."} {
		if !strings.Contains(text, want) {
			t.Errorf("no match lacks %q: %s", want, text)
		}
	}
	// A search puts the very name before those like it.
	if lines := strings.Split(k.must("symbols", `{"query":"Close"}`), "\n"); !strings.Contains(lines[0], "function Close") {
		t.Errorf("a query: %q", lines)
	}
}

// A model asks several things in one response: the call that does not start the
// server waits for the one that does.
func TestCallsByNameAtOnceAreAllAnswered(t *testing.T) {
	k := newKitFiles(t, openFiles, nil)
	out := make([]string, 6)
	var wg sync.WaitGroup
	for i := range out {
		wg.Go(func() { out[i], _ = k.do("definition", `{"symbol":"Close"}`) })
	}
	wg.Wait()
	for _, text := range out {
		if !strings.HasSuffix(text, "net/net.go:3:6: func Close() {}") {
			t.Errorf("a call at once with others: %q", text)
		}
	}
}

func TestAStartByNameIsClaimed(t *testing.T) {
	k := newKit(t, nil)
	starts := func(tool, args string) []string {
		t.Helper()
		f, err := k.r.Facts(k.bounded(), connect.Call{Tool: tool, Call: agenttool.Call{ID: "c", Args: json.RawMessage(args)}})
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, c := range f.Calls {
			if strings.HasPrefix(c.Text, "language_server:start:") {
				out = append(out, c.Text)
			}
		}
		return out
	}
	// Only the server that is enabled, whatever was found.
	want := []string{"language_server:start:go:."}
	for tool, args := range map[string]string{"references": `{"symbol":"Hello"}`, "symbols": `{"query":"Hello"}`, "rename": `{"symbol":"Hello","new_name":"Hi"}`, "definition": `{"symbol":"Hello","file":"a.go"}`} {
		if got := starts(tool, args); !slices.Equal(got, want) {
			t.Errorf("%s %s claims %v; want %v", tool, args, got, want)
		}
	}
	if got := starts("diagnostics", `{}`); got != nil {
		t.Errorf("diagnostics of the place claims %v", got)
	}
	// A session that claims and sends no stamp starts none by name either.
	if text := k.must("references", `{"symbol":"Hello"}`); strings.Contains(text, "started during") {
		t.Errorf("an unstamped call started a server: %q", text)
	}
	if st := k.must("language_server", `{"action":"status"}`); !hasLine(st, "go dir=. state=off starts=0") {
		t.Errorf("status: %s", st)
	}
}

// One name in very many places, and uses in very many files, are bounded.
func TestAnAnswerAboutANameIsBounded(t *testing.T) {
	files := map[string]string{}
	for i := range maxNamed + 5 {
		files[fmt.Sprintf("p%02d/p.go", i)] = "package p\nfunc Same() {}\n"
	}
	k := newKitFiles(t, files, nil)
	text := k.must("symbols", `{"query":"Same"}`)
	if n := strings.Count(text, "function Same"); n != maxNamed || !hasLine(text, "truncated: 5 more of that very name") {
		t.Errorf("%d listed: %s", n, text)
	}

	ws, err := workspace.NewLocal(k.dir, tools.DefaultEnv(nil))
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	m, err := k.prov.manager(k.bounded(), ws)
	if err != nil {
		t.Fatal(err)
	}
	var locs []lsp.Location
	for i := range maxHolderFiles + 3 {
		locs = append(locs, lsp.Location{File: fmt.Sprintf("p%02d/p.go", i), Line: 2, Column: 6})
	}
	got := (&toolkit{p: k.prov, files: tools.NewFiles(ws)}).holders(k.bounded(), m, locs)
	if named := slices.DeleteFunc(slices.Clone(got), func(s string) bool { return s == "" }); len(named) != maxHolderFiles || got[maxHolderFiles] != "" {
		t.Errorf("holders asked for: %q", got)
	}
}

func TestOptionsAPairHasAreKeptAndSaid(t *testing.T) {
	if pr, note := prompt(lsp.Pair{Ecosystem: "go"}); string(pr.InitializationOptions) != `{"diagnosticsDelay":"0s"}` || note != "" {
		t.Errorf("a pair with none: %s, %q", pr.InitializationOptions, note)
	}
	own := lsp.Pair{Ecosystem: "go", Dir: "a", InitializationOptions: json.RawMessage(`{"x":1}`)}
	if pr, note := prompt(own); string(pr.InitializationOptions) != `{"x":1}` || !strings.HasPrefix(note, "go a: diagnosticsDelay is not set to 0") {
		t.Errorf("a pair with its own: %s, %q", pr.InitializationOptions, note)
	}
}

func TestNamesAndWhatHoldsThem(t *testing.T) {
	for in, want := range map[string]string{"Name": "Name", "T.M": "T M", "(*T).M": "T M", "pkg.Name()": "pkg Name", "a::b::c": "a b c", "T#m": "T m", "Box[int].Get": "Box int Get", "": ""} {
		if got := strings.Join(nameParts(in), " "); got != want {
			t.Errorf("nameParts(%q) = %q; want %q", in, got, want)
		}
	}
	all := []lsp.Symbol{
		{Name: "Get", File: "a.go", Line: 1, Container: "x/a"},
		{Name: "Box.Get", File: "b.go", Line: 2, Container: "x/b"},
		{Name: "Get", File: "go/src/http.go", Line: 3, Container: "net/http", Outside: true},
		{Name: "GetAll", File: "c.go", Line: 4},
	}
	for name, want := range map[string]int{"Get": 2, "Box.Get": 1, "b.Box.Get": 1, "a.Get": 1, "http.Get": 1, "Bag.Get": 0, "All": 0} {
		if got := named(all, nameParts(name)); len(got) != want {
			t.Errorf("named %s = %v; want %d", name, got, want)
		}
	}
}
