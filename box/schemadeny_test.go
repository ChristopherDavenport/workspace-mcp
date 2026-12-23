package box

// A tripwire: no tool's input or output schema names a property that looks like
// a credential. It cannot see free text, and it is a list of names, so it is only a tripwire for
// a tool that grows a token argument or result.

import (
	"context"
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"testing"

	workspace "github.com/ChristopherDavenport/agentworkspace"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// denied are the segments of a property name that mark a credential. A name is split at `_`,
// `-` and a lower-to-upper camel change, and a plural counts as its singular.
var denied = []string{"secret", "token", "password", "key", "bearer", "auth", "credential"}

var camel = regexp.MustCompile(`[a-z0-9][A-Z]`)

// credentialLike says a property name has a denied segment.
func credentialLike(name string) bool {
	spaced := camel.ReplaceAllStringFunc(name, func(s string) string { return s[:1] + "_" + s[1:] })
	for _, seg := range strings.FieldsFunc(strings.ToLower(spaced), func(r rune) bool { return r == '_' || r == '-' || r == ' ' }) {
		if slices.Contains(denied, strings.TrimSuffix(seg, "s")) || slices.Contains(denied, seg) {
			return true
		}
	}
	return false
}

// schemaProperties are the property names of a JSON schema, at every depth, with their paths.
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

// deniedAllowed is the explicit list of property names that look like a credential and are not
// one, each with its reason; the key is the tool's name and the property's path. None is needed
// for the box's sets.
var deniedAllowed = map[string]string{}

// schemaSvc is the places-and-check maker with services, so that the three service tools are
// offered.
type schemaSvc struct{ *peerCheck }

func (m schemaSvc) Services(context.Context, string) ([]workspace.ServiceStatus, error) {
	return []workspace.ServiceStatus{{Name: "db"}}, nil
}

func (m schemaSvc) ServiceLogs(context.Context, string, string, workspace.ServiceLogOptions) (workspace.ServiceLog, error) {
	return workspace.ServiceLog{}, nil
}

func (m schemaSvc) RestartService(context.Context, string, string) (workspace.ServiceStatus, error) {
	return workspace.ServiceStatus{}, nil
}

func TestNoSchemaOfTheBoxNamesACredential(t *testing.T) {
	// A box with checks, places and services, as a client that asks for nothing sees it (the
	// schemas it lists, input and output) and as one that asks for the harness set sees it.
	k := newPlacesKit(t, func(o *Options) {
		o.Maker = schemaSvc{withChecks(t, o, goModule())}
		o.Services = Services{Read: goodReader(nil), Caps: workspace.ServiceCaps{AnyImage: true}}
	})
	st, ct := sdk.NewInMemoryTransports()
	if _, err := k.srv.Connect(bounded(t), st); err != nil {
		t.Fatal(err)
	}
	cs, err := sdk.NewClient(&sdk.Implementation{Name: "c", Version: "1"}, nil).Connect(bounded(t), ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	checkSchemas(t, cs)

	r := clientAsking(t, k.srv, askHarness...)
	list, err := r.Tools(bounded(t))
	if err != nil {
		t.Fatal(err)
	}
	served := map[string]bool{}
	for _, tl := range list {
		served[tl.Name()] = true
		for _, p := range schemaProperties(tl.Definition.Parameters) {
			if name := p[strings.LastIndex(p, ".")+1:]; credentialLike(name) && deniedAllowed[tl.Name()+p] == "" {
				t.Errorf("the schema of %s has the property %s", tl.Name(), p)
			}
		}
	}
	for _, name := range []string{toolDerive, toolReopen, toolSweep, "check", toolBring, toolServices, toolServiceLogs, toolServiceRestart} {
		if !served[name] {
			t.Errorf("%s was not served to the asking client, so its schema was not checked", name)
		}
	}
}

// checkSchemas is the deny list over the tools a bare client lists, input and output.
func checkSchemas(t *testing.T, cs *sdk.ClientSession) {
	t.Helper()
	n := 0
	for tl, err := range cs.Tools(bounded(t), nil) {
		if err != nil {
			t.Fatal(err)
		}
		n++
		for _, schema := range []any{tl.InputSchema, tl.OutputSchema} {
			for _, p := range schemaProperties(schema) {
				name := p[strings.LastIndex(p, ".")+1:]
				if credentialLike(name) && deniedAllowed[tl.Name+p] == "" {
					t.Errorf("a schema of %s has the property %s", tl.Name, p)
				}
			}
		}
	}
	if n == 0 {
		t.Fatal("no tool was listed")
	}
}

func TestTheDenyListSeesAndAllowsWhatItShould(t *testing.T) {
	for name, want := range map[string]bool{
		"secret": true, "Secret": true, "token": true, "tokenFile": true, "token_file": true, "api-key": true,
		"apiKey": true, "password": true, "bearer": true, "auth": true, "credential": true, "credentials": true,
		"handle": false, "keyword": false, "monkey": false, "authority": false, "path": false,
	} {
		if got := credentialLike(name); got != want {
			t.Errorf("%q: %v, want %v", name, got, want)
		}
	}
	got := schemaProperties(map[string]any{"type": "object", "properties": map[string]any{"a": map[string]any{"properties": map[string]any{"tokenValue": map[string]any{}}}}})
	if !slices.Contains(got, ".a.tokenValue") {
		t.Errorf("nested properties: %v", got)
	}
}
