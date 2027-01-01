package connect

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agenttool"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/offer"
)

// stalledLink is a transport whose writes wait once stalled is set, until it is
// closed, as one whose buffer is full.
type stalledLink struct {
	io.WriteCloser
	stalled *atomic.Bool
	closed  chan struct{}
	once    *sync.Once
}

func (l stalledLink) Write(p []byte) (int, error) {
	if l.stalled.Load() {
		<-l.closed
		return 0, io.ErrClosedPipe
	}
	return l.WriteCloser.Write(p)
}

func (l stalledLink) Close() error {
	l.once.Do(func() { close(l.closed) })
	return l.WriteCloser.Close()
}

// olderProtocol is a link to a server that does not know server/discover, as one
// before protocol 2026-07-28 does not, so that the client initializes it under
// an older one.
type olderProtocol struct{ io.WriteCloser }

func (o olderProtocol) Write(p []byte) (int, error) {
	out := p
	var m map[string]any
	if json.Unmarshal(p, &m) == nil && m["method"] == "server/discover" {
		// Without its parameters, whose _meta says the newer protocol.
		m["method"], m["params"] = "server/unheard", map[string]any{}
		b, err := json.Marshal(m)
		if err != nil {
			return 0, err
		}
		out = append(b, '\n')
	}
	_, err := o.WriteCloser.Write(out)
	return len(p), err
}

// silenced dials h so that the first connection can be made silent: once gone
// is set, nothing the client writes arrives, so nothing comes back, and neither
// end is told. With stalls, the writes do not return either. Each of wrap is
// put on the link first.
func silenced(t *testing.T, h *holding, o ConnectOptions, stalls bool, wrap ...func(io.WriteCloser) io.WriteCloser) (*Remote, *atomic.Bool) {
	t.Helper()
	box := &pipeBox{t: t, srvs: []connector{h.srv}}
	gone := new(atomic.Bool)
	var dials atomic.Int64
	o.Name, o.Version, o.Hold = "test", "test", "h"
	r, err := Dial(context.Background(), func(ctx context.Context) (sdk.Transport, error) {
		tr, err := box.dial(ctx)
		if err != nil || dials.Add(1) > 1 {
			return tr, err
		}
		stdio := tr.(*sdk.IOTransport)
		for _, w := range wrap {
			stdio.Writer = w(stdio.Writer)
		}
		if stalls {
			stdio.Writer = stalledLink{stdio.Writer, gone, make(chan struct{}), new(sync.Once)}
		} else {
			stdio.Writer = deadLink{stdio.Writer, gone}
		}
		return stdio, nil
	}, o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	return r, gone
}

// reading reads a file of r's workspace, which waits on the executor with no
// one to cancel it but its own timeout.
func reading(r *Remote) <-chan error {
	done := make(chan error, 1)
	go func() {
		_, err := fs.ReadFile(r.FS(), "a-file")
		done <- err
	}()
	return done
}

// sleeping is a foreground command that is in flight until the link is let go.
func sleeping(t *testing.T, h *holding, r *Remote) <-chan error {
	t.Helper()
	args, err := json.Marshal(map[string]any{"command": "echo $$ > front.pid; sleep 60"})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := r.Call(context.Background(), Call{Tool: "bash", Call: agenttool.Call{ID: "front", Args: args}})
		done <- err
	}()
	h.pid("front")
	return done
}

// current is r's connection, nil while it has none.
func current(r *Remote) *conn {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cur
}

// quick has a Remote ping every, and wait wait for an answer.
func quick(t *testing.T, every, wait time.Duration) {
	t.Helper()
	was, waited := silentEvery, silentWait
	t.Cleanup(func() { silentEvery, silentWait = was, waited })
	silentEvery, silentWait = every, wait
}

// An executor that is alive and says nothing is a lost connection, calls in
// flight or not, and the Remote joins its hold again. One that answers, however
// long its calls take, is not. Not parallel: it sets the waits.
func TestASilentExecutorIsALostConnection(t *testing.T) {
	quick(t, 500*time.Millisecond, 500*time.Millisecond)
	for name, tc := range map[string]struct {
		keepAlive time.Duration
		stalls    bool
	}{
		"by default":      {},
		"with KeepAlive":  {keepAlive: time.Second},
		"taking no write": {stalls: true},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHolding(t, &offer.HoldOptions{})
			r, gone := silenced(t, h, ConnectOptions{KeepAlive: tc.keepAlive}, tc.stalls)
			first := current(r)
			task, _ := h.start(r, "one")
			call := sleeping(t, h, r)
			time.Sleep(1500 * time.Millisecond)
			if current(r) != first || down(r) {
				t.Fatal("a connection that answers was given up on")
			}
			gone.Store(true)
			select {
			case err := <-call:
				if err == nil || !strings.Contains(err.Error(), "may or may not have run") {
					t.Errorf("the call in flight: %v", err)
				}
			case <-time.After(waitFor):
				t.Fatal("the call is still in flight")
			}
			h.end("one")
			succeeded(t, task, "one-ended")
			if cn := current(r); cn == first || cn == nil {
				t.Errorf("the connection was not made again: %p, first %p", cn, first)
			}
		})
	}
}

// An executor that answers late, as a holder under its own build may, is not
// given up on before silentWait: not by the Remote's pings, whatever KeepAlive
// says, and not by the probe after a request that failed. Not parallel: it sets
// the waits.
func TestASlowExecutorIsNotCut(t *testing.T) {
	quick(t, 200*time.Millisecond, 10*time.Second)
	probe := probeTimeout
	t.Cleanup(func() { probeTimeout = probe })
	probeTimeout = 200 * time.Millisecond
	for name, tc := range map[string]struct {
		keepAlive time.Duration
		older     bool // the protocol, under which the SDK pings of itself
	}{
		"by default":                        {},
		"with KeepAlive":                    {keepAlive: 400 * time.Millisecond},
		"with KeepAlive, an older protocol": {keepAlive: 400 * time.Millisecond, older: true},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHolding(t, &offer.HoldOptions{})
			var slow atomic.Pointer[chan struct{}]
			h.srv.AddReceivingMiddleware(func(next sdk.MethodHandler) sdk.MethodHandler {
				return func(ctx context.Context, method string, req sdk.Request) (sdk.Result, error) {
					if wait := slow.Load(); wait != nil && method == "ping" {
						// Not ended by a cancel, which a server too busy to
						// answer does not answer either.
						<-*wait
					}
					return next(ctx, method, req)
				}
			})
			var wrap []func(io.WriteCloser) io.WriteCloser
			if tc.older {
				wrap = append(wrap, func(w io.WriteCloser) io.WriteCloser { return olderProtocol{w} })
			}
			r, _ := silenced(t, h, ConnectOptions{KeepAlive: tc.keepAlive}, false, wrap...)
			first := current(r)
			if got := current(r).c.Session().InitializeResult().ProtocolVersion; (got < "2026-07-28") != tc.older {
				t.Fatalf("protocol %s", got)
			}
			call := sleeping(t, h, r)
			wait := make(chan struct{})
			slow.Store(&wait)
			if r.lostUnder(first, errors.New("a request that failed")) {
				t.Error("one ping with no answer yet was a lost connection")
			}
			time.Sleep(2 * time.Second)
			slow.Store(nil)
			close(wait)
			select {
			case err := <-call:
				t.Fatalf("the call in flight ended: %v", err)
			case <-time.After(500 * time.Millisecond):
			}
			if current(r) != first || down(r) {
				t.Error("the connection was given up on")
			}
			// Nor closed by the SDK, which takes no more requests.
			if _, err := r.Facts(context.Background(), Call{Tool: "ls", Call: agenttool.Call{Args: []byte(`{}`)}}); err != nil {
				t.Errorf("a request after it: %v", err)
			}
			if current(r) != first {
				t.Error("the connection was made again")
			}
		})
	}
}

// A Cancel sent over a link not yet found to be silent does not wait for the
// link to be given up on: it says that the work may not have been cancelled.
// Not parallel: it sets the waits.
func TestACancelOverASilentLinkHasItsOwnBound(t *testing.T) {
	was := closeWait
	t.Cleanup(func() { closeWait = was })
	closeWait = 500 * time.Millisecond
	for name, stalls := range map[string]bool{"bringing nothing back": false, "taking no write": true} {
		t.Run(name, func(t *testing.T) {
			h := newHolding(t, &offer.HoldOptions{})
			r, gone := silenced(t, h, ConnectOptions{KeepAlive: time.Hour, RedialTimeout: time.Second}, stalls)
			task, _ := h.start(r, "one")
			gone.Store(true)
			done := make(chan error, 1)
			go func() { done <- task.Cancel(context.Background()) }()
			select {
			case err := <-done:
				if !errors.Is(err, ErrUnreachable) || !strings.Contains(err.Error(), "the work may not have been cancelled") {
					t.Errorf("Cancel: %v", err)
				}
			case <-time.After(waitFor):
				t.Fatal("Cancel still waits")
			}
		})
	}
}

// A Remote with no hold, having asked for none or been given none, is not pinged
// by the Remote and not cut: Close waits for what is in flight, as it did. Not
// parallel: it sets the waits.
func TestWithoutAHoldNothingIsPingedOrCut(t *testing.T) {
	quick(t, 100*time.Millisecond, 100*time.Millisecond)
	wait, files := closeWait, filesTimeout
	t.Cleanup(func() { closeWait, filesTimeout = wait, files })
	closeWait, filesTimeout = 100*time.Millisecond, 2*time.Second
	for name, holds := range map[string]*offer.HoldOptions{"asked, none offered": nil, "offered, none asked": {}} {
		t.Run(name, func(t *testing.T) {
			h := newHolding(t, holds)
			box := &pipeBox{t: t, srvs: []connector{h.srv}}
			gone := new(atomic.Bool)
			o := ConnectOptions{Name: "test", Version: "test"}
			if holds == nil {
				o.Hold = "h"
			}
			r, err := Dial(context.Background(), func(ctx context.Context) (sdk.Transport, error) {
				tr, err := box.dial(ctx)
				if err == nil {
					io := tr.(*sdk.IOTransport)
					io.Writer = deadLink{io.Writer, gone}
				}
				return tr, err
			}, o)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { box.cut(0); r.Close() })
			gone.Store(true)
			from := time.Now()
			read := reading(r)
			time.Sleep(500 * time.Millisecond) // pings would have found it by now
			if down(r) {
				t.Error("the connection was given up on")
			}
			_ = r.Close()
			if took := time.Since(from); took < filesTimeout {
				t.Errorf("Close returned %v into a reading of %v", took, filesTimeout)
			}
			<-read
		})
	}
}

// Close does not wait on a link that brings nothing back for longer than
// its own bound, and End returns without ending what it could not tell.
// Not parallel: it sets the bound.
func TestClosingASilentLinkHasItsOwnBound(t *testing.T) {
	was := closeWait
	t.Cleanup(func() { closeWait = was })
	closeWait = 500 * time.Millisecond
	t.Run("Close", func(t *testing.T) {
		h := newHolding(t, &offer.HoldOptions{})
		r, gone := silenced(t, h, ConnectOptions{KeepAlive: time.Hour}, false)
		gone.Store(true)
		read := reading(r)
		time.Sleep(100 * time.Millisecond) // for the reading to be sent
		from := time.Now()
		if err := r.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
		if took := time.Since(from); took > 10*time.Second {
			t.Errorf("Close took %v", took)
		}
		select {
		case err := <-read:
			if err == nil {
				t.Error("the reading got an answer")
			}
		case <-time.After(waitFor):
			t.Fatal("the reading is still in flight")
		}
	})
	t.Run("End", func(t *testing.T) {
		h := newHolding(t, &offer.HoldOptions{})
		r, gone := silenced(t, h, ConnectOptions{KeepAlive: time.Hour, RedialTimeout: time.Second}, false)
		gone.Store(true)
		from := time.Now()
		if err := r.End(context.Background()); err == nil {
			t.Error("End said it ended a hold it could not reach")
		}
		if took := time.Since(from); took > 10*time.Second {
			t.Errorf("End took %v", took)
		}
		from = time.Now()
		_ = r.Close()
		if took := time.Since(from); took > 10*time.Second {
			t.Errorf("Close took %v", took)
		}
	})
}
