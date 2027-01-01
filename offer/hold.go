// Holds: what a session keeps, held by the server beyond its connection.
//
// A hold owns the session's tools (bind.Local), so the processes they start,
// and the handles of the tasks they hand back. A connection that asks for the
// hold is an MCP session of its own, with an MCP server of its own over the
// hold's tools; its tasks/get finds the hold's tasks under their own ids
// (builder.findTask). No message of one connection reaches another. What is a
// connection's ends with it: its calls in flight, and the processes of the
// process methods.

package offer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/ChristopherDavenport/agenttool"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/handshake"
	"github.com/ChristopherDavenport/workspace-mcp/internal/bind"
	"github.com/ChristopherDavenport/workspace-mcp/tools"
)

// The bounds of holds, where HoldOptions names none.
const (
	// defaultHoldIdle is long enough to restart a harness or to wait out a
	// lost network, and six times what a connected session is kept an ended
	// task's result (mcpserver.DefaultTaskTTL).
	defaultHoldIdle = time.Hour
	// defaultHoldWorking is long enough for a build, a test run or a release
	// left overnight to be read in the morning, and it ends a server nobody
	// comes back to within a day or two.
	defaultHoldWorking = 24 * time.Hour
	// defaultMaxHolds is several times the sessions one person's harnesses and
	// their sub-agents have at once, and bounds what a program that asks for a
	// new hold on each connection can make: each has tools of its own, and may
	// be kept for defaultHoldWorking.
	defaultMaxHolds = 64
)

// HoldOptions are the bounds of the holds a server offers
// (ServeOptions.Holds, handshake.Asked.Hold).
type HoldOptions struct {
	// Idle is how long a hold with no connection and nothing to keep is kept,
	// and how long after a connection leaves an ended result is, when a
	// connection sent a request after it ended. Zero is an hour.
	Idle time.Duration
	// Working is how long a hold with no connection is kept while work runs,
	// from when the last connection left, after which the work is ended; and
	// how long from its end a result is kept that no connection has sent a
	// request after, and the most any result is kept while a connection stays.
	// Zero is 24 hours, or Idle where that is longer, and is otherwise not less
	// than Idle. Negative is no bound on running work, which keeps a hold for
	// as long as its work runs; an ended result is then still kept no longer
	// than 24 hours, or Idle where that is longer.
	Working time.Duration
	// Max is the most holds there are at once. A new hold beyond it ends, of
	// those with no connection and no running work, the one left longest ago,
	// and is refused when there is none; one there is may still be joined. Zero
	// is 64.
	Max int

	// now is the clock the bounds are read against; nil is time.Now.
	now func() time.Time
}

// bounds is o with its defaults, Working zero for no bound, or the error of
// bounds that are not ones.
func (o HoldOptions) bounds() (HoldOptions, error) {
	switch {
	case o.Idle < 0:
		return o, fmt.Errorf("executor: a hold kept idle for %v", o.Idle)
	case o.Idle == 0:
		o.Idle = defaultHoldIdle
	}
	switch {
	case o.Working < 0:
		o.Working = 0
	case o.Working == 0:
		o.Working = max(defaultHoldWorking, o.Idle)
	case o.Working < o.Idle:
		return o, fmt.Errorf("executor: a hold kept %v while work runs and %v while none does; the first is not to be the shorter", o.Working, o.Idle)
	}
	switch {
	case o.Max < 0:
		return o, fmt.Errorf("executor: at most %d holds", o.Max)
	case o.Max == 0:
		o.Max = defaultMaxHolds
	}
	if o.now == nil {
		o.now = time.Now
	}
	return o, nil
}

// unjoined is how long from its end a result is kept at the most, but for the
// Idle after a connection that saw it leaves.
func (o HoldOptions) unjoined() time.Duration {
	if o.Working > 0 {
		return o.Working
	}
	return max(defaultHoldWorking, o.Idle)
}

// holdWait bounds each wait of ending a hold: for its connection's calls to
// return, for a session to close, and for the cancelled tasks to end. A var for
// the tests.
var holdWait = 5 * time.Second

// takeWait bounds what a session that takes a hold over waits for the calls of
// the one that had it, which are cancelled, to return. One that has not by then
// is most often writing to a link that takes no more.
const takeWait = time.Second

// takenText is what a session is told whose hold another has joined. A refusal
// names no hold: its id may hold a session's.
const takenText = "another program has this workspace now; the work goes on there"

// Why a session no longer has its hold, which its later requests are told.
var (
	errHoldTaken   = refusal(handshake.HoldTaken, takenText)
	errHoldEnded   = refusal(handshake.HoldEnded, "the hold was ended")
	errHoldExpired = refusal(handshake.HoldEnded, "the hold's time ran out")
	errHoldLeft    = errors.New("executor: the connection ended")
)

// refusal is a refusal about a hold, with the reason a client reads
// (handshake.Refusal).
func refusal(reason, format string, args ...any) *jsonrpc.Error {
	data, _ := json.Marshal(handshake.Refusal{Reason: reason})
	return &jsonrpc.Error{Code: jsonrpc.CodeInvalidRequest, Message: "executor: " + fmt.Sprintf(format, args...), Data: data}
}

// hold is what the sessions under one id keep.
type hold struct {
	id    string
	terms holdTerms
	// maxRead is the read limit the tools were built with.
	maxRead int64
	x       *bind.Local
	// procs are the background tool's processes, those with no task among
	// them.
	procs *tools.ProcessList

	// att, by and left are guarded by Server.mu.
	att  *attachment // the connection that has the hold; nil while none does
	by   string      // the client of the latest join (handshake.AskedHold.Client)
	left time.Time   // when the last connection left
	// seq orders what is seen to end and the requests that come, under
	// Server.mu.
	seq uint64

	mu    sync.Mutex
	tasks map[string]*heldTask
	// live says a background process was running when last looked, and ran is
	// when none was any more; zero while none has ended.
	live  bool
	ran   ending
	ended bool
}

// ending is when work was seen to have ended, and whether a connection that had
// the hold sent a request after.
type ending struct {
	at   time.Time
	seq  uint64 // hold.seq when it was seen
	seen bool
}

// heldTask is a task a hold's tool handed back.
type heldTask struct {
	t   agenttool.Task
	end ending // zero while it runs
}

// holdTerms are what a hold's tools were built with that every connection that
// takes it asks for too. The read limit is not one: a connection gets the
// hold's.
type holdTerms struct {
	tasks bool
	sets  []string // sorted, each once
}

func termsOf(tasks bool, sets []string) holdTerms {
	sets = slices.Clone(sets)
	slices.Sort(sets)
	return holdTerms{tasks: tasks, sets: slices.Compact(sets)}
}

func (h holdTerms) equal(o holdTerms) bool {
	return h.tasks == o.tasks && slices.Equal(h.sets, o.sets)
}

// checkAsked refuses an ask whose ids are not ids.
func checkAsked(a handshake.AskedHold) error {
	ok := func(id string) bool {
		return len(id) <= handshake.MaxHoldID && utf8.ValidString(id) && strings.IndexFunc(id, unicode.IsControl) < 0
	}
	if a.ID == "" || !ok(a.ID) || !ok(a.Client) {
		return refusal(handshake.HoldID, "the client's capability is refused, a hold's id is 1 to %d bytes of text with no control character, and a client's at most as many", handshake.MaxHoldID)
	}
	return nil
}

// noting is the hold's tools as a server serves them: each records the task it
// hands back, which is what a later connection finds.
func (h *hold) noting(inner []agenttool.Tool) []agenttool.Tool {
	out := make([]agenttool.Tool, len(inner))
	for i, t := range inner {
		out[i] = agenttool.Wrap(t, func(ctx context.Context, c agenttool.Call) (agenttool.Result, error) {
			res, err := t.Execute(ctx, c)
			if res.Task != nil {
				h.note(res.Task)
			}
			return res, err
		})
	}
	return out
}

// note records t. One handed back once the hold has ended is cancelled.
func (h *hold) note(t agenttool.Task) {
	h.mu.Lock()
	ended := h.ended
	if _, ok := h.tasks[t.ID()]; !ok && !ended {
		h.tasks[t.ID()] = &heldTask{t: t}
	}
	h.mu.Unlock()
	if ended {
		cancelTask(t, errHoldEnded)
	}
}

// task is the hold's task with the id, nil when it has none.
func (h *hold) task(id string) agenttool.Task {
	h.mu.Lock()
	defer h.mu.Unlock()
	if t, ok := h.tasks[id]; ok {
		return t.t
	}
	return nil
}

// look says whether work of the hold runs, a task that has not ended or a
// background process, and until when what has ended is kept; and forgets each
// task whose time has run out.
//
// A result is seen when a connection that has the hold sends a request, a ping
// being none, after it
// ended, one that joined since or one that stayed: a connection that is only
// not yet known to be dead, as a sleeping laptop's, sends none. A seen result is
// kept for o.Idle after the last connection leaves, and any other o.unjoined
// from its end. No result is kept longer than that from
// its end while a connection stays. Whether one was read is not asked, since
// nothing says.
//
// Server.mu is held.
func (h *hold) look(o HoldOptions) (running bool, until time.Time) {
	now := o.now()
	// keeps is until when what ended at e is kept.
	keeps := func(e *ending) time.Time {
		switch {
		case h.att != nil:
			e.seen = e.seen || h.att.asked > e.seq
		case e.seen:
			return h.left.Add(o.Idle)
		}
		return e.at.Add(o.unjoined())
	}
	later := func(t time.Time) {
		if t.After(until) {
			until = t
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for id, t := range h.tasks {
		select {
		case <-t.t.Done():
		default:
			running = true
			continue
		}
		if t.end.at.IsZero() {
			h.seq++
			t.end = ending{at: now, seq: h.seq}
		}
		if k := keeps(&t.end); now.Before(k) {
			later(k)
		} else {
			delete(h.tasks, id)
		}
	}
	// A process with no task has its result in the background tool's list.
	switch {
	case len(h.procs.Running()) > 0:
		running, h.live = true, true
		return running, until
	case h.live:
		h.seq++
		h.live, h.ran = false, ending{at: now, seq: h.seq}
	}
	if !h.ran.at.IsZero() {
		later(keeps(&h.ran))
	}
	return running, until
}

func cancelTask(t agenttool.Task, why error) {
	ctx, cancel := context.WithTimeout(context.Background(), holdWait)
	defer cancel()
	reason := why.Error()
	var j *jsonrpc.Error
	if errors.As(why, &j) {
		reason = j.Message
	}
	_ = t.Cancel(agenttool.ContextWithCancelReason(ctx, strings.TrimPrefix(reason, "executor: ")))
}

// finish ends the work of h, which is out of Server.holds: the calls of att,
// the connection that had it (nil for none), every task that runs, and the
// tools, and with them the processes. Its error names what may still run.
func (h *hold) finish(att *attachment, why error) error {
	if att != nil {
		att.take(why)
		att.wait(holdWait)
	}
	h.mu.Lock()
	h.ended = true
	var running []agenttool.Task
	for _, t := range h.tasks {
		select {
		case <-t.t.Done():
		default:
			running = append(running, t.t)
		}
	}
	clear(h.tasks)
	h.mu.Unlock()
	// Cancelled first, so that a task ends as cancelled and not as its process
	// being killed under it; and because a task need not have a process.
	var wg sync.WaitGroup
	for _, t := range running {
		wg.Go(func() { cancelTask(t, why) })
	}
	wg.Wait()
	errs := []error{h.x.Close()}
	deadline := time.After(holdWait)
	for _, t := range running {
		select {
		case <-t.Done():
		case <-deadline:
			errs = append(errs, fmt.Errorf("executor: task %s did not end and may still run", t.ID()))
			deadline = time.After(0)
		}
	}
	return errors.Join(errs...)
}

// attachment is one session's having of a hold: what ends with its connection.
type attachment struct {
	ss *sdk.ServerSession
	// asked is hold.seq at the session's latest request, under Server.mu.
	asked uint64
	// ctx ends when the session no longer has the hold, and with it each of
	// its calls in flight.
	ctx    context.Context
	cancel context.CancelCauseFunc

	mu    sync.Mutex
	gone  error // why the session no longer has the hold; nil while it does
	calls sync.WaitGroup
}

func newAttachment(ss *sdk.ServerSession) *attachment {
	a := &attachment{ss: ss}
	a.ctx, a.cancel = context.WithCancelCause(context.Background())
	return a
}

// enter is a request of the session: its context, which ends when the session
// loses the hold, and the function to call when it is answered. A session that
// has lost the hold has its requests refused.
func (a *attachment) enter(ctx context.Context) (context.Context, func(), error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.gone != nil {
		return nil, nil, a.gone
	}
	a.calls.Add(1)
	ctx, cancel := context.WithCancelCause(ctx)
	stop := context.AfterFunc(a.ctx, func() { cancel(context.Cause(a.ctx)) })
	return ctx, func() {
		stop()
		cancel(nil)
		a.calls.Done()
	}, nil
}

// take takes the hold from the session: its later requests are refused, and
// those in flight are cancelled.
func (a *attachment) take(why error) {
	a.mu.Lock()
	if a.gone == nil {
		a.gone = why
	}
	a.mu.Unlock()
	a.cancel(why)
}

// wait waits for the calls of a session the hold was taken from, d at the most.
func (a *attachment) wait(d time.Duration) { within(d, a.calls.Wait) }

// within runs fn, and returns when it does or after d, leaving it to run.
func within(d time.Duration, fn func()) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	select {
	case <-done:
	case <-time.After(d):
	}
}

// closeLater ends a session that has lost its hold, its processes first, and
// does not wait for it: one over a link that takes no more writes may not close
// until the link fails. Server.closing is not at zero, or Server.mu is held and
// the server is not closed.
func (s *Server) closeLater(ss *sdk.ServerSession) {
	s.closing.Add(1)
	go func() {
		defer s.closing.Done()
		s.endSession(ss)
		within(holdWait, func() { ss.Close() })
	}()
}

// join gives ss the hold it asks for: the one the server has, or one made for
// it. The connection that had it loses it: its calls are cancelled before join
// returns, and its session is closed behind it. found says the server had the
// hold. A session that joins again a hold another client has joined last, one
// that asks other terms than the hold's, and one that asks for a new hold when
// there are as many as there may be and none to spare, are refused, and nothing
// changes.
func (s *Server) join(ss *sdk.ServerSession, asked handshake.AskedHold, terms holdTerms, maxRead int64) (h *hold, att *attachment, joined handshake.Hold, err error) {
	var made *hold
	defer func() {
		if made != nil {
			_ = made.x.Close()
		}
	}()
	for {
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			return nil, nil, joined, errServerClosed
		}
		h, found := s.holds[asked.ID]
		if !found {
			var spare *hold
			if len(s.holds) >= s.bounds.Max {
				if spare = s.spare(); spare == nil {
					s.mu.Unlock()
					return nil, nil, joined, refusal(handshake.HoldCap, "the server has as many holds as it may (%d), each with a connection or with work running; end one, or wait for one to be free", s.bounds.Max)
				}
			}
			if made == nil {
				// Built outside the lock: then looked for again.
				s.mu.Unlock()
				procs := &tools.ProcessList{}
				x, _, err := s.build(maxRead, terms.tasks, terms.sets, tools.WithList(procs))
				if err != nil {
					return nil, nil, joined, err
				}
				made = &hold{id: asked.ID, terms: terms, maxRead: maxRead, x: x, procs: procs, tasks: map[string]*heldTask{}}
				continue
			}
			if spare != nil {
				s.drop(spare)
			}
			h, made = made, nil
			s.holds[asked.ID] = h
		}
		switch {
		case found && asked.Again && (asked.Client == "" || asked.Client != h.by):
			s.mu.Unlock()
			return nil, nil, joined, refusal(handshake.HoldTaken, takenText)
		case !h.terms.equal(terms):
			s.mu.Unlock()
			return nil, nil, joined, refusal(handshake.HoldTerms, "this workspace's held work is not given to this session: it was made for one that asked for other harness sets, or that differs in taking tasks")
		}
		// Looked at before the session has the hold, so that what has ended
		// by now is known to have ended before it came.
		h.look(s.bounds)
		old := h.att
		att = newAttachment(ss)
		h.att, h.by = att, asked.Client
		if old != nil {
			old.take(errHoldTaken)
			s.closeLater(old.ss)
		}
		joined = handshake.Hold{ID: h.id, Found: found, IdleMs: s.bounds.Idle.Milliseconds(), WorkingMs: s.bounds.Working.Milliseconds()}
		s.mu.Unlock()
		if old != nil {
			old.wait(takeWait)
		}
		return h, att, joined, nil
	}
}

// asked notes a request of att, no ping, having first seen what of h has ended by now,
// so that the request comes after it.
func (s *Server) asked(h *hold, att *attachment) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if h.att != att {
		return
	}
	h.look(s.bounds)
	h.seq++
	att.asked = h.seq
}

// leave is the end of att's connection: its hold, unless another connection
// has taken it, is left with none.
func (s *Server) leave(h *hold, att *attachment) {
	att.cancel(errHoldLeft)
	s.mu.Lock()
	defer s.mu.Unlock()
	if h.att != att {
		return
	}
	// Looked at while the connection still has it: what has ended by now, it
	// has had the hold to see.
	h.look(s.bounds)
	h.att, h.left = nil, s.bounds.now()
}

// sweepHolds ends, until the server closes, each hold whose time has run out.
func (s *Server) sweepHolds() {
	tick := time.NewTicker(max(min(s.bounds.Idle/8, time.Second), 5*time.Millisecond))
	defer tick.Stop()
	for {
		select {
		case <-s.stop:
			return
		case <-tick.C:
			s.expireHolds()
		}
	}
}

// spare is the hold a new one may take the place of: of those that no
// connection has and no work runs in, the one left longest ago; nil when there
// is none. s.mu is held.
func (s *Server) spare() (spare *hold) {
	for _, h := range s.holds {
		if h.att != nil || (spare != nil && !h.left.Before(spare.left)) {
			continue
		}
		if running, _ := h.look(s.bounds); !running {
			spare = h
		}
	}
	return spare
}

// drop ends h, which no connection has and whose time is over, and does not
// wait for it. s.mu is held and the server is not closed.
func (s *Server) drop(h *hold) {
	delete(s.holds, h.id)
	s.closing.Add(1)
	go func() {
		defer s.closing.Done()
		s.closeFailed(h.finish(nil, errHoldExpired))
	}()
}

// HoldsRunning says whether work of any hold runs: a task that has not ended,
// or a background process.
func (s *Server) HoldsRunning() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, h := range s.holds {
		if running, _ := h.look(s.bounds); running {
			return true
		}
	}
	return false
}

// expireHolds ends the holds no connection has whose time has run out: with
// work running, Working since the last connection left; otherwise, Idle since
// then and every result's time over (look).
func (s *Server) expireHolds() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	now := s.bounds.now()
	for _, h := range s.holds {
		// Looked at whether or not a connection has it, which records what has
		// ended and forgets the tasks whose time has run out.
		running, until := h.look(s.bounds)
		switch {
		case h.att != nil:
			continue
		case running:
			if s.bounds.Working == 0 || now.Sub(h.left) < s.bounds.Working {
				continue
			}
		case now.Sub(h.left) < s.bounds.Idle || now.Before(until):
			continue
		}
		s.drop(h)
	}
}

// closeFailed keeps the error of ending something, for Close to give.
func (s *Server) closeFailed(err error) {
	if err == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closeErr = err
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

// endHold ends the hold a session names, its own or another's. A session that
// ends its own stays open with no tools left to it; another's is closed.
func (s *Server) endHold(ss *sdk.ServerSession, p *holdEndParams) (*holdEnded, error) {
	if p == nil || p.Hold == "" {
		return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: handshake.HoldEndMethod + ": no hold is named"}
	}
	s.mu.Lock()
	h, ok := s.holds[p.Hold]
	if !ok || s.closed {
		s.mu.Unlock()
		return &holdEnded{}, nil
	}
	att := h.att
	delete(s.holds, p.Hold)
	s.closing.Add(1)
	s.mu.Unlock()
	defer s.closing.Done()
	err := h.finish(att, errHoldEnded)
	if att != nil && att.ss != ss {
		s.closeLater(att.ss)
	}
	if err != nil {
		s.closeFailed(err)
		return nil, err
	}
	return &holdEnded{Ended: true}, nil
}
