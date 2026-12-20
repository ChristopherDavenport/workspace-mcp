package handshake

import (
	"encoding/json"
	"errors"
	"maps"
	"reflect"
	"strings"
	"testing"

	"github.com/ChristopherDavenport/agentworkspace/mcpworkspace/wire"
)

// full is an offering with every field set, so a round trip reaches each
// one.
func full() Offering {
	return Offering{
		Version:    Version,
		Descriptor: Descriptor{Kind: "local", Ref: "ref", Host: "host", Instance: "instance", Root: "/work"},
		Project:    "project",
		Sets:       []SetID{{ID: "workspace-mcp/standard", Version: "1"}, {ID: "dax/notes", Version: "2"}},
		Tools: []Tool{
			{Name: "read", Set: "workspace-mcp/standard", ReadOnly: true, Facts: true, Strict: true},
			{Name: "notes", Set: "dax/notes"},
		},
		Files:        &Files{URITemplate: "example:///{op}{?path}"},
		Start:        &wire.Bounds{MaxProcesses: 8, MaxWriteBytes: 16, MaxReadBytes: 32},
		Servers:      true,
		MaxReadBytes: 1048576,
		Box:          json.RawMessage(`{"profile":"p"}`),
	}
}

// TestKeysArePinned checks the keys and the version a client and a
// server agree on by name.
func TestKeysArePinned(t *testing.T) {
	for _, c := range []struct {
		name, got, want string
	}{
		{name: "Key", got: Key, want: "io.github.christopherdavenport.workspace/offering"},
		{name: "OldKey", got: OldKey, want: "io.github.christopherdavenport.dax/executor"},
	} {
		if c.got != c.want {
			t.Errorf("%s = %q, want %q", c.name, c.got, c.want)
		}
	}
	if Version != 1 {
		t.Errorf("Version = %d, want 1", Version)
	}
}

// TestOfferingRoundTrip checks an offering put into an initialize result
// comes back equal, both as the value a server set and through the JSON
// a client decodes into a map: the shape go-sdk hands a client.
func TestOfferingRoundTrip(t *testing.T) {
	for _, c := range []struct {
		name string
		o    Offering
	}{
		{name: "full", o: full()},
		{name: "minimal", o: Offering{Version: Version, Descriptor: Descriptor{Kind: "local", Root: "/"}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			exp := WithOffering(nil, c.o)
			got, err := OfferingFrom(exp)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, c.o) {
				t.Errorf("read back\n%+v\nwant\n%+v", got, c.o)
			}
			raw, err := json.Marshal(exp)
			if err != nil {
				t.Fatal(err)
			}
			var decoded map[string]any
			if err := json.Unmarshal(raw, &decoded); err != nil {
				t.Fatal(err)
			}
			got, err = OfferingFrom(decoded)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, c.o) {
				t.Errorf("read back through JSON\n%+v\nwant\n%+v", got, c.o)
			}
		})
	}
}

// TestAskedRoundTrip checks a client's ask comes back equal, through the
// JSON a server decodes, and that an absent ask reads as not asked.
func TestAskedRoundTrip(t *testing.T) {
	want := Asked{MaxReadBytes: 4096, Box: json.RawMessage(`{"profile":"p"}`)}
	exp := WithAsked(nil, want)
	raw, err := json.Marshal(exp)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		exp  map[string]any
	}{
		{name: "value", exp: exp},
		{name: "through JSON", exp: decoded},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, ok, err := AskedFrom(c.exp)
			if err != nil || !ok {
				t.Fatalf("AskedFrom = %v, %v, %v; want the ask", got, ok, err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("read back %+v, want %+v", got, want)
			}
		})
	}
	if got, ok, err := AskedFrom(map[string]any{"other": 1}); ok || err != nil || !reflect.DeepEqual(got, Asked{}) {
		t.Errorf("AskedFrom with no ask = %+v, %v, %v; want none", got, ok, err)
	}
}

// TestWithDoesNotChangeTheMap checks the helpers copy the capabilities
// they are given, as dax's withCapability does, so a caller's map is
// its own.
func TestWithDoesNotChangeTheMap(t *testing.T) {
	exp := map[string]any{"other": "kept"}
	before := maps.Clone(exp)
	_ = WithOffering(exp, full())
	_ = WithAsked(exp, Asked{MaxReadBytes: 1})
	if !reflect.DeepEqual(exp, before) {
		t.Errorf("the helpers changed the map: %v, was %v", exp, before)
	}
}

// TestJSONNames pins the JSON of a full offering and of an ask to a
// golden literal, so a renamed field fails here and not in a client that
// no longer reads it.
func TestJSONNames(t *testing.T) {
	const offering = `{"version":1,"descriptor":{"kind":"local","ref":"ref","host":"host","instance":"instance","root":"/work"},` +
		`"project":"project","sets":[{"id":"workspace-mcp/standard","version":"1"},{"id":"dax/notes","version":"2"}],` +
		`"tools":[{"name":"read","set":"workspace-mcp/standard","readOnly":true,"facts":true,"strict":true},{"name":"notes","set":"dax/notes"}],` +
		`"files":{"uriTemplate":"example:///{op}{?path}"},"start":{"maxProcesses":8,"maxWriteBytes":16,"maxReadBytes":32},` +
		`"servers":true,"maxReadBytes":1048576,"box":{"profile":"p"}}`
	got, err := json.Marshal(full())
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != offering {
		t.Errorf("offering JSON\n%s\nwant\n%s", got, offering)
	}
	const asked = `{"maxReadBytes":4096,"box":{"profile":"p"}}`
	got, err = json.Marshal(Asked{MaxReadBytes: 4096, Box: json.RawMessage(`{"profile":"p"}`)})
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != asked {
		t.Errorf("asked JSON %s, want %s", got, asked)
	}
}

// TestOfferingErrors checks the two refusals a reader gives: a server
// that offers only the old key, and one that offers neither key. A value
// of another version, or one that is not an offering, is refused too.
func TestOfferingErrors(t *testing.T) {
	for _, c := range []struct {
		name string
		exp  map[string]any
		want error
		text string
	}{
		{name: "old key only", exp: map[string]any{OldKey: map[string]any{"version": 1}}, want: ErrOldExecutor},
		{name: "neither key", exp: map[string]any{"other": 1}, want: ErrNoOffering},
		{name: "nil", exp: nil, want: ErrNoOffering},
		{name: "another version", exp: map[string]any{Key: Offering{Version: 2}}, text: "version 2; this client reads version 1"},
		{name: "not an offering", exp: map[string]any{Key: "one"}, text: Key},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, err := OfferingFrom(c.exp)
			if err == nil {
				t.Fatal("no error")
			}
			if c.want != nil && !errors.Is(err, c.want) {
				t.Errorf("err = %v, want %v", err, c.want)
			}
			if c.text != "" && !strings.Contains(err.Error(), c.text) {
				t.Errorf("err = %v, want it to say %q", err, c.text)
			}
		})
	}
	if !strings.Contains(ErrOldExecutor.Error(), "upgrade it") {
		t.Errorf("ErrOldExecutor = %q, want it to say to upgrade", ErrOldExecutor)
	}
}

// A set for the harness is marked on its entry, and a client names the harness sets it
// asks for; both members are left out of the JSON when empty, so an old server's or
// client's value is unchanged and each side ignores what it does not know.
func TestHarnessSetsAreMarkedAndAskedFor(t *testing.T) {
	plain, err := json.Marshal(SetID{ID: "a/b", Version: "1"})
	if err != nil || strings.Contains(string(plain), "harness") {
		t.Errorf("an unmarked set: %s, %v", plain, err)
	}
	marked, _ := json.Marshal(SetID{ID: "a/b", Version: "1", Harness: true})
	if !strings.Contains(string(marked), `"harness":true`) {
		t.Errorf("a marked set: %s", marked)
	}
	none, _ := json.Marshal(Asked{MaxReadBytes: 5})
	if strings.Contains(string(none), "sets") {
		t.Errorf("an ask of no sets: %s", none)
	}
	exp := WithAsked(nil, Asked{Sets: []string{"a/b", "c/d"}})
	a, ok, err := AskedFrom(exp)
	if err != nil || !ok || !a.AsksSet("a/b") || !a.AsksSet("c/d") || a.AsksSet("e/f") {
		t.Errorf("the ask read back: %+v, %v, %v", a, ok, err)
	}
	// An older client's ask has no sets: it asks for none.
	old, ok, err := AskedFrom(map[string]any{Key: map[string]any{"maxReadBytes": 7}})
	if err != nil || !ok || old.AsksSet("a/b") || old.MaxReadBytes != 7 {
		t.Errorf("an older ask: %+v, %v, %v", old, ok, err)
	}
	// An older reader of an offering: the unknown member is ignored by a struct without it.
	var legacy struct {
		ID      string `json:"id"`
		Version string `json:"version"`
	}
	if err := json.Unmarshal(marked, &legacy); err != nil || legacy.ID != "a/b" {
		t.Errorf("a reader that does not know the mark: %+v, %v", legacy, err)
	}
	o := Offering{Sets: []SetID{{ID: "a/b", Version: "1", Harness: true}}}
	if !o.Serves("a/b") || o.Serves("c/d") {
		t.Errorf("Serves: %v %v", o.Serves("a/b"), o.Serves("c/d"))
	}
}
