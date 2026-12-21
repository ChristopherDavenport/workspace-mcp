package box

// The sets for the harness: derive and reissue (peer-place), sweep (place-sweep). A session is
// served them, listed and offered, only when it asked for them by ID.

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

func TestAHarnessSetIsServedOnlyToASessionThatAskedForIt(t *testing.T) {
	_, verifier := mintToken(t)
	for _, c := range []struct {
		name         string
		asks         []string
		peerPlace    bool // derive and reissue are served
		sweepServed  bool
		wantSetsLeft []string
	}{
		{"asking for nothing", nil, false, false, nil},
		{"asking for both", []string{PeerPlaceSetID, SweepSetID}, true, true, nil},
		{"asking for peer-place only", []string{PeerPlaceSetID}, true, false, nil},
		{"asking for sweep only", []string{SweepSetID}, false, true, nil},
		{"asking for a set the box has not", []string{"nobody/else"}, false, false, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			k := newPeerKit(t, nil)
			r := clientAsking(t, k.srv, c.asks...)
			if got := r.Serves(PeerPlaceSetID); got != c.peerPlace {
				t.Errorf("Serves(peer-place) = %v", got)
			}
			if got := r.Serves(SweepSetID); got != c.sweepServed {
				t.Errorf("Serves(place-sweep) = %v", got)
			}
			names := listedNames(t, r)
			for tool, served := range map[string]bool{toolDerive: c.peerPlace, toolReissue: c.peerPlace, toolSweep: c.sweepServed} {
				if slices.Contains(names, tool) != served {
					t.Errorf("%s listed = %v, want %v (%v)", tool, !served, served, names)
				}
			}
			// What stays: the other tools of the sets that are not for the harness.
			for _, tool := range []string{toolMake, toolReturn, toolAbandon, toolStatus, toolDiscards, toolDrop, toolBring, toolDerived, toolFetch} {
				if !slices.Contains(names, tool) {
					t.Errorf("%s is not listed (%v)", tool, names)
				}
			}
			cl := &psession{cli: cli{t: t, r: r}}
			cl.must(toolMake, `{}`)
			// The statement of the place names neither set.
			p, err := r.Place(bounded(t))
			if err != nil || p == nil {
				t.Fatalf("the statement: %v, %v", p, err)
			}
			raw, _ := json.Marshal(p)
			if !c.peerPlace || !c.sweepServed {
				for _, name := range []string{PeerPlaceSetID, SweepSetID} {
					if strings.Contains(string(raw), name) {
						t.Errorf("the statement names %s: %s", name, raw)
					}
				}
			}
			if c.peerPlace {
				text, isErr := cl.do(toolDerive, `{"verifier":"`+verifier+`"}`)
				if isErr {
					t.Fatalf("derive: %s", text)
				}
			}
			if c.sweepServed {
				if text, isErr := cl.do(toolSweep, `{}`); isErr {
					t.Errorf("sweep: %s", text)
				}
			}
			if !c.peerPlace && len(k.m.ids()) != 0 {
				t.Errorf("a place was derived for a session that did not ask: %v", k.m.ids())
			}
		})
	}
}

// A client that never heard of the ask (an older one, with no capabilities at all) gets the
// sets that are not for the harness, works, and is refused a harness tool in fixed words that
// name no set. The refusal is the server's, so it is read with a bare MCP client.
func TestAClientThatAsksForNothingIsRefusedAHarnessToolInFixedWords(t *testing.T) {
	k := newPeerKit(t, nil)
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
		if s.Harness || s.ID == PeerPlaceSetID || s.ID == SweepSetID {
			t.Errorf("the offering names the set %+v to a client that did not ask", s)
		}
	}
	for _, tl := range off.Tools {
		if slices.Contains([]string{toolDerive, toolReissue, toolSweep}, tl.Name) {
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
	for _, name := range []string{toolDerive, toolReissue, toolSweep} {
		if listed[name] {
			t.Errorf("%s is listed", name)
		}
		_, err := cs.CallTool(ctx, &sdk.CallToolParams{Name: name, Arguments: map[string]any{}})
		if err == nil || !strings.Contains(err.Error(), bind.ErrHidden.Error()) {
			t.Errorf("a call of %s: %v, want %q", name, err, bind.ErrHidden)
		}
		if err != nil && (strings.Contains(err.Error(), "peer-place") || strings.Contains(err.Error(), "sweep set") || strings.Contains(err.Error(), "workspace-mcp/")) {
			t.Errorf("the refusal of %s names a set: %v", name, err)
		}
	}
	if len(k.m.ids()) != 0 {
		t.Errorf("a refused derive made a place: %v", k.m.ids())
	}
	// It works end to end: make, a status, and the lifecycle tools that are not for the harness.
	for _, tool := range []string{toolMake, toolStatus, toolDrop, toolBring, toolReturn} {
		if !listed[tool] {
			t.Errorf("%s is not listed to an old client", tool)
		}
	}
	for _, c := range []struct {
		tool, args string
		wantErr    string
	}{
		{toolMake, `{}`, ""},
		{toolStatus, `{}`, ""},
		{toolDrop, `{"handle":"p9"}`, "no derived place"},
		{toolBring, `{"handle":"p9"}`, "no derived place"},
		{toolReturn, `{}`, ""},
	} {
		res, err := cs.CallTool(ctx, &sdk.CallToolParams{Name: c.tool, Arguments: json.RawMessage(c.args)})
		text := ""
		if res != nil {
			for _, ct := range res.Content {
				if tc, ok := ct.(*sdk.TextContent); ok {
					text += tc.Text
				}
			}
		}
		if err != nil {
			text += err.Error()
		}
		failed := err != nil || (res != nil && res.IsError)
		if (c.wantErr == "") == failed || (c.wantErr != "" && !strings.Contains(text, c.wantErr)) {
			t.Errorf("%s: %q (failed %v), want an error containing %q", c.tool, text, failed, c.wantErr)
		}
	}
}

// A place program's tool named as one of the box's own is refused at relay for every session,
// whichever harness sets it asked for, and the statement says so.
func TestARelayedToolNamedAsTheBoxsOwnIsRefusedAtRelay(t *testing.T) {
	m := newPeerFake(t)
	own := []string{toolDerive, toolSweep, toolReissue, toolStatus}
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
			served := slices.Contains(asks, PeerPlaceSetID) && (n == toolDerive || n == toolReissue) ||
				slices.Contains(asks, SweepSetID) && n == toolSweep || n == toolStatus
			if want := map[bool]int{true: 1, false: 0}[served]; count != want {
				t.Errorf("asking %v: %s is listed %d times, want %d (%v)", asks, n, count, want, names)
			}
		}
		cl := &psession{cli: cli{t: t, r: r}}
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

// ConnectDerived opens a place without asking anything of the sets.
func TestInProcessAskingServesOnlyTheAskedHarnessSets(t *testing.T) {
	k := newPeerKit(t, nil)
	_ = k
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

// Over HTTP the ask is the same: a session that names the sets is served them, one that
// does not is not, and a derive it sends is refused and changes nothing.
func TestOverHTTPAHarnessSetNeedsTheAsk(t *testing.T) {
	k := newHTTPKit(t, HTTPOptions{}, nil)
	_, verifier := mintToken(t)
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
			if r.Serves(PeerPlaceSetID) != c.served || r.Serves(SweepSetID) != c.served {
				t.Errorf("Serves = %v, %v", r.Serves(PeerPlaceSetID), r.Serves(SweepSetID))
			}
			cl := &psession{cli: cli{t: t, r: r}}
			cl.must(toolMake, `{}`)
			if c.served {
				cl.must(toolDerive, `{"verifier":"`+verifier+`"}`)
				return
			}
			res, err := r.Call(bounded(t), call(toolDerive, `{"verifier":"`+verifier+`"}`))
			_ = res
			if err == nil && len(k.m.ids()) != 0 {
				t.Errorf("derive made a place for a session that did not ask")
			}
			if len(k.m.ids()) != 0 {
				t.Errorf("a place was derived: %v", k.m.ids())
			}
		})
	}
}

// A harness set of the place's own program is not relayed: none of its tools is listed or
// callable in a box session, whether or not the session asks for harness sets.
func TestAHarnessSetOfThePlacesProgramIsNotRelayed(t *testing.T) {
	m := newPeerFake(t)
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
		(&psession{cli: cli{t: t, r: r}}).must(toolMake, `{}`) // the place connects: the listings agree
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
