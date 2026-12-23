package box

// The set for the harness, workspace-mcp/places. A session is served it, listed and offered,
// only when it asked for it by ID.

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/ChristopherDavenport/agenttool"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/connect"
	"github.com/ChristopherDavenport/workspace-mcp/handshake"
	"github.com/ChristopherDavenport/workspace-mcp/internal/bind"
	"github.com/ChristopherDavenport/workspace-mcp/offer"
	"github.com/ChristopherDavenport/workspace-mcp/tools"
	"github.com/ChristopherDavenport/workspace-mcp/toolset"
)

// clientAsking connects a client to srv in memory that asks for the harness sets with the
// IDs given, as ConnectOptions.Sets does.
func clientAsking(t *testing.T, srv *Server, sets ...string) *connect.Remote {
	t.Helper()
	st, ct := sdk.NewInMemoryTransports()
	if _, err := srv.Connect(context.Background(), st); err != nil {
		t.Fatal(err)
	}
	r, err := connect.Connect(context.Background(), ct, connect.ConnectOptions{Name: "client", Version: "test", Sets: sets})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	return r
}

func listedNames(t *testing.T, r *connect.Remote) []string {
	t.Helper()
	list, err := r.Tools(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tl := range list {
		names = append(names, tl.Name())
	}
	return names
}

// placesTools are the tools of the harness's set.
var placesTools = []string{toolDerive, toolReopen, toolBring, toolLand, toolDrop, toolDerived, toolSweep}

func TestAHarnessSetIsServedOnlyToASessionThatAskedForIt(t *testing.T) {
	for _, c := range []struct {
		name   string
		asks   []string
		served bool
	}{
		{"asking for nothing", nil, false},
		{"asking for the places set", askHarness, true},
		{"asking for a set the box has not", []string{"nobody/else"}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			k := newPlacesKit(t, nil)
			r := clientAsking(t, k.srv, c.asks...)
			if got := r.Serves(PlacesSetID); got != c.served {
				t.Errorf("Serves(places) = %v", got)
			}
			names := listedNames(t, r)
			for _, tool := range placesTools {
				if slices.Contains(names, tool) != c.served {
					t.Errorf("%s listed = %v, want %v (%v)", tool, !c.served, c.served, names)
				}
			}
			// What stays: the other tools of the sets that are not for the harness.
			for _, tool := range []string{toolMake, toolReturn, toolAbandon, toolStatus, toolDiscards, toolFetch} {
				if !slices.Contains(names, tool) {
					t.Errorf("%s is not listed (%v)", tool, names)
				}
			}
			cl := cli{t: t, r: r}
			cl.must(toolMake, `{}`)
			// The statement of the place does not name the set.
			p, err := r.Place(bounded(t))
			if err != nil || p == nil {
				t.Fatalf("the statement: %v, %v", p, err)
			}
			if raw, _ := json.Marshal(p); !c.served && strings.Contains(string(raw), PlacesSetID) {
				t.Errorf("the statement names the set: %s", raw)
			}
			if c.served {
				cl.must(toolSweep, `{}`)
			}
		})
	}
}

// A client that never heard of the ask (an older one, with no capabilities at all) gets the
// sets that are not for the harness, works, and is refused a harness tool in fixed words that
// name no set. The refusal is the server's, so it is read with a bare MCP client.
func TestAClientThatAsksForNothingIsRefusedAHarnessToolInFixedWords(t *testing.T) {
	k := newPlacesKit(t, nil)
	st, ct := sdk.NewInMemoryTransports()
	if _, err := k.srv.Connect(context.Background(), st); err != nil {
		t.Fatal(err)
	}
	cs, err := sdk.NewClient(&sdk.Implementation{Name: "old", Version: "1"}, nil).Connect(context.Background(), ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	ctx := bounded(t)
	off, err := handshake.OfferingFrom(cs.InitializeResult().Capabilities.Experimental)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range off.Sets {
		if s.Harness || s.ID == PlacesSetID {
			t.Errorf("the offering names the set %+v to a client that did not ask", s)
		}
	}
	for _, tl := range off.Tools {
		if slices.Contains(placesTools, tl.Name) {
			t.Errorf("the offering names the tool %+v", tl)
		}
	}
	listed := map[string]bool{}
	for tl, err := range cs.Tools(ctx, nil) {
		if err != nil {
			t.Fatal(err)
		}
		listed[tl.Name] = true
	}
	for _, name := range placesTools {
		if listed[name] {
			t.Errorf("%s is listed", name)
		}
		_, err := cs.CallTool(ctx, &sdk.CallToolParams{Name: name, Arguments: map[string]any{}})
		if err == nil || !strings.Contains(err.Error(), bind.ErrHidden.Error()) {
			t.Errorf("a call of %s: %v, want %q", name, err, bind.ErrHidden)
		}
		if err != nil && strings.Contains(err.Error(), "workspace-mcp/") {
			t.Errorf("the refusal of %s names a set: %v", name, err)
		}
	}
	// It works end to end: make, a status and a return.
	for _, tool := range []string{toolMake, toolStatus, toolReturn} {
		if !listed[tool] {
			t.Errorf("%s is not listed to an old client", tool)
		}
		res, err := cs.CallTool(ctx, &sdk.CallToolParams{Name: tool, Arguments: map[string]any{}})
		if err != nil || res.IsError {
			t.Errorf("%s: %v, %+v", tool, err, res)
		}
	}
}

// A place program's tool named as one of the box's own is refused at relay for every session,
// whichever harness sets it asked for, and the statement says so.
func TestARelayedToolNamedAsTheBoxsOwnIsRefusedAtRelay(t *testing.T) {
	m := newPlacesFake(t)
	own := []string{toolDerive, toolSweep, toolReopen, toolStatus}
	mkSet := func(toolset.Env) (toolset.Set, error) {
		var tl []agenttool.Tool
		for _, n := range own {
			tl = append(tl, agenttool.NewFunc(n, "relayed "+n, json.RawMessage(`{"type":"object","properties":{}}`),
				func(context.Context, agenttool.Call) (agenttool.Result, error) { return agenttool.Text("relayed"), nil }))
		}
		return toolset.Set{ID: "test/extra", Version: "1", Tools: tl}, nil
	}
	_, ws := localDir(t)
	inner, err := offer.NewServer(offer.ServeOptions{Name: "place", Version: "test", Processes: true},
		toolset.Env{Workspace: ws, Files: tools.NewFiles(ws)}, toolset.Standard(), mkSet)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { inner.Close() })
	m.inner = inner
	o := testOptions(m.fakeMaker)
	o.Maker = m
	o.Sets = []toolset.Builder{toolset.Standard(), mkSet}
	srv := newBox(t, o)
	for _, asks := range [][]string{nil, askHarness} {
		r := clientAsking(t, srv, asks...)
		names := listedNames(t, r)
		for _, n := range own {
			count := 0
			for _, x := range names {
				if x == n {
					count++
				}
			}
			served := slices.Contains(asks, PlacesSetID) || n == toolStatus
			if want := map[bool]int{true: 1, false: 0}[served]; count != want {
				t.Errorf("asking %v: %s is listed %d times, want %d (%v)", asks, n, count, want, names)
			}
		}
		cl := cli{t: t, r: r}
		cl.must(toolMake, `{}`)
		// The one that is listed is the box's own, not the relayed.
		if text, _ := cl.do(toolStatus, `{}`); strings.Contains(text, "relayed") {
			t.Errorf("status reached the relayed tool: %s", text)
		}
		p, err := r.Place(bounded(t))
		if err != nil || p == nil {
			t.Fatal(p, err)
		}
		if got := notesOf(p); !strings.Contains(got, "serves tools named as the box's own (") || !strings.Contains(got, "not relayed") {
			t.Errorf("asking %v: the statement says nothing of it: %s", asks, got)
		}
	}
}

func TestInProcessAskingServesOnlyTheAskedHarnessSets(t *testing.T) {
	env := toolset.Env{}
	harness := func(toolset.Env) (toolset.Set, error) {
		return toolset.Set{ID: "t/h", Version: "1", Harness: true, Tools: []agenttool.Tool{
			agenttool.NewFunc("secretive", "d", json.RawMessage(`{"type":"object","properties":{}}`),
				func(context.Context, agenttool.Call) (agenttool.Result, error) { return agenttool.Text("ok"), nil }),
		}}, nil
	}
	_, ws := localDir(t)
	env.Workspace = ws
	for _, c := range []struct {
		asks   []string
		served bool
	}{{nil, false}, {[]string{"t/h"}, true}, {[]string{"t/other"}, false}} {
		x, err := connect.InProcessAsking(c.asks, env, toolset.Standard(), harness)
		if err != nil {
			t.Fatal(err)
		}
		tl, _ := x.Tools(context.Background())
		found := slices.ContainsFunc(tl, func(t connect.Tool) bool { return t.Name() == "secretive" })
		if found != c.served {
			t.Errorf("asking %v: listed %v", c.asks, found)
		}
		_, err = x.Call(context.Background(), connect.Call{Tool: "secretive", Call: agenttool.Call{ID: "1", Args: json.RawMessage(`{}`)}})
		if c.served != (err == nil) || (err != nil && err.Error() != bind.ErrHidden.Error()) {
			t.Errorf("asking %v: a call gave %v", c.asks, err)
		}
		x.Close()
	}
}

// Over HTTP the ask is the same: a session that names the set is served it, one that does not
// is not, and a derive it sends is refused and changes nothing.
func TestOverHTTPAHarnessSetNeedsTheAsk(t *testing.T) {
	k := newHTTPKit(t, HTTPOptions{}, nil)
	id := got(t, k.mustDial(), toolMake, `{}`)
	for _, c := range []struct {
		name   string
		asks   []string
		served bool
	}{{"not asked", nil, false}, {"asked", askHarness, true}} {
		t.Run(c.name, func(t *testing.T) {
			r, err := connect.Connect(context.Background(), &sdk.StreamableClientTransport{
				Endpoint:   k.ts.URL,
				HTTPClient: &http.Client{Transport: headerTransport{http.Header{"Authorization": {"Bearer " + testToken}}}},
			}, connect.ConnectOptions{Name: "client", Version: "test", Sets: c.asks})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { r.Close() })
			if r.Serves(PlacesSetID) != c.served {
				t.Errorf("Serves = %v", r.Serves(PlacesSetID))
			}
			if c.served {
				cli{t: t, r: r}.must(toolDerive, `{"from":"`+id+`"}`)
				return
			}
			if _, err := r.Call(bounded(t), call(toolDerive, `{"from":"`+id+`"}`)); err == nil || len(k.m.ids()) != 0 {
				t.Errorf("derive for a session that did not ask: %v, %v", err, k.m.ids())
			}
		})
	}
}

// A harness set of the place's own program is not relayed: none of its tools is listed or
// callable in a box session, whether or not the session asks for harness sets.
func TestAHarnessSetOfThePlacesProgramIsNotRelayed(t *testing.T) {
	m := newPlacesFake(t)
	hset := func(toolset.Env) (toolset.Set, error) {
		tl := agenttool.NewFunc("program_only", "x", json.RawMessage(`{"type":"object","properties":{}}`),
			func(context.Context, agenttool.Call) (agenttool.Result, error) { return agenttool.Text("ran"), nil })
		return toolset.Set{ID: "test/program-harness", Version: "1", Harness: true, Tools: []agenttool.Tool{tl}}, nil
	}
	_, ws := localDir(t)
	inner, err := offer.NewServer(offer.ServeOptions{Name: "place", Version: "test", Processes: true},
		toolset.Env{Workspace: ws, Files: tools.NewFiles(ws)}, toolset.Standard(), hset)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { inner.Close() })
	m.inner = inner
	o := testOptions(m.fakeMaker)
	o.Maker = m
	o.Sets = []toolset.Builder{toolset.Standard(), hset}
	srv := newBox(t, o)
	for _, asks := range [][]string{nil, append([]string{"test/program-harness"}, askHarness...)} {
		r := clientAsking(t, srv, asks...)
		if r.Serves("test/program-harness") || slices.Contains(listedNames(t, r), "program_only") {
			t.Errorf("asking %v: the program's harness set is relayed", asks)
		}
		cli{t: t, r: r}.must(toolMake, `{}`) // the place connects: the listings agree
		st, ct := sdk.NewInMemoryTransports()
		if _, err := srv.Connect(context.Background(), st); err != nil {
			t.Fatal(err)
		}
		cs, err := sdk.NewClient(&sdk.Implementation{Name: "c", Version: "1"}, &sdk.ClientOptions{
			Capabilities: &sdk.ClientCapabilities{Experimental: handshake.WithAsked(nil, handshake.Asked{Sets: asks})},
		}).Connect(context.Background(), ct, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { cs.Close() })
		if _, err := cs.CallTool(bounded(t), &sdk.CallToolParams{Name: "program_only", Arguments: map[string]any{}}); err == nil {
			t.Errorf("asking %v: program_only was callable", asks)
		}
	}
}
