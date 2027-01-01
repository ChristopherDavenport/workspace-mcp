package connect

// The client's side of a hold (handshake.Asked.Hold, ConnectOptions.Hold): a
// Remote joins it on its first connection, joins it again as the same client
// after a connection is lost, follows its open tasks on the new one, and leaves
// it (Close) or ends it (End).

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ChristopherDavenport/agenttool"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/handshake"
)

// ErrTaken is every request's, and every open task's, once the Remote's hold
// has been joined by another since this Remote had it: the workspace is another
// program's now, and this Remote does not take it back. The tasks end detached
// (agenttool.ErrTaskDetached), since the hold has them still.
var ErrTaken = errors.New("another program has this workspace now; the work goes on there")

// goneText is the one thing said of work a hold no longer has, whoever finds it
// out.
var goneText = agenttool.ErrTaskLost.Error() + ": the workspace no longer holds this work: it was ended, its time ran out, or what held it stopped"

// Why a task of a Remote with a hold ended other than as the executor's task
// did.
var (
	errTaskGone = said(goneText+"; a process it started may still be running", agenttool.ErrTaskLost)
	// A task this program stopped following, which the hold keeps: a harness
	// leaves its record open and finds it again (TaskResumer).
	errTaskLeft = fmt.Errorf("%w: this program stopped following it, and the workspace holds it", agenttool.ErrTaskDetached)
)

// rejoinFirst and rejoinMost are the waits between the tries to join a hold
// again for its open tasks, the first and the longest. rejoinUnbounded is how
// long they go on for a hold that keeps work for as long as it runs (rejoinFor).
// Vars for the tests.
var (
	rejoinFirst     = 100 * time.Millisecond
	rejoinMost      = 30 * time.Second
	rejoinUnbounded = 24 * time.Hour
)

// rejoinFor is how long the open tasks of a Remote that cannot reach h wait for
// it (ConnectOptions.RejoinFor), and by default as long as h keeps running work
// with no connection, after which the executor has ended it.
func (r *Remote) rejoinFor(h *handshake.Hold) time.Duration {
	switch {
	case r.opts.RejoinFor > 0:
		return r.opts.RejoinFor
	case h.WorkingMs > 0:
		return time.Duration(h.WorkingMs) * time.Millisecond
	}
	return rejoinUnbounded
}

// finalError is why a Remote tries no more: the executor refused a join or
// changed.
type finalError struct{ err error }

func (e finalError) Error() string { return e.err.Error() }
func (e finalError) Unwrap() error { return e.err }

// askedHold is what a Remote asks a hold with: nil for none.
func (o ConnectOptions) askedHold() *handshake.AskedHold {
	if o.Hold == "" {
		return nil
	}
	return &handshake.AskedHold{ID: o.Hold, Client: rand.Text()}
}

// refusedAs is err, a connection's or a request's, with the reason a refusal of
// a hold carried (Reason). A hold's refusal is said in the server's words, or
// as ErrTaken, and is ErrRefused, or ErrUnreachable where the reason says the
// server did not reach what holds the work.
func refusedAs(err error) error {
	var j *jsonrpc.Error
	var r handshake.Refusal
	if Reason(err) != "" || !errors.As(err, &j) || json.Unmarshal(j.Data, &r) != nil || r.Reason == "" {
		return err
	}
	coded := &reasonError{code: r.Reason, err: err}
	switch {
	case r.Reason == handshake.HoldTaken:
		return said(ErrTaken.Error(), ErrTaken, ErrRefused, coded)
	case r.Reason == handshake.HoldUnreachable:
		return said(words(err), ErrUnreachable, coded)
	case strings.HasPrefix(r.Reason, "hold-"):
		return said(words(err), ErrRefused, coded)
	}
	return coded
}

// holdEndParams and holdEnded are handshake.HoldEndMethod's.
type holdEndParams struct {
	sdk.ParamsBase
	Hold string `json:"hold"`
}

type holdEnded struct {
	sdk.ResultBase
	Ended bool `json:"ended"`
}

// Hold is what the executor said of the Remote's hold at its latest
// connection, and false when it has none: none was asked (ConnectOptions.Hold),
// or the executor offers none, and what the session starts ends with its
// connection.
func (r *Remote) Hold() (handshake.Hold, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.hold == nil {
		return handshake.Hold{}, false
	}
	return *r.hold, true
}

// holds says the executor gave the Remote a hold.
func (r *Remote) holds() bool {
	_, ok := r.Hold()
	return ok
}

// End ends the Remote's hold, and with it its work, and closes the Remote: its
// open tasks end as cancelled. It is for a program that gives the workspace up.
// A hold whose connection is lost is joined again first; a Remote that has been
// told another program has its hold (ErrTaken) does not end it. It waits at
// most ConnectOptions.RedialTimeout, and when the executor could not be told by
// then, the error says so and the Remote stays open, so that the caller may try
// again, or Close, which leaves the hold. On a Remote with no hold it is Close.
func (r *Remote) End(ctx context.Context) error {
	if !r.holds() {
		return r.Close()
	}
	// A link that brings nothing back is not waited on for longer.
	ctx, cancel := context.WithTimeout(ctx, cmp.Or(r.opts.RedialTimeout, redialTimeout))
	defer cancel()
	// Ending a hold twice is ending it once, so it is sent again on a new
	// connection when this one turns out to be lost.
	err := r.read(ctx, func(cn *conn) error {
		_, err := sdk.CallCustomMethod[*holdEndParams, *holdEnded](ctx, cn.c.Session(), handshake.HoldEndMethod, &holdEndParams{Hold: r.opts.Hold})
		return err
	})
	if err = refusedAs(err); err != nil {
		return fmt.Errorf("executor: the hold was not ended: %w", err)
	}
	return r.close(false)
}

// detach ends w as one this program stopped following, which the hold keeps;
// one that has ended by now ends as it did.
func (w *connTask) detach() {
	w.mu.Lock()
	ended, away, inner, st := w.ended, w.back != nil, w.inner, w.last
	w.mu.Unlock()
	if ended {
		return
	}
	if !away {
		ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
		defer cancel()
		if now, err := inner.State(ctx); err == nil && !errors.Is(now.Err, agenttool.ErrTaskDetached) {
			st = now
		}
	}
	w.endDetached(st, errTaskLeft)
}

// endDetached ends w, last read as st, as one the hold keeps and this Remote no
// longer follows, for why; one that had ended ends as it did.
func (w *connTask) endDetached(st agenttool.TaskState, why error) {
	if !st.Status.Terminal() {
		if st.Status == "" {
			st.Status = agenttool.TaskWorking
		}
		st.ID, st.Err, st.Message = w.id, why, why.Error()
		st.Questions = nil
	}
	w.end(st)
}

// fail ends w as failed with err.
func (w *connTask) fail(err error) {
	w.mu.Lock()
	st := w.last
	w.mu.Unlock()
	w.end(agenttool.TaskState{ID: w.id, Status: agenttool.TaskFailed, Err: err, Message: err.Error(), Created: st.Created, Updated: st.Updated, TTL: st.TTL})
}

// rejoin follows w on a new connection to its hold, once the one it was on is
// lost: it waits for the Remote to join the hold again, and finds the task
// there under its own id. It tries until it does, the task is not there, the
// executor refuses, the Remote closes, or the workspace has not been reached
// for rejoinFor, which loses the task; it says whether w goes on. A hold that is not found, or none, is asked for the task all the
// same: the executor ends the process its record names, which what held the
// work before may have left running, and says what it did.
func (w *connTask) rejoin() bool {
	w.mu.Lock()
	if w.ended {
		w.mu.Unlock()
		return false
	}
	cn, st := w.cn, w.last
	w.back = make(chan struct{})
	w.wakeLocked()
	w.mu.Unlock()
	// So that the next request dials anew, when the session has not ended but
	// its task's handle stopped following.
	cn.drop()
	if w.r.dial == nil {
		// The one connection there was: the hold keeps the task for another
		// program.
		w.detach()
		return false
	}
	bound := w.r.rejoinFor(cn.hold)
	// refusing is since when a workspace that is reached has not handed the
	// task over.
	var refusing time.Time
	for wait := rejoinFirst; ; wait = min(2*wait, rejoinMost) {
		next, err := w.r.conn(w.r.ctx)
		var final finalError
		switch {
		case w.r.isClosed():
			w.closeEnd()
			return false
		case errors.As(err, &final) && Reason(err) == handshake.HoldCap:
			// A hold there is may always be joined: this one is gone.
			w.fail(errTaskGone)
			return false
		case errors.As(err, &final):
			w.endDetached(st, detached(err))
			return false
		case err == nil:
			var t agenttool.Task
			t, err = w.resume(next)
			if errors.Is(err, agenttool.ErrTaskLost) {
				w.fail(taskGone(err))
				return false
			}
			if err == nil {
				w.mu.Lock()
				defer w.mu.Unlock()
				if w.ended {
					return false
				}
				w.inner, w.cn = t, next
				close(w.back)
				w.back = nil
				w.wakeLocked()
				return true
			}
		}
		left := wait
		if errors.Is(err, ErrUnreachable) {
			// Counted from when the workspace was last reached.
			refusing = time.Time{}
			w.r.mu.Lock()
			since := w.r.since
			w.r.mu.Unlock()
			if !since.IsZero() {
				if left = bound - time.Since(since); left <= 0 {
					w.fail(unreachedLost(bound, err))
					return false
				}
			}
		} else {
			// A workspace that is reached, and does not hand the task over
			// for as long, ends this task alone.
			if refusing.IsZero() {
				refusing = time.Now()
			}
			if left = bound - time.Since(refusing); left <= 0 {
				w.endDetached(st, detached(err))
				return false
			}
		}
		select {
		case <-time.After(min(wait, left)):
		case <-w.r.ctx.Done():
			w.closeEnd()
			return false
		}
	}
}

// unreachedLost is the end of a task of a workspace not reached for bound, err
// being the last try's.
func unreachedLost(bound time.Duration, err error) error {
	return said(fmt.Sprintf("%v: the workspace has not been reached for %v; what it ran there may still be running", agenttool.ErrTaskLost, bound), agenttool.ErrTaskLost, err)
}

// taskGone is errTaskGone for err, the server's answer that it does not have
// one task: where the server says what it did with the work (a process it
// ended), that follows in place of what is not known.
func taskGone(err error) error {
	// tools' words for a process of a session that is no more, then what was
	// done with it.
	if _, done, ok := strings.Cut(err.Error(), "the session restarted; "); ok {
		return said(goneText+"; "+done, errTaskGone, err)
	}
	return said(errTaskGone.Error(), errTaskGone, err)
}

// detached is why as the end of a task this Remote no longer follows.
func detached(why error) error {
	return said(why.Error(), agenttool.ErrTaskDetached, why)
}

// resume finds w's task on cn.
func (w *connTask) resume(cn *conn) (agenttool.Task, error) {
	t, err := cn.tool(w.tool)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", agenttool.ErrTaskLost, err)
	}
	ctx, cancel := context.WithTimeout(w.r.ctx, factsTimeout)
	defer cancel()
	return agenttool.ResumeTaskOf(ctx, t, agenttool.Background{
		Phase: agenttool.BackgroundStarted, Kind: agenttool.BackgroundKindTask, ID: w.id, Ref: w.ref,
	})
}

// present is the executor's task, once w is on a connection: a request that is
// for it waits while the hold is being joined again.
func (w *connTask) present(ctx context.Context) (agenttool.Task, error) {
	for {
		w.mu.Lock()
		inner, back, ended := w.inner, w.back, w.ended
		w.mu.Unlock()
		if back == nil || ended {
			return inner, nil
		}
		select {
		case <-back:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// ask makes request of the executor's task for somebody who waits on it, as an
// interrupt is: what of the task is to be done to, and done the word for it. On
// a Remote with a hold it waits at most ConnectOptions.RedialTimeout, for the
// connection to be joined again and for the answer, and then says that it was
// not, or may not have been, done.
func (w *connTask) ask(ctx context.Context, what, done string, request func(context.Context, agenttool.Task) error) error {
	w.mu.Lock()
	held, inner := w.cn.hold != nil, w.inner
	w.mu.Unlock()
	if !held {
		return request(ctx, inner)
	}
	bounded, cancel := context.WithTimeout(ctx, cmp.Or(w.r.opts.RedialTimeout, redialTimeout))
	defer cancel()
	t, err := w.present(bounded)
	w.mu.Lock()
	st := w.st // zero until w has ended
	w.mu.Unlock()
	switch {
	case errors.Is(st.Err, agenttool.ErrTaskDetached) || errors.Is(st.Err, agenttool.ErrTaskLost):
		// It ended as one this Remote follows no more.
		return said(what+" was not "+done+": "+st.Message, st.Err)
	case ctx.Err() != nil:
		return ctx.Err()
	case err != nil:
		return said("the workspace was not reached, so "+what+" was not "+done, ErrUnreachable)
	}
	// A link that takes no more writes holds a request past its context.
	sent := make(chan error, 1)
	go func() { sent <- request(bounded, t) }()
	select {
	case err = <-sent:
	case <-bounded.Done():
		err = bounded.Err()
	}
	if err != nil && ctx.Err() == nil && bounded.Err() != nil {
		return said("the workspace did not answer, so "+what+" may not have been "+done, ErrUnreachable)
	}
	return err
}

// connAnswerer is a connTask's agenttool.TaskAnswerer, for one whose inner task
// is one.
type connAnswerer struct{ w *connTask }

func (a connAnswerer) Answer(ctx context.Context, key string, ans agenttool.Answer) error {
	return a.w.ask(ctx, "the question", "answered", func(ctx context.Context, t agenttool.Task) error {
		to, ok := t.(agenttool.TaskAnswerer)
		if !ok {
			return fmt.Errorf("executor: task %s takes no answer", a.w.id)
		}
		return to.Answer(ctx, key, ans)
	})
}

// connOutput is a connTask's agenttool.TaskOutput, for one whose inner task has
// it. It never blocks: while the hold is being joined again there is nothing
// new.
type connOutput struct{ w *connTask }

func (o connOutput) Output(ctx context.Context, since int64) ([]byte, int64, error) {
	o.w.mu.Lock()
	inner, away := o.w.inner, o.w.back != nil
	o.w.mu.Unlock()
	from, ok := inner.(agenttool.TaskOutput)
	if away || !ok {
		return nil, since, nil
	}
	return from.Output(ctx, since)
}
