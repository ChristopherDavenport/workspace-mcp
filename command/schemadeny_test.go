package command

// The deny list over every tool the serving sets offer outside the box: standard, the check
// set in place, the language set, the maker offering and its fetch. No input or output schema
// property is named as a credential (secret, token, password, key, bearer, auth, credential;
// verifier is allowed). The box's own sets are checked in package box.

import (
	"context"
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"testing"

	workspace "github.com/ChristopherDavenport/agentworkspace"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/check"
	"github.com/ChristopherDavenport/workspace-mcp/handshake"
	lang "github.com/ChristopherDavenport/workspace-mcp/language"
	"github.com/ChristopherDavenport/workspace-mcp/maker"
	"github.com/ChristopherDavenport/workspace-mcp/offer"
	"github.com/ChristopherDavenport/workspace-mcp/tools"
	"github.com/ChristopherDavenport/workspace-mcp/toolset"
)

var denied = []string{"secret", "token", "password", "key", "bearer", "auth", "credential"}

var camel = regexp.MustCompile(`[a-z0-9][A-Z]`)

func credentialLike(name string) bool {
	spaced := camel.ReplaceAllStringFunc(name, func(s string) string { return s[:1] + "_" + s[1:] })
	for _, seg := range strings.FieldsFunc(strings.ToLower(spaced), func(r rune) bool { return r == '_' || r == '-' || r == ' ' }) {
		if slices.Contains(denied, strings.TrimSuffix(seg, "s")) || slices.Contains(denied, seg) {
			return true
		}
	}
	return false
}

func schemaProperties(schema any) []string {
	raw, err := json.Marshal(schema)
	if err != nil || string(raw) == "null" {
		return nil
	}
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return nil
	}
	var out []string
	var walk func(path string, v any)
	walk = func(path string, v any) {
		switch x := v.(type) {
		case map[string]any:
			if props, ok := x["properties"].(map[string]any); ok {
				for name, sub := range props {
					out = append(out, path+"."+name)
					walk(path+"."+name, sub)
				}
			}
			for k, sub := range x {
				if k != "properties" {
					walk(path, sub)
				}
			}
		case []any:
			for _, sub := range x {
				walk(path, sub)
			}
		}
	}
	walk("", v)
	return out
}

// deniedAllowed lists a property that looks like a credential and is not one, with the reason,
// by the tool's name and the property's path. The shipped tools need none.
var deniedAllowed = map[string]string{}

// noMaker is a workspace.Maker whose methods are never called: the maker offering's schemas are
// read from its tools, not run.
type noMaker struct{ workspace.Maker }

func TestNoSchemaOfTheServingSetsNamesACredential(t *testing.T) {
	ws, err := workspace.NewLocal(t.TempDir(), tools.DefaultEnv(nil))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ws.Close() })
	files := tools.NewFiles(ws)
	eng, err := check.NewInPlaceEngine(files, map[string]check.Check{
		"unit": {Plan: workspace.Plan{Run: []workspace.PlanCommand{{Argv: []string{"true"}}}}, Description: "a check"},
	}, check.InPlaceOptions{Dir: t.TempDir(), StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	prov, err := lang.New(lang.Options{Enabled: []string{"go"}})
	if err != nil {
		t.Fatal(err)
	}
	srv, err := offer.NewServer(offer.ServeOptions{Name: "t", Version: "1", Processes: true},
		toolset.Env{Workspace: ws, Files: files},
		toolset.Standard(),
		func(toolset.Env) (toolset.Set, error) { return eng.Set(), nil },
		prov.Builder(),
		maker.Set(noMaker{}), maker.FetchSet(noMaker{}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	st, ct := sdk.NewInMemoryTransports()
	ss, err := srv.Connect(context.Background(), st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ss.Close() })
	// The client asks for the maker's harness set, so that its schemas are listed too.
	cs, err := sdk.NewClient(&sdk.Implementation{Name: "c", Version: "1"}, &sdk.ClientOptions{
		Capabilities: &sdk.ClientCapabilities{Experimental: handshake.WithAsked(nil, handshake.Asked{Sets: []string{maker.SetID}})},
	}).Connect(context.Background(), ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	seen := map[string]bool{}
	for tl, err := range cs.Tools(context.Background(), nil) {
		if err != nil {
			t.Fatal(err)
		}
		seen[tl.Name] = true
		for _, schema := range []any{tl.InputSchema, tl.OutputSchema} {
			for _, p := range schemaProperties(schema) {
				if name := p[strings.LastIndex(p, ".")+1:]; credentialLike(name) && deniedAllowed[tl.Name+p] == "" {
					t.Errorf("a schema of %s has the property %s", tl.Name, p)
				}
			}
		}
	}
	for _, name := range []string{"read", "bash", "check", "check_status", "check_output", "definition", "fetch", "make", "sweep", "return"} {
		if !seen[name] {
			t.Errorf("the tool %s was not listed, so its schema was not checked (%v)", name, seen)
		}
	}
}
