package connect

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/ChristopherDavenport/agenttool"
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
// task offers beyond agenttool.Task (TaskAnswerer, TaskOutput) it offers
// too, through track's wrappers.
type connTask struct {
	r     *Remote
	cn    *conn
	inner agenttool.Task
	done  chan struct{}

	mu    sync.Mutex
	ended bool
	st    agenttool.TaskState // the end, once ended
}

var _ agenttool.Task = (*connTask)(nil)

// track returns t, a task of cn, as the Remote hands it out: a connTask
// that watches it until it ends, with the optional interfaces t has.
func (r *Remote) track(cn *conn, t agenttool.Task) agenttool.Task {
	w := &connTask{r: r, cn: cn, inner: t, done: make(chan struct{})}
	r.mu.Lock()
	if r.tasks == nil {
		r.tasks = map[*connTask]struct{}{}
	}
	r.tasks[w] = struct{}{}
	r.mu.Unlock()
	go w.watch()
	_, answers := t.(agenttool.TaskAnswerer)
	_, output := t.(agenttool.TaskOutput)
	switch {
	case answers && output:
		return answerOutputTask{w}
	case answers:
		return answerTask{w}
	case output:
		return outputTask{w}
	}
	return w
}

// The connTask with the optional interfaces its executor's task has: a
// type for each combination, since a type cannot have a method only some
// of its values have.
type (
	answerTask       struct{ *connTask }
	outputTask       struct{ *connTask }
	answerOutputTask struct{ *connTask }
)

func (a answerTask) Answer(ctx context.Context, key string, ans agenttool.Answer) error {
	return a.inner.(agenttool.TaskAnswerer).Answer(ctx, key, ans)
}

func (o outputTask) Output(ctx context.Context, since int64) ([]byte, int64, error) {
	return o.inner.(agenttool.TaskOutput).Output(ctx, since)
}

func (a answerOutputTask) Answer(ctx context.Context, key string, ans agenttool.Answer) error {
	return a.inner.(agenttool.TaskAnswerer).Answer(ctx, key, ans)
}

func (o answerOutputTask) Output(ctx context.Context, since int64) ([]byte, int64, error) {
	return o.inner.(agenttool.TaskOutput).Output(ctx, since)
}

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
// Remote, to end first.
func (w *connTask) watch() {
	select {
	case <-w.inner.Done():
		w.innerEnded()
	case <-w.cn.ended:
		w.lost()
	case <-w.r.ctx.Done():
		w.closeEnd()
	}
}

// innerEnded ends w as its inner task did. A task detached from its owner
// is a connection lost (lost), and the Remote closed (closeEnd) if it is.
func (w *connTask) innerEnded() {
	st, err := w.inner.State(context.Background())
	if err != nil {
		st = agenttool.TaskState{ID: w.inner.ID(), Status: agenttool.TaskFailed, Err: err, Message: err.Error()}
	}
	if errors.Is(st.Err, agenttool.ErrTaskDetached) {
		w.lost()
		return
	}
	w.end(st)
}

// lost ends w as errTaskConnLost, unless the Remote closed (then as
// closeEnd does), or its task ended first after all (then as it ended),
// and closes the connection that held it.
func (w *connTask) lost() {
	if w.r.isClosed() {
		w.closeEnd()
		return
	}
	select {
	case <-w.inner.Done():
		if st, _ := w.inner.State(context.Background()); !errors.Is(st.Err, agenttool.ErrTaskDetached) {
			w.end(st)
			return
		}
	default:
	}
	st := agenttool.TaskState{ID: w.inner.ID(), Status: agenttool.TaskFailed, Err: errTaskConnLost, Message: errTaskConnLost.Error()}
	ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
	if last, err := w.inner.State(ctx); err == nil {
		st.Created, st.Updated, st.TTL = last.Created, last.Updated, last.TTL
	}
	cancel()
	w.end(st)
	w.r.dropConn(w.cn)
}

// closeEnd ends w as cancelled, session closed, which is what a background
// process does when its session closes: the task
// is cancelled at the executor, which ends its work, and then ended here
// whether or not the executor's end has come.
func (w *connTask) closeEnd() {
	if w.isEnded() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
	defer cancel()
	// A connection that is gone cancels nothing; the executor ends the
	// session's tasks with the session.
	_ = w.inner.Cancel(ctx)
	st := agenttool.TaskState{ID: w.inner.ID(), Status: agenttool.TaskCancelled, Message: "session closed"}
	if last, err := w.inner.State(ctx); err == nil {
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
	close(w.done)
	w.mu.Unlock()
	w.r.untrack(w)
}

func (w *connTask) isEnded() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.ended
}

// ID is the executor's task's handle.
func (w *connTask) ID() string { return w.inner.ID() }

// Done is closed once w has ended.
func (w *connTask) Done() <-chan struct{} { return w.done }

// State is w's end once it has ended, and otherwise the executor's task
// read now.
func (w *connTask) State(ctx context.Context) (agenttool.TaskState, error) {
	w.mu.Lock()
	if w.ended {
		st := w.st
		w.mu.Unlock()
		return st, nil
	}
	w.mu.Unlock()
	return w.inner.State(ctx)
}

// Cancel asks the executor's task to stop.
func (w *connTask) Cancel(ctx context.Context) error { return w.inner.Cancel(ctx) }
