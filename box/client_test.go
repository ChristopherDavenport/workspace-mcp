package box

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agenttool/mcpclient"
	workspace "github.com/ChristopherDavenport/agentworkspace"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/connect"
	"github.com/ChristopherDavenport/workspace-mcp/handshake"
)

// connect.Box drives a box server over Dial, as a harness does, through either
// kind of client: a make, a copy of it, the copy's work brought back, and a
// refusal with its reason.
func TestABoxIsDrivenByItsClient(t *testing.T) {
	remote := func(t *testing.T, srv *Server) connect.Caller {
		r, err := connect.Dial(t.Context(), srv.Dial, connect.ConnectOptions{Name: "harness", Version: "test", Sets: askHarness})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { r.Close() })
		return r
	}
	mcp := func(t *testing.T, srv *Server) connect.Caller {
		// The dialer is the transport, dialed as the client connects.
		r, err := mcpclient.Connect(t.Context(), connect.Dialer(srv.Dial), mcpclient.WithRecords(handshake.MakerRecordNS), mcpclient.WithPrefix("mcp__work__"),
			mcpclient.WithClientOptions(sdk.ClientOptions{Capabilities: &sdk.ClientCapabilities{
				Experimental: handshake.WithAsked(nil, handshake.Asked{Sets: askHarness})}}))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { r.Close() })
		return connect.CallerOf(r)
	}
	for name, dial := range map[string]func(*testing.T, *Server) connect.Caller{"a remote": remote, "an MCP client": mcp} {
		t.Run(name, func(t *testing.T) {
			// With checks, the box has notes of its own to state.
			k := newPlacesKit(t, func(o *Options) { withChecks(t, o, goModuleWithTests()) })
			ctx := bounded(t)
			first := connect.NewBox(dial(t, k.srv))
			if _, err := first.Sweep(ctx); err != nil {
				t.Fatalf("Sweep: %v", err)
			}
			a, err := first.Make(ctx, connect.BoxMake{})
			if err != nil || a.ID == "" || a.Found {
				t.Fatalf("Make = %+v, %v", a, err)
			}
			// The place is the box's whole statement, not the maker's part alone.
			if len(a.Place.Notes) == 0 {
				t.Errorf("the place has no notes of the box's: %+v", a.Place)
			}
			second := connect.NewBox(dial(t, k.srv))
			b, err := second.Derive(ctx, connect.BoxDerive{From: a.ID})
			if err != nil {
				t.Fatalf("Derive: %v", err)
			}
			if kids, err := first.Derived(ctx, a.ID); err != nil || len(kids) != 1 || kids[0].ID != b.ID {
				t.Errorf("Derived = %+v, %v; want %s", kids, err, b.ID)
			}
			if back, err := second.Return(ctx); err != nil || !strings.Contains(back.Summary(), "held") {
				t.Errorf("Return = %+v, %v; want held work", back, err)
			}
			if _, err := first.Bring(ctx, b.ID, "copy"); err != nil {
				t.Errorf("Bring: %v", err)
			}
			_, err = second.Derive(ctx, connect.BoxDerive{From: "ffffffffffff"})
			if err == nil {
				t.Error("a second place was made in a session")
			}
			_, err = connect.NewBox(dial(t, k.srv)).Derive(ctx, connect.BoxDerive{From: "ffffffffffff"})
			if connect.Reason(err) != ReasonNotDerivable {
				t.Errorf("a copy of no place: %v, reason %q", err, connect.Reason(err))
			}
			if _, err := connect.NewBox(dial(t, k.srv)).Make(ctx, connect.BoxMake{Group: "site", Member: "web"}); err == nil || !strings.Contains(err.Error(), "group is not allowed") {
				t.Errorf("a make in a group, of a server that allows none: %v", err)
			}
			if _, err := connect.NewBox(dial(t, k.srv)).Make(ctx, connect.BoxMake{Mode: workspace.ModeRW}); err == nil {
				t.Error("mode rw was made of a server that does not allow it")
			}
			if _, err := first.Return(ctx); err != nil {
				t.Errorf("Return: %v", err)
			}
		})
	}
}

// gate is a transport that connects once it is let.
type gate struct {
	sdk.Transport
	entered, let chan struct{}
}

func (g gate) Connect(ctx context.Context) (sdk.Connection, error) {
	close(g.entered)
	<-g.let
	return g.Transport.Connect(ctx)
}

// A server closed while a session connects waits for it, and refuses it: nothing
// is left to make a place.
func TestACloseWhileASessionConnects(t *testing.T) {
	k := newPlacesKit(t, nil)
	client, server := sdk.NewInMemoryTransports()
	g := gate{server, make(chan struct{}), make(chan struct{})}
	connected, closed := make(chan error, 1), make(chan error, 1)
	go func() { _, err := k.srv.Connect(t.Context(), g); connected <- err }()
	<-g.entered
	go func() { closed <- k.srv.Close() }()
	for refused := false; !refused; {
		k.srv.mu.Lock()
		refused = k.srv.closed
		k.srv.mu.Unlock()
	}
	select {
	case err := <-closed:
		t.Errorf("the close did not wait for the session: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(g.let)
	if err := <-connected; !errors.Is(err, errClosed) {
		t.Errorf("the connect gave %v, want the server's being closed", err)
	}
	if err := <-closed; err != nil {
		t.Errorf("Close: %v", err)
	}
	if _, err := sdk.NewClient(&sdk.Implementation{Name: "late", Version: "1"}, nil).Connect(bounded(t), client, nil); err == nil {
		t.Error("a client connected to the closed server")
	}
}

// A session is its client's, not its context's: it answers after the context has
// ended, and a dial or a connect that comes to nothing leaves none.
func TestASessionLivesUntilItsClientCloses(t *testing.T) {
	k := newPlacesKit(t, nil)
	sessions := func() int {
		k.srv.mu.Lock()
		defer k.srv.mu.Unlock()
		return len(k.srv.served)
	}
	ctx, cancel := context.WithCancel(bounded(t))
	r, err := connect.Dial(ctx, k.srv.Dial, connect.ConnectOptions{Name: "harness", Version: "test"})
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	b := connect.NewBox(r)
	if _, err := b.Make(bounded(t), connect.BoxMake{}); err != nil {
		t.Errorf("Make after the connect's context ended: %v", err)
	}
	if _, err := b.Return(bounded(t)); err != nil {
		t.Errorf("Return: %v", err)
	}
	if _, err := k.srv.Dial(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := sessions(); n != 1 {
		t.Errorf("%d sessions after a dial nobody connected, want the first alone", n)
	}
	if _, err := connect.Dial(ctx, k.srv.Dial, connect.ConnectOptions{Name: "harness", Version: "test"}); err == nil {
		t.Error("a connect with an ended context succeeded")
	}
	r.Close()
	for end := time.Now().Add(10 * time.Second); sessions() > 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("%d sessions left", sessions())
		}
	}
}

// A closed server's dial says so, as the client connects.
func TestADialOfAClosedBoxFails(t *testing.T) {
	k := newPlacesKit(t, nil)
	if err := k.srv.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := connect.Dial(t.Context(), k.srv.Dial, connect.ConnectOptions{Name: "harness", Version: "test"}); !errors.Is(err, errClosed) {
		t.Errorf("err = %v, want the server's being closed", err)
	}
}
