package connect

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"github.com/ChristopherDavenport/agenttool"

	"github.com/ChristopherDavenport/workspace-mcp/internal/taskwrap"
)

// errTaskConnLost is the end of a task whose connection to the executor
// was lost while the Remote was open: the session that held the task
// ended, and a dead session's task is not polled, nor waited for, again.
var errTaskConnLost = fmt.Errorf("%w: the executor connection was lost", agenttool.ErrTaskLost)

// connTask is a task of the executor, as the Remote hands it out (Call,
// ResumeTask). It ends as the executor's task does; or as errTaskConnLost
// when the connection that holds it is lost while the Remote is open,
// which the executor's task cannot say (its session is gone, and its
// handle is detached); or as cancelled, session closed, when the Remote
// closes, with the task cancelled at the executor first. What the executor's
// task offers beyond agenttool.Task (TaskAnswerer, TaskOutput, TaskNotifier)
// it offers too (taskwrap).
//
// On a Remote with a hold a lost connection does not end it: it joins the hold
// again and follows the same task there (rejoin), and the Remote's close leaves
// it (detach).
type connTask struct {
	r *Remote
	// id, tool, about and ref are the task's, the same on every connection.
	id, tool, about string
	ref             json.RawMessage
	done            chan struct{}
	// kick tells watch that next is a channel to wait on.
	kick chan struct{}

	mu sync.Mutex
	// cn is the connection w is followed on, and inner the executor's task as
	// read over it. back is closed when a hold joined again has given new ones,
	// or w ended; nil while neither is awaited. last is the latest state read.
	cn    *conn
	inner agenttool.Task
	back  chan struct{}
	last  agenttool.TaskState
	ended bool
	st    agenttool.TaskState // the end, once ended
	// changed is the channel Changed gave that nothing has closed yet, nil
	// without one; next is the inner task's, taken with it, whose close
	// closes changed. The end closes changed too.
	changed chan struct{}
	next    <-chan struct{}
}

var _ agenttool.Task = (*connTask)(nil)

// track is trackAs for a task of no named tool.
func (r *Remote) track(cn *conn, t agenttool.Task) agenttool.Task { return r.trackAs(cn, "", t) }

// trackAs returns t, a task of the tool on cn, as the Remote hands it out: a
// connTask that watches it until it ends, with the optional interfaces t has.
func (r *Remote) trackAs(cn *conn, tool string, t agenttool.Task) agenttool.Task {
	w := &connTask{r: r, cn: cn, inner: t, done: make(chan struct{}), kick: make(chan struct{}, 1),
		id: t.ID(), tool: tool, about: agenttool.AboutOf(t), ref: agenttool.TaskRefOf(t)}
	r.mu.Lock()
	if r.tasks == nil {
		r.tasks = map[*connTask]struct{}{}
	}
	r.tasks[w] = struct{}{}
	r.mu.Unlock()
	go w.watch()
	// Not t's own: a hold joined again gives another task for the same one.
	var answers agenttool.TaskAnswerer
	if _, ok := t.(agenttool.TaskAnswerer); ok {
		answers = connAnswerer{w}
	}
	var output agenttool.TaskOutput
	if _, ok := t.(agenttool.TaskOutput); ok {
		output = connOutput{w}
	}
	var notifies agenttool.TaskNotifier
	if _, ok := t.(agenttool.TaskNotifier); ok {
		// Not t's own: w can end while t has not changed.
		notifies = connNotifier{w}
	}
	return taskwrap.With(w, answers, output, notifies)
}

// connNotifier is a connTask's agenttool.TaskNotifier, for one whose inner
// task is one.
type connNotifier struct{ w *connTask }

// closedChanged is what Changed gives once the task has ended.
var closedChanged = func() chan struct{} {
	c := make(chan struct{})
	close(c)
	return c
}()

// Changed is closed when the inner task's state changes, and when w ends.
// It starts no goroutine: watch waits on the inner task's channel.
func (n connNotifier) Changed() <-chan struct{} {
	w := n.w
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.ended {
		return closedChanged
	}
	if w.changed == nil {
		w.changed = make(chan struct{})
		inner, ok := w.inner.(agenttool.TaskNotifier)
		if !ok || w.back != nil {
			return w.changed // closed by the join, or by w's end
		}
		w.next = inner.Changed()
		select {
		case w.kick <- struct{}{}:
		default: // watch has a kick to take, and reads next then
		}
	}
	return w.changed
}

// wake closes the channel Changed gave, if any.
func (w *connTask) wake() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.wakeLocked()
}

func (w *connTask) wakeLocked() {
	if w.changed != nil {
		close(w.changed)
		w.changed, w.next = nil, nil
	}
}

// About is what the executor's task says it is about.
func (w *connTask) About() string { return w.about }

// Ref is the executor's task's: what ends its work once the executor that ran
// it is gone (ResumeTask).
func (w *connTask) Ref() json.RawMessage { return w.ref }

// Wrapper is the Remote that handed w out (taskwrap.Task).
func (w *connTask) Wrapper() any { return w.r }

// untrack forgets w, which has ended.
func (r *Remote) untrack(w *connTask) {
	r.mu.Lock()
	delete(r.tasks, w)
	r.mu.Unlock()
}

// Active is how many tasks handed out by the Remote have not been seen to end:
// the background work (a check, a process the tools started as a task) the
// executor still runs for the session. A task whose connection was lost, or
// that ended, is not counted. Cheap: it takes the Remote's lock for a length.
func (r *Remote) Active() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.tasks)
}

// isLeaving says the Remote closed by leaving its hold.
func (r *Remote) isLeaving() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.leaving
}

// isClosed says Close has been called.
func (r *Remote) isClosed() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.closed
}

// dropConn closes cn, a connection that was lost, in the background, so
// that the tasks it holds stop polling it and the requests waiting on it
// end. Nothing is closed once the Remote has been.
func (r *Remote) dropConn(cn *conn) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	r.bg.Add(1)
	go func() {
		defer r.bg.Done()
		cn.close(errProcessLost)
	}()
}

// watch waits for w to end, or for the connection that holds it, or the
// Remote, to end first; and, while a channel of Changed's is open, for the
// inner task to change.
func (w *connTask) watch() {
	for w.follow() {
	}
}

// follow watches w on the connection it is on, and says whether it went on to
// another.
func (w *connTask) follow() bool {
	w.mu.Lock()
	cn, inner := w.cn, w.inner
	// A channel of Changed's asked for before this connection is closed by
	// now, by the join.
	w.mu.Unlock()
	var changed <-chan struct{}
	for {
		select {
		case <-inner.Done():
			return w.innerEnded(inner)
		case <-cn.gone:
			return w.lost()
		case <-w.r.ctx.Done():
			w.closeEnd()
			return false
		case <-w.done:
			return false
		case <-w.kick:
			w.mu.Lock()
			changed = w.next
			w.mu.Unlock()
		case <-changed:
			changed = nil
			// A change that is the inner task's end is told by w's end,
			// which may be another: a detached task is a connection lost.
			select {
			case <-inner.Done():
			default:
				w.wake()
			}
		}
	}
}

// innerEnded ends w as its inner task did. A task detached from its owner
// is a connection lost (lost), and the Remote closed (closeEnd) if it is.
func (w *connTask) innerEnded(inner agenttool.Task) bool {
	st, err := inner.State(context.Background())
	if err != nil {
		st = agenttool.TaskState{ID: w.id, Status: agenttool.TaskFailed, Err: err, Message: err.Error()}
	}
	if errors.Is(st.Err, agenttool.ErrTaskDetached) {
		return w.lost()
	}
	w.end(st)
	return false
}

// lost ends w as errTaskConnLost, unless the Remote closed (then as
// closeEnd does), or its task ended first after all (then as it ended),
// and closes the connection that held it. On a Remote with a hold it joins the
// hold again instead (rejoin), and says whether w goes on.
func (w *connTask) lost() bool {
	if w.r.isClosed() {
		w.closeEnd()
		return false
	}
	w.mu.Lock()
	cn, inner := w.cn, w.inner
	w.mu.Unlock()
	select {
	case <-inner.Done():
		if st, _ := inner.State(context.Background()); !errors.Is(st.Err, agenttool.ErrTaskDetached) {
			w.end(st)
			return false
		}
	default:
	}
	if cn.hold != nil {
		return w.rejoin()
	}
	st := agenttool.TaskState{ID: w.id, Status: agenttool.TaskFailed, Err: errTaskConnLost, Message: errTaskConnLost.Error()}
	ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
	if last, err := inner.State(ctx); err == nil {
		st.Created, st.Updated, st.TTL = last.Created, last.Updated, last.TTL
	}
	cancel()
	w.end(st)
	w.r.dropConn(cn)
	return false
}

// closeEnd ends w as cancelled, session closed, which is what a background
// process does when its session closes: the task
// is cancelled at the executor, which ends its work, and then ended here
// whether or not the executor's end has come. A Remote that leaves its hold
// detaches it instead.
func (w *connTask) closeEnd() {
	if w.isEnded() {
		return
	}
	if w.r.isLeaving() {
		w.detach()
		return
	}
	w.mu.Lock()
	inner := w.inner
	w.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
	defer cancel()
	// A connection that is gone cancels nothing; the executor ends the
	// session's tasks with the session.
	_ = inner.Cancel(ctx)
	st := agenttool.TaskState{ID: w.id, Status: agenttool.TaskCancelled, Message: "session closed"}
	if last, err := inner.State(ctx); err == nil {
		st.Created, st.Updated, st.TTL = last.Created, last.Updated, last.TTL
	}
	w.end(st)
}

// end ends w with st, once.
func (w *connTask) end(st agenttool.TaskState) {
	w.mu.Lock()
	if w.ended {
		w.mu.Unlock()
		return
	}
	w.ended, w.st = true, st
	if w.back != nil {
		close(w.back)
		w.back = nil
	}
	close(w.done)
	w.wakeLocked()
	w.mu.Unlock()
	w.r.untrack(w)
}

func (w *connTask) isEnded() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.ended
}

// ID is the executor's task's handle.
func (w *connTask) ID() string { return w.id }

// Done is closed once w has ended.
func (w *connTask) Done() <-chan struct{} { return w.done }

// State is w's end once it has ended, and otherwise the executor's task
// read now. While a hold is being joined again it is the last state read,
// working, saying so.
func (w *connTask) State(ctx context.Context) (agenttool.TaskState, error) {
	w.mu.Lock()
	if w.ended {
		st := w.st
		w.mu.Unlock()
		return st, nil
	}
	cn, inner, away := w.cn, w.inner, w.back != nil
	w.mu.Unlock()
	if !away {
		st, err := inner.State(ctx)
		// A handle that has stopped following, before watch has seen it, is a
		// hold about to be joined again.
		if cn.hold == nil || err != nil || !errors.Is(st.Err, agenttool.ErrTaskDetached) {
			if err == nil {
				w.mu.Lock()
				w.last = st
				w.mu.Unlock()
			}
			return st, err
		}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	st := w.last
	st.ID, st.Status, st.Err, st.Result, st.Questions = w.id, agenttool.TaskWorking, nil, nil, nil
	st.Message = "the connection was lost; joining the workspace again"
	return st, nil
}

// Cancel asks the executor's task to stop.
func (w *connTask) Cancel(ctx context.Context) error {
	return w.ask(ctx, "the work", "cancelled", func(ctx context.Context, t agenttool.Task) error { return t.Cancel(ctx) })
}
