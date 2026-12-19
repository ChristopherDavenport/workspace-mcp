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
	// Not newBox: Close's error is checked at the end, and newBox's cleanup
	// would fail the test on it.
	srv, err := NewServer(o)
	if err != nil {
		t.Fatal(err)
	}
	first := client(t, srv)
	_, err = mk(t, first, `{"persistent":true}`)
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
	// The place the failed abandon left behind is named by Close.
	if err := closeWithin(t, srv); err == nil || !strings.Contains(err.Error(), "was left behind") {
		t.Errorf("closing the server gave %v; want the place left behind named", err)
	}
}

func TestALateReturnAfterTheSessionEndIsRefused(t *testing.T) {
	m := newFakeMaker(t)
	o := testOptions(m)
	o.Allow.Persistent = true
	o.Persistent = func(context.Context, string) (workspace.Made, bool, error) { return workspace.Made{}, false, nil }
	srv := newBox(t, o)
	// The session is driven directly: once its end has run, no client can
	// reach it, so a late return is the one the session's own call makes.
	s, err := srv.newSession()
	if err != nil {
		t.Fatal(err)
	}
	ctx := bounded(t)
	if _, err := s.makePlace(ctx, makeArgs{Persistent: true}); err != nil {
		t.Fatalf("make persistent: %v", err)
	}
	// The end leaves a persistent place running and releases its hold, with no
	// maker call. A return or abandon that reaches the lock after it is refused.
	if err := s.end(); err != nil {
		t.Fatalf("the session's end: %v", err)
	}
	for _, late := range []struct {
		name string
		end  func(context.Context, string) (workspace.Returned, error)
	}{{"return", m.Return}, {"abandon", m.Abandon}} {
		if _, err := s.endWith(ctx, late.name, late.end); err == nil || !strings.Contains(err.Error(), "settled by the session's end") {
			t.Errorf("a late %s gave %v; want the session is ending error", late.name, err)
		}
	}
	if made, returned, abandoned := m.recorded(); len(made) != 1 || len(returned) != 0 || len(abandoned) != 0 {
		t.Errorf("made %v, returned %v, abandoned %v; want the place made and no maker end call", made, returned, abandoned)
	}
	srv.mu.Lock()
	held := len(srv.holds)
	srv.mu.Unlock()
	if held != 0 {
		t.Errorf("%d holds after the session's end; want the hold released", held)
	}
}

func TestAReturnThatBlocksPastItsTimeoutEndsWithADeadline(t *testing.T) {
	m := newFakeMaker(t)
	m.returnHook = newHook()
	o := testOptions(m)
	o.ReturnTimeout = 100 * time.Millisecond
	// Not newBox: Close's error is checked below, and newBox's cleanup would
	// close the server a second time and fail on the same error.
	srv, err := NewServer(o)
	if err != nil {
		t.Fatal(err)
	}
	r := client(t, srv)
	if _, err := mk(t, r, `{}`); err != nil {
		t.Fatalf("make: %v", err)
	}
	ret := await(t, callAsync(t, r, toolReturn, "{}"), "the return's answer")
	if ret.err == nil || !strings.Contains(ret.err.Error(), "deadline exceeded") {
		t.Errorf("the blocked return gave %v; want a deadline error", ret.err)
	}
	// The return failed, so the session's end does not try it again: the place
	// is left to the next sweep, and Close names it.
	if err := closeWithin(t, srv); err == nil || !strings.Contains(err.Error(), "next sweep") {
		t.Errorf("closing the server gave %v; want the place left for the next sweep named", err)
	}
	if _, returned, _ := m.recorded(); len(returned) != 1 {
		t.Errorf("the maker returned %v; want the one blocked return and no settlement", returned)
	}
}

// TestAFailedEndIsNotSettledAgain: a return or abandon that failed is not tried
// again when the session ends. The maker is called once for the end, and Close
// names the place left for the next sweep. A persistent place whose end failed
// is named too: settle reports it before it would leave a persistent place
// running.
func TestAFailedEndIsNotSettledAgain(t *testing.T) {
	for _, c := range []struct {
		name       string
		persistent bool
		fail       func(*fakeMaker, error)
		call       func(*testing.T, *connect.Remote) (agenttool.Result, error)
		// the maker's Return and Abandon calls the end makes, and no others
		returns, abandons int
	}{
		{"return", false, (*fakeMaker).failReturns, runReturn, 1, 0},
		{"abandon", false, (*fakeMaker).failAbandons, func(t *testing.T, r *connect.Remote) (agenttool.Result, error) {
			return run(t, r, toolAbandon, "{}")
		}, 0, 1},
		{"persistent return", true, (*fakeMaker).failReturns, runReturn, 1, 0},
		{"persistent abandon", true, (*fakeMaker).failAbandons, func(t *testing.T, r *connect.Remote) (agenttool.Result, error) {
			return run(t, r, toolAbandon, "{}")
		}, 0, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			m := newFakeMaker(t)
			c.fail(m, errors.New("the "+c.name+" is refused"))
			o := testOptions(m)
			o.Allow.Persistent = true
			o.Persistent = func(context.Context, string) (workspace.Made, bool, error) { return workspace.Made{}, false, nil }
			// Not newBox: Close's error is checked below, and newBox's cleanup
			// would fail the test on it.
			srv, err := NewServer(o)
			if err != nil {
				t.Fatal(err)
			}
			r := client(t, srv)
			args := `{}`
			if c.persistent {
				args = `{"persistent":true}`
			}
			ans, err := mk(t, r, args)
			if err != nil {
				t.Fatalf("make: %v", err)
			}
			if _, err := c.call(t, r); err == nil || !strings.Contains(err.Error(), "is refused") {
				t.Fatalf("%s gave %v; want the maker's error", c.name, err)
			}
			if err := closeWithin(t, srv); err == nil || !strings.Contains(err.Error(), ans.Made.ID) || !strings.Contains(err.Error(), "next sweep") {
				t.Errorf("closing the server gave %v; want the place %s left after its %s failed, for the next sweep", err, ans.Made.ID, c.name)
			}
			made, returned, abandoned := m.recorded()
			if len(made) != 1 || len(returned) != c.returns || len(abandoned) != c.abandons {
				t.Errorf("made %v, returned %v, abandoned %v; want the place made and its one %s call, with no settlement", made, returned, abandoned, c.name)
			}
		})
	}
}

// TestASecondEndAfterAFailedOneSettlesNothing: a return that fails and a second
// return that succeeds leave the place ended, so the session's end has nothing
// to settle: the maker is called twice and Close reports nothing.
func TestASecondEndAfterAFailedOneSettlesNothing(t *testing.T) {
	m := newFakeMaker(t)
	m.failReturns(errors.New("the return is refused"))
	srv := newBox(t, testOptions(m))
	r := client(t, srv)
	if _, err := mk(t, r, `{}`); err != nil {
		t.Fatalf("make: %v", err)
	}
	if _, err := runReturn(t, r); err == nil || !strings.Contains(err.Error(), "is refused") {
		t.Fatalf("the first return gave %v; want the maker's error", err)
	}
	// The maker accepts the next return: the fake's Return answers its error
	// only while it is set.
	m.failReturns(nil)
	if _, err := runReturn(t, r); err != nil {
		t.Fatalf("the second return: %v", err)
	}
	if err := closeWithin(t, srv); err != nil {
		t.Errorf("closing the server gave %v; want nil", err)
	}
	if _, returned, _ := m.recorded(); len(returned) != 2 {
		t.Errorf("the maker returned %v; want exactly two Return calls", returned)
	}
}

// TestAPersistentPlaceWithNoEndAttemptIsLeftRunning: a persistent place that
// was never returned or abandoned is left running at the session's end, so
// Close reports nothing and the maker is not called.
func TestAPersistentPlaceWithNoEndAttemptIsLeftRunning(t *testing.T) {
	m := newFakeMaker(t)
	o := testOptions(m)
	o.Allow.Persistent = true
	o.Persistent = func(context.Context, string) (workspace.Made, bool, error) { return workspace.Made{}, false, nil }
	srv := newBox(t, o)
	r := client(t, srv)
	if _, err := mk(t, r, `{"persistent":true}`); err != nil {
		t.Fatalf("make: %v", err)
	}
	if err := closeWithin(t, srv); err != nil {
		t.Errorf("closing the server gave %v; want nil", err)
	}
	made, returned, abandoned := m.recorded()
	if len(made) != 1 || len(returned) != 0 || len(abandoned) != 0 {
		t.Errorf("made %v, returned %v, abandoned %v; want the place made and no maker end call", made, returned, abandoned)
	}
}

func TestAMakeThatLeavesAPlaceBesideItsErrorAbandonsIt(t *testing.T) {
	m := newFakeMaker(t)
	m.failMakes(errors.New("the make is refused"))
	srv := newBox(t, testOptions(m))
	r := client(t, srv)
	if _, err := mk(t, r, `{}`); err == nil || !strings.Contains(err.Error(), "the make is refused") {
		t.Fatalf("make gave %v; want the make's error", err)
	}
	made, returned, abandoned := m.recorded()
	if len(made) != 1 || len(abandoned) != 1 || abandoned[0] != made[0] || len(returned) != 0 {
		t.Errorf("made %v, returned %v, abandoned %v; want the place left by make abandoned", made, returned, abandoned)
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
