package box

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	workspace "github.com/ChristopherDavenport/agentworkspace"
)

const testIdle = time.Minute

// fakeClock is the clock the idle bound is read on.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// idleKit is an HTTP kit whose idle bound runs on the kit's fake clock, swept by
// the test, never by a timer.
type idleKit struct {
	*httpKit
	clock *fakeClock
}

func newIdleKit(t *testing.T, max int) *idleKit { return newIdleKitWith(t, max, nil) }

func newIdleKitWith(t *testing.T, max int, edit func(*Options)) *idleKit {
	t.Helper()
	k := newHTTPKit(t, HTTPOptions{Idle: testIdle, Max: max}, edit)
	// The SDK's client opens a GET stream of its own and holds it, which keeps a
	// session active; these tests open one only where they mean to.
	k.noStream = true
	clock := &fakeClock{t: time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)}
	k.h.now = clock.now
	stop := make(chan time.Time)
	k.h.tick = func(time.Duration) (<-chan time.Time, func()) { return stop, func() {} }
	t.Cleanup(func() { close(stop) })
	return &idleKit{httpKit: k, clock: clock}
}

// act is the one activity the handler holds, or the one for which pick is true.
func (k *idleKit) act(pick func(*activity) bool) (string, *activity) {
	k.t.Helper()
	var id string
	var found *activity
	eventually(k.t, "the session to be known", func() bool {
		k.h.mu.Lock()
		defer k.h.mu.Unlock()
		for i, a := range k.h.acts {
			if pick == nil || pick(a) {
				id, found = i, a
				return true
			}
		}
		return false
	})
	return id, found
}

// still waits until no request of a is in flight.
func (k *idleKit) still(a *activity) {
	k.t.Helper()
	eventually(k.t, "the requests to end", func() bool {
		a.mu.Lock()
		defer a.mu.Unlock()
		return a.inflight == 0
	})
}

// after moves the clock by d and sweeps twice (the first sweep of an idle session
// only starts its clock when the session was not seen idle before).
func (k *idleKit) after(d time.Duration) {
	k.clock.advance(d)
	k.h.sweep()
}

func ended(a *activity) bool {
	select {
	case <-a.conn.Ended():
		return true
	default:
		return false
	}
}

func (k *idleKit) wantEnded(a *activity, what string) {
	k.t.Helper()
	eventually(k.t, what, func() bool { return ended(a) })
}

func (k *idleKit) wantAlive(a *activity, what string) {
	k.t.Helper()
	time.Sleep(50 * time.Millisecond)
	if ended(a) {
		k.t.Fatalf("the session ended: %s", what)
	}
}

func TestAToolCallLongerThanTheBoundKeepsTheSession(t *testing.T) {
	k := newIdleKit(t, 1)
	k.m.returnHook = newHook()
	s := k.mustDial()
	s.must("make", `{}`)
	_, a := k.act(nil)
	k.still(a)
	ret := callAsync(t, s.r, toolReturn, "{}")
	await(t, k.m.returnHook.entered, "the return reaching the maker")
	k.h.sweep()
	k.after(10 * testIdle)
	k.after(10 * testIdle)
	k.wantAlive(a, "a call was in flight")
	close(k.m.returnHook.release)
	await(t, ret, "the return's answer")
	k.still(a)
	// The clock starts when the call ends: a bound later the session is reaped.
	k.after(testIdle / 2)
	k.wantAlive(a, "only half the bound passed since the call ended")
	k.after(testIdle)
	k.wantEnded(a, "idle for the bound after the call")
}

func TestARunningTaskKeepsTheSessionAndItIsReapedABoundAfterItEnds(t *testing.T) {
	k := newIdleKit(t, 1)
	s := k.mustDial()
	s.must("make", `{}`)
	_, a := k.act(nil)
	k.still(a)
	release := a.conn.sess.hold()
	for range 3 {
		k.after(5 * testIdle)
	}
	k.wantAlive(a, "a task was running")
	release()
	k.after(0) // the clock of an idle session starts
	k.after(testIdle - time.Second)
	k.wantAlive(a, "less than the bound since the task ended")
	k.after(time.Second)
	k.wantEnded(a, "idle for the bound after the task")
}

func TestALiveProcessKeepsTheSession(t *testing.T) {
	k := newIdleKit(t, 1)
	s := k.mustDial()
	s.must("make", `{}`)
	_, a := k.act(nil)
	k.still(a)
	p := &fakeProc{done: make(chan struct{})}
	a.conn.sess.v.track(p)
	eventually(t, "the process to be counted", func() bool { return a.conn.Active() == 1 })
	for range 3 {
		k.after(5 * testIdle)
	}
	k.wantAlive(a, "a process was alive")
	close(p.done)
	eventually(t, "the process to be seen to end", func() bool { return a.conn.Active() == 0 })
	k.after(0)
	k.after(testIdle)
	k.wantEnded(a, "idle for the bound after the process")
}

func TestAnOpenEventStreamKeepsTheSession(t *testing.T) {
	k := newIdleKit(t, 1)
	s := k.mustDial()
	s.must("make", `{}`)
	id, a := k.act(nil)
	k.still(a)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, k.ts.URL, nil)
	req.Header.Set("Authorization", "Bearer "+testToken)
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set(sessionHeader, id)
	opened := make(chan struct{})
	go func() {
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			close(opened)
			<-ctx.Done()
			resp.Body.Close()
		}
	}()
	eventually(t, "the stream to be open", func() bool {
		a.mu.Lock()
		defer a.mu.Unlock()
		return a.inflight >= 1
	})
	for range 3 {
		k.after(5 * testIdle)
	}
	k.wantAlive(a, "its GET stream was open")
	cancel()
	k.still(a)
	k.after(testIdle)
	k.wantEnded(a, "idle for the bound after the stream closed")
}

func TestAnIdleThrowawayPlaceEndsAsAHangUpEndsIt(t *testing.T) {
	k := newIdleKit(t, 1)
	s := k.mustDial()
	s.must("make", `{}`)
	id, a := k.act(nil)
	k.still(a)
	k.after(0)
	k.after(testIdle)
	k.wantEnded(a, "an idle place")
	made, returned, abandoned := k.m.recorded()
	if len(made) != 1 || len(returned) != 1 || len(abandoned) != 0 {
		t.Errorf("made %v, returned %v, abandoned %v: want one place, returned as a hang-up returns it", made, returned, abandoned)
	}
	// The session is gone: its id is not found.
	req, _ := http.NewRequest(http.MethodPost, k.ts.URL, strings.NewReader(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`))
	req.Header.Set("Authorization", "Bearer "+testToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set(sessionHeader, id)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("a request of the reaped session: %d, want 404", resp.StatusCode)
	}
	// The one slot is free again.
	eventually(t, "the slot to be free", func() bool {
		k.h.mu.Lock()
		defer k.h.mu.Unlock()
		return k.h.live == 0
	})
	k.mustDial().must("make", `{}`)
}

func TestAnIdlePersistentPlaceIsLeftAndFoundAgain(t *testing.T) {
	k := newIdleKitWith(t, 1, func(o *Options) {
		o.Allow.Persistent = true
		o.Persistent = func(context.Context, string) (workspace.Made, bool, error) { return workspace.Made{}, false, nil }
	})
	s := k.mustDial()
	s.must("make", `{"persistent":true}`)
	_, a := k.act(nil)
	k.still(a)
	k.after(0)
	k.after(testIdle)
	k.wantEnded(a, "an idle persistent place")
	if made, returned, abandoned := k.m.recorded(); len(made) != 1 || len(returned) != 0 || len(abandoned) != 0 {
		t.Errorf("made %v, returned %v, abandoned %v: want one place, left as it is", made, returned, abandoned)
	}
	eventually(t, "the slot to be free", func() bool {
		k.h.mu.Lock()
		defer k.h.mu.Unlock()
		return k.h.live == 0
	})
	// Its hold is released: a new make of the persistent place is not refused.
	k.mustDial().must("make", `{"persistent":true}`)
}

func TestAnIdleDerivedPlaceRestsAndItsSourceKeepsItsPlace(t *testing.T) {
	k := newIdleKit(t, 2)
	source := k.mustDial()
	id := got(t, source, "make", `{}`)
	other := k.mustDial()
	derived := got(t, other, "derive", `{"from":"`+id+`"}`)
	rests := func(a *activity) bool {
		a.conn.sess.mu.Lock()
		defer a.conn.sess.mu.Unlock()
		return a.conn.sess.rests
	}
	_, sa := k.act(func(a *activity) bool { return !rests(a) })
	_, da := k.act(rests)
	k.still(sa)
	k.still(da)
	hold := sa.conn.sess.hold() // the source has work running
	k.after(0)
	k.after(testIdle)
	k.wantEnded(da, "an idle derived place")
	k.wantAlive(sa, "the source had a task")
	eventually(t, "the derived place to rest", func() bool { return k.state(derived) == workspace.StateResting })
	hold()
	eventually(t, "the derived place's slot to be free", func() bool {
		k.h.mu.Lock()
		defer k.h.mu.Unlock()
		return k.h.live == 1
	})
	k.mustDial() // the freed slot
}

func TestASessionThatOnlyInitializedIsReaped(t *testing.T) {
	k := newIdleKit(t, 1)
	if code, _ := k.post(authed(nil)); code != http.StatusOK {
		t.Fatalf("initialize: %d", code)
	}
	_, a := k.act(nil)
	k.still(a)
	k.after(0)
	k.after(testIdle)
	k.wantEnded(a, "a session that only sent initialize")
	eventually(t, "the slot to be free", func() bool {
		k.h.mu.Lock()
		defer k.h.mu.Unlock()
		return k.h.live == 0
	})
}

func TestAnEndedSessionIsForgotten(t *testing.T) {
	k := newIdleKit(t, 1)
	s := k.mustDial()
	_, a := k.act(nil)
	k.still(a)
	if err := s.r.Close(); err != nil {
		t.Fatal(err)
	}
	k.wantEnded(a, "a closed client")
	eventually(t, "the session to be forgotten", func() bool {
		k.h.mu.Lock()
		defer k.h.mu.Unlock()
		return len(k.h.acts) == 0
	})
}

// fakeProc is a process that ends when done is closed.
type fakeProc struct {
	workspace.Process
	done chan struct{}
}

func (p *fakeProc) Wait() (int, error)     { <-p.done; return 0, nil }
func (p *fakeProc) Signal(os.Signal) error { return nil }
func (p *fakeProc) Close() error           { return nil }

// A request that arrives after the idle decision and before the close is answered
// 404 and is never served, so it is not cut mid-call.
func TestARequestBetweenTheIdleDecisionAndTheCloseIsRefused(t *testing.T) {
	k := newIdleKit(t, 1)
	s := k.mustDial()
	s.must("make", `{}`)
	id, a := k.act(nil)
	k.still(a)
	k.after(0)
	k.clock.advance(testIdle)
	if !a.expired(k.clock.now()) { // decided and marked; the close not yet made
		t.Fatal("the session was not found idle")
	}
	req, _ := http.NewRequest(http.MethodPost, k.ts.URL, strings.NewReader(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`))
	req.Header.Set("Authorization", "Bearer "+testToken)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set(sessionHeader, id)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("a request after the decision: %d, want 404", resp.StatusCode)
	}
	a.mu.Lock()
	n := a.inflight
	a.mu.Unlock()
	if n != 0 {
		t.Errorf("%d requests in flight, want none served", n)
	}
	k.wantAlive(a, "the close was not made yet")
	a.conn.Reap()
	k.wantEnded(a, "the close")
}

// idWriter keeps the response's Flusher: a streamed response is delivered before
// the handler returns, and the session id is noted by the first flush.
func TestTheIdWriterFlushesThroughAResponseController(t *testing.T) {
	rec := httptest.NewRecorder()
	var got string
	w := &idWriter{ResponseWriter: rec, reg: func(id string) { got = id }}
	w.Header().Set(sessionHeader, "abc")
	if err := http.NewResponseController(w).Flush(); err != nil {
		t.Fatalf("flush through the controller: %v", err)
	}
	if !rec.Flushed {
		t.Error("the flush did not reach the underlying writer")
	}
	if got != "abc" {
		t.Errorf("session id noted %q, want abc", got)
	}
	var f http.Flusher = w
	f.Flush()
}
