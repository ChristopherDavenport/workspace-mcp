package box

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agenttool"
	workspace "github.com/ChristopherDavenport/agentworkspace"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/connect"
	"github.com/ChristopherDavenport/workspace-mcp/toolset"
)

// outcome is what a call answered.
type outcome struct {
	res agenttool.Result
	err error
}

// callAsync calls tool on r in the background, taking no task, so the call
// answers when the tool ends. Its outcome comes on the channel it returns.
func callAsync(t *testing.T, r *connect.Remote, tool, args string) <-chan outcome {
	t.Helper()
	ctx := agenttool.ContextWithTasks(bounded(t), nil)
	c := stamped(t, r, call(tool, args))
	out := make(chan outcome, 1)
	go func() {
		res, err := r.Call(ctx, c)
		out <- outcome{res, err}
	}()
	return out
}

// await reads the next value of ch, failing the test if none comes in 30
// seconds. what names the wait for the failure message.
func await[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(30 * time.Second):
		t.Fatalf("%s did not happen", what)
	}
	var zero T
	return zero
}

// quiet is the time a test gives a call to show it is still blocked.
const quiet = 100 * time.Millisecond

func TestReturnsDoNotOverlapAndTheSessionEndWaitsForThem(t *testing.T) {
	m := newFakeMaker(t)
	m.returnHook = newHook()
	srv := newBox(t, testOptions(m))
	r := client(t, srv)
	ans, err := mk(t, r, `{}`)
	if err != nil {
		t.Fatalf("make: %v", err)
	}
	ret := callAsync(t, r, toolReturn, "{}")
	await(t, m.returnHook.entered, "the return reaching the maker")
	// The client closes while the return is blocked: the session's end must
	// wait for the return, so the server's close does not finish yet.
	if err := r.Close(); err != nil {
		t.Fatalf("closing the client: %v", err)
	}
	closed := make(chan error, 1)
	go func() { closed <- srv.Close() }()
	select {
	case <-closed:
		t.Fatal("Close returned while the return was still running")
	case <-time.After(quiet):
	}
	close(m.returnHook.release)
	if err := await(t, closed, "the server's close"); err != nil {
		t.Errorf("closing the server: %v", err)
	}
	await(t, ret, "the blocked return's answer")
	if got := m.maxReturning.Load(); got != 1 {
		t.Errorf("at most %d Return calls ran at once; want 1", got)
	}
	if _, returned, _ := m.recorded(); len(returned) != 1 || returned[0] != ans.Made.ID {
		t.Errorf("the maker returned %v; want [%s] once", returned, ans.Made.ID)
	}
}

func TestReturnAndAbandonAtOnceMakeOneMakerCall(t *testing.T) {
	m := newFakeMaker(t)
	m.returnHook = newHook()
	srv := newBox(t, testOptions(m))
	r := client(t, srv)
	if _, err := mk(t, r, `{}`); err != nil {
		t.Fatalf("make: %v", err)
	}
	ret := callAsync(t, r, toolReturn, "{}")
	await(t, m.returnHook.entered, "the return reaching the maker")
	ab := callAsync(t, r, toolAbandon, "{}")
	close(m.returnHook.release)
	retOut := await(t, ret, "the return's answer")
	abOut := await(t, ab, "the abandon's answer")
	if retOut.err != nil {
		t.Errorf("the return failed: %v", retOut.err)
	}
	if abOut.err == nil || !strings.Contains(abOut.err.Error(), "ended") {
		t.Errorf("the abandon gave %v; want the ended error", abOut.err)
	}
	made, returned, abandoned := m.recorded()
	if len(returned)+len(abandoned) != 1 {
		t.Errorf("made %v, returned %v, abandoned %v; want exactly one maker call", made, returned, abandoned)
	}
}

func TestCloseWaitsForAMakeInFlight(t *testing.T) {
	m := newFakeMaker(t)
	m.makeHook = newHook()
	srv := newBox(t, testOptions(m))
	r := client(t, srv)
	mkOut := callAsync(t, r, toolMake, "{}")
	await(t, m.makeHook.entered, "the make reaching the maker")
	closed := make(chan error, 1)
	go func() { closed <- srv.Close() }()
	select {
	case <-closed:
		t.Fatal("Close returned while a make was still in flight")
	case <-time.After(quiet):
	}
	close(m.makeHook.release)
	if err := await(t, closed, "the server's close"); err != nil {
		t.Errorf("closing the server: %v", err)
	}
	await(t, mkOut, "the make's answer")
	made, returned, abandoned := m.recorded()
	if len(made) != 1 || len(returned) != 1 || returned[0] != made[0] || len(abandoned) != 0 {
		t.Errorf("made %v, returned %v, abandoned %v; want the made place returned by its late settlement", made, returned, abandoned)
	}
}

func TestCloseReturnsWhileAClientStaysConnected(t *testing.T) {
	m := newFakeMaker(t)
	srv := newBox(t, testOptions(m))
	r := client(t, srv)
	ans, err := mk(t, r, `{}`)
	if err != nil {
		t.Fatalf("make: %v", err)
	}
	closed := make(chan error, 1)
	go func() { closed <- srv.Close() }()
	if err := await(t, closed, "the server's close with a client still connected"); err != nil {
		t.Errorf("closing the server: %v", err)
	}
	if _, returned, _ := m.recorded(); len(returned) != 1 || returned[0] != ans.Made.ID {
		t.Errorf("the maker returned %v; want [%s]", returned, ans.Made.ID)
	}
}

func TestAFailedAbandonReleasesTheHold(t *testing.T) {
	m := newFakeMaker(t)
	m.failAbandons(errors.New("the abandon is refused"))
	o := testOptions(m)
	o.Allow.Persistent = true
	o.Persistent = func(context.Context, string) (workspace.Made, bool, error) { return workspace.Made{}, false, nil }
	// A listing that differs makes every make fail after its place is made.
	o.Sets = []toolset.Builder{oneTool}
	srv := newBox(t, o)
	first := client(t, srv)
	_, err := mk(t, first, `{"persistent":true}`)
	if err == nil || !strings.Contains(err.Error(), "could not be abandoned") {
		t.Fatalf("the first session's make gave %v; want the abandon failure", err)
	}
	second := client(t, srv)
	_, err = mk(t, second, `{"persistent":true}`)
	if err == nil || strings.Contains(err.Error(), "held") {
		t.Errorf("the second session's make gave %v; want its own failure, not a hold", err)
	}
	if err == nil || !strings.Contains(err.Error(), "serves the sets") {
		t.Errorf("the second session's make gave %v; want the listing mismatch, so it reached the place", err)
	}
}

func TestConnectAfterCloseFails(t *testing.T) {
	srv := newBox(t, testOptions(newFakeMaker(t)))
	closeWithin(t, srv)
	st, _ := sdk.NewInMemoryTransports()
	_, err := srv.Connect(bounded(t), st)
	if !errors.Is(err, errClosed) {
		t.Errorf("Connect after Close gave %v; want the server is closed error", err)
	}
}
