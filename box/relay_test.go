package box

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agenttool"
	workspace "github.com/ChristopherDavenport/agentworkspace"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/connect"
	"github.com/ChristopherDavenport/workspace-mcp/offer"
	"github.com/ChristopherDavenport/workspace-mcp/tools"
	"github.com/ChristopherDavenport/workspace-mcp/toolset"
)

// bounded is the test's context, which ends with the test and after 30
// seconds at most.
func bounded(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// localDir is a fresh directory and a workspace over it, closed when the
// test ends.
func localDir(t *testing.T) (string, workspace.Workspace) {
	t.Helper()
	dir := t.TempDir()
	ws, err := workspace.NewLocal(dir, tools.DefaultEnv(nil))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ws.Close() })
	return dir, ws
}

// connectIn serves srv in memory and connects a client to it. The session
// and the client are closed when the test ends.
func connectIn(t *testing.T, srv *offer.Server) *connect.Remote {
	t.Helper()
	st, ct := sdk.NewInMemoryTransports()
	ss, err := srv.Connect(context.Background(), st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ss.Close() })
	r, err := connect.Connect(context.Background(), ct, connect.ConnectOptions{Name: "box", Version: "test", Sets: askHarness})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	return r
}

// placeOffering is a place's offering in process: the standard set over a
// fresh directory, connected in memory. Its executor is the returned remote.
func placeOffering(t *testing.T) (string, *connect.Remote) {
	t.Helper()
	dir, ws := localDir(t)
	srv, err := offer.NewServer(offer.ServeOptions{Name: "place", Version: "test"},
		toolset.Env{Workspace: ws, Files: tools.NewFiles(ws)}, toolset.Standard())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	return dir, connectIn(t, srv)
}

// relayServer is the box's relay of the standard set, served in memory over
// a placeholder directory (part 2b replaces it), and connected to. It
// returns the relay's executor, the client, and the placeholder directory.
func relayServer(t *testing.T) (*lazy, *connect.Remote, string) {
	t.Helper()
	rel, err := newRelay([]toolset.Builder{toolset.Standard()}, tools.DefaultMaxRead)
	if err != nil {
		t.Fatal(err)
	}
	l := rel.lazy()
	dir, ws := localDir(t)
	srv, err := offer.NewServer(offer.ServeOptions{Name: "box", Version: "test"},
		toolset.Env{Workspace: ws, Files: tools.NewFiles(ws)}, rel.builders(l)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	return l, connectIn(t, srv), dir
}

// stamped is c as a decision would run it: the arguments of its facts
// claim when the claim rewrites them (the stamp), else c's own.
func stamped(t *testing.T, x connect.Executor, c connect.Call) connect.Call {
	t.Helper()
	f, err := x.Facts(bounded(t), c)
	if err != nil {
		t.Fatalf("facts of %s: %v", c.Tool, err)
	}
	if f.Rewrite != nil {
		c.Args = f.Rewrite
	}
	return c
}

// call is a call of tool with args, with the id the decision gives it.
func call(tool, args string) connect.Call {
	return connect.Call{Tool: tool, Call: agenttool.Call{ID: tool + "-call", Args: json.RawMessage(args)}}
}

func TestTheRelayListsThePlaceOfferingsTools(t *testing.T) {
	_, inner := placeOffering(t)
	_, client, _ := relayServer(t)
	want, err := inner.Tools(bounded(t))
	if err != nil {
		t.Fatal(err)
	}
	got, err := client.Tools(bounded(t))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(want) {
		t.Fatalf("%d tools, want %d", len(got), len(want))
	}
	for i := range want {
		g, w := got[i], want[i]
		gd, _ := json.Marshal(g.Definition)
		wd, _ := json.Marshal(w.Definition)
		g.Definition, w.Definition = nil, nil
		if !reflect.DeepEqual(g, w) || string(gd) != string(wd) {
			t.Errorf("tool %d: got %+v %s, want %+v %s", i, g, gd, w, wd)
		}
	}
	if !reflect.DeepEqual(client.Sets(), inner.Sets()) {
		t.Errorf("sets %v, want %v", client.Sets(), inner.Sets())
	}
}

func TestARelayedCallBeforeAttachFailsWithNoPlace(t *testing.T) {
	_, client, _ := relayServer(t)
	const want = "no place: call make first"
	read := call("read", `{"path":"notes.txt"}`)
	res, err := client.Call(bounded(t), read)
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("call gave %+v, %v; want an error containing %q", res, err, want)
	}
	if _, err := client.Facts(bounded(t), read); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("facts gave %v; want an error containing %q", err, want)
	}
}

func TestARelayedCallRunsInThePlace(t *testing.T) {
	l, client, outerDir := relayServer(t)
	innerDir, inner := placeOffering(t)
	if err := l.attach(inner); err != nil {
		t.Fatal(err)
	}
	write := stamped(t, client, call("write", `{"path":"notes.txt","content":"hello"}`))
	if res, err := client.Call(bounded(t), write); err != nil {
		t.Fatalf("write: %+v, %v", res, err)
	}
	got, err := os.ReadFile(filepath.Join(innerDir, "notes.txt"))
	if err != nil || string(got) != "hello" {
		t.Errorf("the place's file = %q, %v; want hello", got, err)
	}
	if _, err := os.Stat(filepath.Join(outerDir, "notes.txt")); !os.IsNotExist(err) {
		t.Errorf("the placeholder directory has the file: %v", err)
	}
	res, err := client.Call(bounded(t), stamped(t, client, call("read", `{"path":"notes.txt"}`)))
	if err != nil || !strings.Contains(res.Output.String(), "hello") {
		t.Errorf("read back: %+v, %v", res, err)
	}
}

func TestARelayedFactsClaimIsThePlaces(t *testing.T) {
	l, client, _ := relayServer(t)
	_, inner := placeOffering(t)
	if err := l.attach(inner); err != nil {
		t.Fatal(err)
	}
	c := call("write", `{"path":"notes.txt","content":"hello"}`)
	got, err := client.Facts(bounded(t), c)
	if err != nil {
		t.Fatalf("relayed facts: %v", err)
	}
	want, err := inner.Facts(bounded(t), c)
	if err != nil {
		t.Fatalf("place facts: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("relayed claim %+v, want the place's %+v", got, want)
	}
	claim, _ := json.Marshal(got)
	if !strings.Contains(string(claim), "notes.txt") || !strings.Contains(string(got.Rewrite), "stamp") {
		t.Errorf("claim %s does not name the file and its stamp", claim)
	}
}

func TestDetachFailsCallsAgain(t *testing.T) {
	l, client, _ := relayServer(t)
	_, inner := placeOffering(t)
	const want = "no place: call make first"
	read := call("read", `{"path":"notes.txt"}`)
	if err := l.attach(inner); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Facts(bounded(t), read); err != nil {
		t.Fatalf("facts while attached: %v", err)
	}
	l.detach()
	if _, err := client.Facts(bounded(t), read); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("facts after detach gave %v; want an error containing %q", err, want)
	}
	if _, err := client.Call(bounded(t), read); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("call after detach gave %v; want an error containing %q", err, want)
	}
}

func TestASecondAttachIsRefused(t *testing.T) {
	l, _, _ := relayServer(t)
	_, first := placeOffering(t)
	_, second := placeOffering(t)
	if err := l.attach(first); err != nil {
		t.Fatal(err)
	}
	if err := l.attach(second); err == nil {
		t.Error("a second attach was accepted")
	}
	l.detach()
	if err := l.attach(second); err == nil {
		t.Error("an attach after detach was accepted: a session makes one place")
	}
}
