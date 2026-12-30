package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ChristopherDavenport/agentpolicy"
	"github.com/ChristopherDavenport/agenttool"
	"github.com/ChristopherDavenport/agentturn"
	openresponses "github.com/ChristopherDavenport/openresponses"
)

// searched is a workspace with private.txt at its root and below it, and a
// link to each.
func searched(t *testing.T) *Files {
	t.Helper()
	dir := t.TempDir()
	for _, n := range []string{"main.go", "private.txt", "sub/a.go", "sub/private.txt"} {
		p := filepath.Join(dir, n)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("MARK\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for link, to := range map[string]string{"notes": "private.txt", "sub/notes": "private.txt"} {
		if err := os.Symlink(to, filepath.Join(dir, link)); err != nil {
			t.Fatal(err)
		}
	}
	return newWS(t, dir)
}

// verdict is a policy's on a call of tool, for a harness that reads its facts
// claim and holds an implied call to deny and ask rules alone.
func verdict(t *testing.T, tool agenttool.Tool, args string, rules ...string) agentturn.ToolAction {
	t.Helper()
	p := agentpolicy.Policy{Default: agentpolicy.Ask()}
	for _, s := range rules {
		kind, spec, _ := strings.Cut(s, " ")
		r, err := agentpolicy.ParseRules(spec)
		if err != nil || len(r) != 1 {
			t.Fatalf("rule %q: %v %v", s, r, err)
		}
		list := map[string]*[]agentpolicy.Rule{"allow": &p.Allow, "ask": &p.Ask, "deny": &p.Deny}[kind]
		*list = append(*list, r...)
	}
	name := tool.Name()
	e, err := agentpolicy.Build(p, map[string]agentpolicy.ToolMatcher{
		name: {Match: agentpolicy.GlobMatcher("path"), Subjects: func(ctx context.Context, args json.RawMessage) ([]agentpolicy.Subject, error) {
			f, _, err := agenttool.FactsOf(ctx, tool, args)
			return subjectsOf(f.Calls), err
		}},
		"read": {Match: agentpolicy.GlobMatcher("path")},
	})
	if err != nil {
		t.Fatal(err)
	}
	call := &openresponses.FunctionCall{Name: name, Arguments: args, CallID: "c"}
	v, err := e.Would(t.Context(), agentturn.ToolCallInfo{Call: call, Args: json.RawMessage(args), Batch: []*openresponses.FunctionCall{call}})
	if err != nil {
		t.Fatal(err)
	}
	return v.Action
}

// grep prints the lines of what it is pointed at, so a rule for read reaches
// it, and needs no allow of read where none forbids.
func TestARuleForReadReachesGrep(t *testing.T) {
	ws := searched(t)
	grep := Grep(ws)
	abs, _ := json.Marshal(filepath.Join(ws.Dir(), "private.txt"))
	for _, tc := range []struct{ rule, args string }{
		{"private.txt", `{"pattern":"MARK","path":"private.txt"}`},
		{"private.txt", `{"pattern":"MARK","path":"./sub/../private.txt"}`},
		{"private.txt", `{"pattern":"MARK","path":` + string(abs) + `}`},
		{"private.txt", `{"pattern":"MARK","paths":["main.go","private.txt"]}`},
		{"private.txt", `{"pattern":"MARK","path":"notes"}`},
		{"private.txt", `{"pattern":"MARK","include":"private.txt"}`},
		{"private.txt", `{"pattern":"MARK","path":".","include":"private.txt"}`},
		{"private.txt", `{"pattern":"MARK","include":"notes"}`},
		{"sub/private.txt", `{"pattern":"MARK","path":"sub","include":"private.txt"}`},
		{"sub/private.txt", `{"pattern":"MARK","paths":["main.go","sub"],"include":"private.txt"}`},
		{"sub/private.txt", `{"pattern":"MARK","include":"sub/private.txt"}`},
		{"sub/**", `{"pattern":"MARK","path":"sub/a.go"}`},
	} {
		if got := verdict(t, grep, tc.args, "allow grep", "deny read("+tc.rule+")"); got != agentturn.Block {
			t.Errorf("%s under deny read(%s) = %v, want Block", tc.args, tc.rule, got)
		}
		if got := verdict(t, grep, tc.args, "allow grep", "ask read("+tc.rule+")"); got != agentturn.Defer {
			t.Errorf("%s under ask read(%s) = %v, want Defer", tc.args, tc.rule, got)
		}
	}
}

// With no rule for what is searched, what ran unasked still does. A search
// from above a file names no file, and is not held.
func TestAnImpliedReadNeedsNoAllow(t *testing.T) {
	grep := Grep(searched(t))
	for _, args := range []string{
		`{"pattern":"MARK"}`,
		`{"pattern":"MARK","path":"."}`,
		`{"pattern":"MARK","path":"sub"}`,
		`{"pattern":"MARK","path":"main.go"}`,
		`{"pattern":"MARK","paths":["main.go","sub"]}`,
		`{"pattern":"MARK","include":"main.go"}`,
		`{"pattern":"MARK","include":"*.txt"}`,
		`{"pattern":"MARK","include":"{private.txt,x}"}`,
		`{"pattern":"MARK","path":"main.go","include":"a.go"}`,
	} {
		for _, rules := range [][]string{{"allow grep"}, {"allow grep", "deny read(private.txt)"}} {
			if got := verdict(t, grep, args, rules...); got != agentturn.Allow {
				t.Errorf("%s under %q = %v, want Allow", args, rules, got)
			}
		}
	}
}

// What grep claims: the read of each path and of where its link leads, implied.
// glob and ls give names alone and claim no read.
func TestGrepClaimsAReadOfWhatItIsPointedAt(t *testing.T) {
	ws := searched(t)
	claimed := func(tool agenttool.Tool, args string) (out []string, rewrite json.RawMessage) {
		t.Helper()
		f, _, err := agenttool.FactsOf(t.Context(), tool, json.RawMessage(args))
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range f.Calls {
			s := c.Tool + string(c.Args)
			if c.Implied {
				s = "implied " + s
			}
			out = append(out, s)
		}
		return out, f.Rewrite
	}
	got, rewrite := claimed(Grep(ws), `{"pattern":"MARK","path":"notes"}`)
	want := []string{`{"path":"notes"}`, `{"path":"private.txt"}`, `implied read{"path":"notes"}`, `implied read{"path":"private.txt"}`}
	if !slices.Equal(got, want) {
		t.Errorf("claim = %q, want %q", got, want)
	}
	// The stamp of the claim is the one the tool checks.
	if out, err := call(t.Context(), Grep(ws), string(rewrite)); err != nil || !strings.Contains(out, "MARK") {
		t.Errorf("stamped grep = %q, %v", out, err)
	}
	for _, tool := range []agenttool.Tool{Glob(ws), LS(ws)} {
		got, _ := claimed(tool, `{"pattern":"*","path":"sub"}`)
		if !slices.Equal(got, []string{`{"path":"sub"}`}) {
			t.Errorf("%s claims %q, want its path alone", tool.Name(), got)
		}
	}
	if _, _, err := agenttool.FactsOf(t.Context(), Grep(ws), json.RawMessage(`{"pattern":"x","Include":"private.txt"}`)); err == nil {
		t.Error("an include in another case is claimed as none")
	}
}
