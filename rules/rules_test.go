package rules_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ChristopherDavenport/agentpolicy"
	"github.com/ChristopherDavenport/agenttool"
	"github.com/ChristopherDavenport/agentturn"
	"github.com/ChristopherDavenport/openresponses"

	"github.com/ChristopherDavenport/workspace-mcp/command"
	"github.com/ChristopherDavenport/workspace-mcp/connect"
	"github.com/ChristopherDavenport/workspace-mcp/language"
	"github.com/ChristopherDavenport/workspace-mcp/maker"
	"github.com/ChristopherDavenport/workspace-mcp/rules"
	"github.com/ChristopherDavenport/workspace-mcp/tools"
)

// served are the tools of a server over a directory with every set of it on.
func served(t *testing.T) map[string]agenttool.Tool {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module m\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	x, err := command.InProcess(t.Context(), command.ServeOptions{Dir: dir, Processes: true, Env: tools.DefaultEnv(nil),
		Language: []string{"go"}, EcosystemChecks: []string{"go"}}, command.Options{}, connect.ConnectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { x.Close() })
	set, err := connect.Bind(t.Context(), x)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]agenttool.Tool{}
	for _, b := range set.Tools() {
		out[b.Name()] = b.Adapter
	}
	return out
}

// Every tool that is served can be named with a specifier.
func TestEveryServedToolHasAMatcher(t *testing.T) {
	names := append(language.ToolNames(), maker.ToolMake, maker.ToolFetch, maker.ToolReturn, maker.ToolAbandon, maker.ToolDiscards, maker.ToolStatus, maker.ToolSweep)
	for name := range served(t) {
		names = append(names, name)
	}
	if len(names) < 25 {
		t.Errorf("only %q were looked at", names)
	}
	ms := rules.Matchers()
	for _, name := range names {
		if ms[name].Match == nil {
			t.Errorf("%s has no matcher", name)
		}
	}
	if got := rules.Matchers("bash", "other"); len(got) != 1 || got["bash"].Match == nil {
		t.Errorf("Matchers of bash and a name it does not know = %v", got)
	}
}

// A policy is built with no server there, and holds each part of a call the tool
// claims to touch.
func TestRulesOverServedTools(t *testing.T) {
	list := func(s string) []agentpolicy.Rule {
		r, err := agentpolicy.ParseRules(s)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	e, err := agentpolicy.Build(agentpolicy.Policy{
		Default: agentpolicy.Ask(),
		Allow:   list("bash(echo:*) read check(check:run:*) check(check:derived:go)"),
		Deny:    list("bash(rm:*) read(ci:.env) check(check:run:go)"),
	}, rules.Matchers())
	if err != nil {
		t.Fatal(err)
	}
	set := served(t)
	for _, tc := range []struct {
		tool, args string
		want       agentturn.ToolAction
	}{
		{"bash", `{"command":"echo a"}`, agentturn.Allow},
		{"bash", `{"command":"echo a; rm x"}`, agentturn.Block},
		{"bash", `{"command":"ls"}`, agentturn.Defer},
		{"read", `{"path":"a"}`, agentturn.Allow},
		{"read", `{"path":"./.ENV"}`, agentturn.Block},
		{"write", `{"path":"a","content":""}`, agentturn.Defer},
		{"check", `{"name":"go-test"}`, agentturn.Allow},
	} {
		d, err := e.Decide(context.Background(), agentturn.ToolCallInfo{
			Call: &openresponses.FunctionCall{CallID: "c", Name: tc.tool, Arguments: tc.args},
			Args: json.RawMessage(tc.args), Tool: set[tc.tool],
		})
		if err != nil || d.Action != tc.want {
			t.Errorf("%s %s = %+v, %v; want %v", tc.tool, tc.args, d, err, tc.want)
		}
	}
}

func TestSubjectAndPath(t *testing.T) {
	arg := func(k, v string) json.RawMessage { b, _ := json.Marshal(map[string]string{k: v}); return b }
	for _, tc := range []struct {
		spec, subject string
		want          bool
	}{
		{"a:*", "a:b", true}, {"a:*", "a:", true}, {"a:*", "ab", false}, {"a:*", "a", false},
		{"a", "a", true}, {"a", "a:b", false}, {"a*", "ab", false}, {"*", "a", false},
	} {
		if got := rules.Subject(tc.spec, arg("subject", tc.subject)); got != tc.want {
			t.Errorf("Subject(%q, %q) = %v", tc.spec, tc.subject, got)
		}
	}
	for _, tc := range []struct {
		spec, path string
		want       bool
	}{
		{"docs/**", "docs/a", true}, {".env", ".ENV", false}, {"ci:.env", ".ENV", true}, {"ci:*/.Env", "a/.env", true}, {"ci:.env", "env", false},
	} {
		if got := rules.Path(tc.spec, arg("path", tc.path)); got != tc.want {
			t.Errorf("Path(%q, %q) = %v", tc.spec, tc.path, got)
		}
	}
	// ci: takes the arguments as the glob without it does: a null path is "", and
	// the key is path spelled so.
	for _, tc := range []struct {
		spec, args string
		want       bool
	}{
		{"ci:*", `{"path":null}`, true},
		{"ci:**", `{"path":null}`, true},
		{"ci:.env", `{"Path":".env"}`, false},
		{"ci:Docs/**", `{"path":".env","Path":"docs/a"}`, false},
		{"ci:.env", `{"path":".env","Path":"docs/a"}`, true},
		{"ci:.env", `{"PATH":"a","path":".ENV"}`, true},
	} {
		if got := rules.Path(tc.spec, json.RawMessage(tc.args)); got != tc.want {
			t.Errorf("Path(%q, %s) = %v", tc.spec, tc.args, got)
		}
		if got := rules.Path(strings.TrimPrefix(tc.spec, "ci:"), json.RawMessage(tc.args)); tc.args == `{"path":null}` && got != tc.want {
			t.Errorf("Path without ci: of %s = %v", tc.args, got)
		}
	}
	for _, args := range []string{``, `{}`, `null`, `{"subject":1,"path":1}`, `[]`} {
		if rules.Subject("", json.RawMessage(args)) || rules.Path("ci:*", json.RawMessage(args)) || rules.Path("*", json.RawMessage(args)) {
			t.Errorf("%s matched", args)
		}
	}
}
