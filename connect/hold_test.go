package connect

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agenttool"
	workspace "github.com/ChristopherDavenport/agentworkspace"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/handshake"
	"github.com/ChristopherDavenport/workspace-mcp/offer"
	"github.com/ChristopherDavenport/workspace-mcp/tools"
	"github.com/ChristopherDavenport/workspace-mcp/toolset"
)

const waitFor = 20 * time.Second

// holding is a server that offers holds and the directory it serves, and box,
// which dials it over pipes a test cuts.
type holding struct {
	t   *testing.T
	dir string
	srv *offer.Server
}

func newHolding(t *testing.T, holds *offer.HoldOptions) *holding {
	t.Helper()
	return newHoldingAt(t, t.TempDir(), holds)
}

// newHoldingAt is newHolding of the directory dir.
func newHoldingAt(t *testing.T, dir string, holds *offer.HoldOptions) *holding {
	t.Helper()
	ws, err := workspace.NewLocal(dir, tools.DefaultEnv(nil))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ws.Close() })
	srv, err := offer.NewServer(offer.ServeOptions{Name: "workspace-mcp", Version: "test", Descriptor: testDescriptor(ws.Root()), Holds: holds},
		toolset.Env{Workspace: ws, Files: tools.NewFiles(ws)}, toolset.Standard())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := srv.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	return &holding{t: t, dir: ws.Root(), srv: srv}
}

// dial is a Remote that holds id ("" for none), and the box it dials through.
func (h *holding) dial(id string) (*Remote, *pipeBox) {
	h.t.Helper()
	b := &pipeBox{t: h.t, srvs: []connector{h.srv}}
	r, err := Dial(context.Background(), b.dial, ConnectOptions{Name: "test", Version: "test", Hold: id})
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { r.Close() })
	return r, b
}

// start is a command in the background: it writes its process id to name.pid
// and ends once name.go is there.
func (h *holding) start(r *Remote, name string) (agenttool.Task, int) {
	h.t.Helper()
	task := startBackground(h.t, r, "echo $$ > "+name+".pid; while [ ! -e "+name+".go ]; do sleep 0.05; done; echo "+name+"-ended")
	return task, h.pid(name)
}

func (h *holding) pid(name string) int {
	h.t.Helper()
	var pid int
	until(h.t, name+" has written its process id", func() bool {
		b, err := os.ReadFile(filepath.Join(h.dir, name+".pid"))
		if err != nil || !strings.HasSuffix(string(b), "\n") {
			return false
		}
		pid, err = strconv.Atoi(strings.TrimSpace(string(b)))
		return err == nil
	})
	return pid
}

func (h *holding) end(name string) {
	h.t.Helper()
	if err := os.WriteFile(filepath.Join(h.dir, name+".go"), nil, 0o644); err != nil {
		h.t.Fatal(err)
	}
}

func until(t *testing.T, what string, is func() bool) {
	t.Helper()
	deadline := time.Now().Add(waitFor)
	for !is() {
		if time.Now().After(deadline) {
			t.Fatalf("not within %v: %s", waitFor, what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// down says r has found its connection lost and has none since.
func down(r *Remote) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return !r.since.IsZero()
}

func dead(pid int) bool { return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) }

// finished waits for the task's end and returns its state.
func finished(t *testing.T, task agenttool.Task) agenttool.TaskState {
	t.Helper()
	select {
	case <-task.Done():
	case <-time.After(waitFor):
		st, _ := task.State(context.Background())
		t.Fatalf("the task did not end: %+v", st)
	}
	st, err := task.State(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func succeeded(t *testing.T, task agenttool.Task, want string) {
	t.Helper()
	st := finished(t, task)
	if st.Status != agenttool.TaskCompleted || st.Result == nil || !strings.Contains(st.Result.Output.Text, want) {
		t.Fatalf("the task ended %s (%v) %+v, want completed with %q", st.Status, st.Err, st.Result, want)
	}
}

// shut closes the box's dials until the returned function is called.
func (b *pipeBox) shut() (open func()) {
	gate := make(chan struct{})
	b.mu.Lock()
	b.gate = gate
	b.mu.Unlock()
	return func() { close(gate) }
}

func resumeBackground(r *Remote, task agenttool.Task) (agenttool.Task, error) {
	return r.ResumeTask(context.Background(), "background", agenttool.Background{
		Phase: agenttool.BackgroundStarted, Kind: agenttool.BackgroundKindTask, ID: task.ID(), Ref: agenttool.TaskRefOf(task),
	})
}

// A Remote with a hold joins it again after its connection is lost, by itself,
// and its open tasks go on under their ids: none is lost. While it is away a
// task reads as working, and its Changed tells of the end.
func TestALostConnectionWithAHoldKeepsItsTasks(t *testing.T) {
	t.Parallel()
	h := newHolding(t, &offer.HoldOptions{})
	r, box := h.dial("h")
	if hold, ok := r.Hold(); !ok || hold.Found || hold.ID != "h" {
		t.Fatalf("the hold: %+v %v", hold, ok)
	}
	task, pid := h.start(r, "one")
	if _, err := task.State(context.Background()); err != nil {
		t.Fatal(err)
	}
	open := box.shut()
	box.cut(0)
	until(t, "the Remote dials again", func() bool { return box.dialed() == 2 })
	st, err := task.State(context.Background())
	if err != nil || st.Status != agenttool.TaskWorking || st.Err != nil {
		t.Fatalf("while away: %+v %v, want working", st, err)
	}
	if st.ID != task.ID() || !strings.Contains(st.Message, "joining") {
		t.Errorf("while away: %+v", st)
	}
	changed := task.(agenttool.TaskNotifier).Changed()
	if dead(pid) {
		t.Fatal("the command ended with the connection")
	}
	// The command ends while nobody is connected.
	h.end("one")
	until(t, "the command ends", func() bool { return dead(pid) })
	select {
	case <-task.Done():
		t.Fatal("the task ended while nobody was connected")
	default:
	}
	open()
	select {
	case <-changed:
	case <-time.After(waitFor):
		t.Fatal("Changed did not close")
	}
	succeeded(t, task, "one-ended")
	if hold, ok := r.Hold(); !ok || !hold.Found {
		t.Errorf("the hold after joining again: %+v %v", hold, ok)
	}
	if out, _, err := task.(agenttool.TaskOutput).Output(context.Background(), 0); err != nil {
		t.Errorf("output: %q %v", out, err)
	}
	if r.Active() != 0 {
		t.Errorf("%d tasks still counted", r.Active())
	}
}

// A task joined again is cancelled at the executor as any other, and a cancel
// asked while away waits for the join.
func TestATaskOfAHoldIsCancelledAfterJoiningAgain(t *testing.T) {
	t.Parallel()
	h := newHolding(t, &offer.HoldOptions{})
	r, box := h.dial("h")
	task, pid := h.start(r, "one")
	open := box.shut()
	box.cut(0)
	until(t, "the Remote dials again", func() bool { return box.dialed() == 2 })
	cancelled := make(chan error, 1)
	go func() { cancelled <- task.Cancel(context.Background()) }()
	open()
	if err := <-cancelled; err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if st := finished(t, task); st.Status != agenttool.TaskCancelled {
		t.Fatalf("ended %s (%v)", st.Status, st.Err)
	}
	until(t, "the command ends", func() bool { return dead(pid) })
}

// Leaving a hold, which Close is for a Remote that has one, cancels nothing and
// loses nothing: each open task ends detached, and a later program finds it.
func TestLeavingAHoldCancelsNothing(t *testing.T) {
	t.Parallel()
	h := newHolding(t, &offer.HoldOptions{})
	r, _ := h.dial("h")
	task, pid := h.start(r, "one")
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	st := finished(t, task)
	if !errors.Is(st.Err, agenttool.ErrTaskDetached) || errors.Is(st.Err, agenttool.ErrTaskLost) || st.Status.Terminal() {
		t.Fatalf("after leaving: %s %v, want detached", st.Status, st.Err)
	}
	if dead(pid) {
		t.Fatal("leaving ended the command")
	}
	next, _ := h.dial("h")
	if hold, ok := next.Hold(); !ok || !hold.Found {
		t.Fatalf("the hold: %+v %v", hold, ok)
	}
	again, err := resumeBackground(next, task)
	if err != nil || again.ID() != task.ID() {
		t.Fatalf("resume: %v", err)
	}
	h.end("one")
	succeeded(t, again, "one-ended")
}

// Ending a hold ends its work, and the next program finds a new one.
func TestEndingAHoldEndsItsWork(t *testing.T) {
	t.Parallel()
	for name, lost := range map[string]bool{"connected": false, "its connection lost unnoticed": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newHolding(t, &offer.HoldOptions{})
			r, box := h.dial("h")
			task, pid := h.start(r, "one")
			if lost {
				box.cut(0)
			}
			if err := r.End(context.Background()); err != nil {
				t.Fatal(err)
			}
			if !dead(pid) {
				t.Error("the command runs on")
			}
			if st := finished(t, task); st.Status != agenttool.TaskCancelled {
				t.Errorf("the task ended %s (%v), want cancelled", st.Status, st.Err)
			}
			next, _ := h.dial("h")
			if hold, ok := next.Hold(); !ok || hold.Found {
				t.Fatalf("the hold: %+v %v, want a new one", hold, ok)
			}
			if _, err := resumeBackground(next, task); !errors.Is(err, agenttool.ErrTaskLost) {
				t.Errorf("resume: %v", err)
			}
		})
	}
}

// Two programs that both join again do not take the hold from each other for
// ever: the one that had it first is told another has the workspace, its tasks
// end saying so, and it dials no more.
func TestAProgramWhoseHoldWasTakenIsToldAndStops(t *testing.T) {
	t.Parallel()
	h := newHolding(t, &offer.HoldOptions{})
	first, firstBox := h.dial("h")
	task, pid := h.start(first, "one")
	second, secondBox := h.dial("h")
	st := finished(t, task)
	if !errors.Is(st.Err, ErrTaken) || !errors.Is(st.Err, agenttool.ErrTaskDetached) || errors.Is(st.Err, agenttool.ErrTaskLost) || st.Status.Terminal() || st.Message != ErrTaken.Error() {
		t.Fatalf("the first's task: %s %v %q", st.Status, st.Err, st.Message)
	}
	_, err := first.Facts(context.Background(), Call{Tool: "ls", Call: agenttool.Call{Args: []byte(`{}`)}})
	if !errors.Is(err, ErrTaken) || Reason(err) != "hold-taken" {
		t.Errorf("the first's next request: %v (reason %q)", err, Reason(err))
	}
	if n := firstBox.dialed(); n != 2 {
		t.Errorf("the first dialed %d times, want 2", n)
	}
	if dead(pid) {
		t.Fatal("the command ended")
	}
	again, err := resumeBackground(second, task)
	if err != nil {
		t.Fatal(err)
	}
	// The one that has it joins again after its own loss, and keeps it.
	secondBox.cut(0)
	h.end("one")
	succeeded(t, again, "one-ended")
	// The one that lost it ends nothing of the other's, by ending or closing.
	if err := first.End(context.Background()); !errors.Is(err, ErrTaken) {
		t.Errorf("End: %v", err)
	}
	if err := first.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
	if _, err := second.Facts(context.Background(), Call{Tool: "ls", Call: agenttool.Call{Args: []byte(`{}`)}}); err != nil {
		t.Errorf("the second's hold: %v", err)
	}
}

// A hold that ended while its program was away is new when it joins again, and
// the tasks that were open end as lost, saying so.
func TestTasksOfAHoldThatEndedWhileAwayAreLost(t *testing.T) {
	t.Parallel()
	h := newHolding(t, &offer.HoldOptions{})
	r, box := h.dial("h")
	task, pid := h.start(r, "one")
	open := box.shut()
	box.cut(0)
	until(t, "the Remote dials again", func() bool { return box.dialed() == 2 })
	// Another program takes the hold and gives it up.
	other, _ := h.dial("h")
	if err := other.End(context.Background()); err != nil {
		t.Fatal(err)
	}
	open()
	st := finished(t, task)
	if !errors.Is(st.Err, agenttool.ErrTaskLost) || !errors.Is(st.Err, errTaskGone) ||
		!strings.HasPrefix(st.Message, goneText+"; ") || strings.Contains(st.Message, "may still be running") ||
		!strings.HasPrefix(st.Message, "agenttool: the task was lost: the workspace no longer holds this work") {
		t.Fatalf("the task: %s %v", st.Status, st.Err)
	}
	// Whoever finds it out says the same of it, and then what the server did
	// about the process, which it was given the record of.
	if _, err := resumeBackground(r, task); !errors.Is(err, agenttool.ErrTaskLost) || !errors.Is(err, errTaskGone) ||
		!strings.HasPrefix(err.Error(), goneText+"; ") || strings.Contains(err.Error(), "may still be running") || strings.Contains(err.Error(), task.ID()) {
		t.Errorf("resume: %v", err)
	}
	// With no process to name, nothing is known of it.
	if _, err := r.ResumeTask(context.Background(), "background", agenttool.Background{
		Phase: agenttool.BackgroundStarted, Kind: agenttool.BackgroundKindTask, ID: task.ID(),
	}); !errors.Is(err, agenttool.ErrTaskLost) || err.Error() != errTaskGone.Error() {
		t.Errorf("resume with no record of a process: %v", err)
	}
	if !dead(pid) {
		t.Error("the command runs on")
	}
}

// refusing is a transport whose other end refuses every request with reason, as
// serve --holds does when the holder does not take it.
func refusing(t *testing.T, reason string) sdk.Transport {
	t.Helper()
	cr, sw := io.Pipe()
	sr, cw := io.Pipe()
	t.Cleanup(func() { sw.Close(); sr.Close() })
	go func() {
		d := json.NewDecoder(sr)
		for {
			var m struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
			}
			if d.Decode(&m) != nil {
				return
			}
			if m.ID != nil && m.Method != "" {
				fmt.Fprintf(sw, `{"jsonrpc":"2.0","id":%s,"error":{"code":-32600,"message":"not here","data":{"reason":%q}}}`+"\n", m.ID, reason)
			}
		}
	}()
	return &sdk.IOTransport{Reader: cr, Writer: cw}
}

// A join that finds the hold gone asks the server for each task by its record
// all the same, which ends what a server that stopped left running, and the task
// ends with what the server says it did. Here the first server runs still, which
// is what the answer says.
func TestAHoldNotFoundIsAskedForWhatItsRecordsName(t *testing.T) {
	t.Parallel()
	h := newHolding(t, &offer.HoldOptions{})
	// A second server of the same directory, with none of the first's holds.
	next := newHoldingAt(t, h.dir, &offer.HoldOptions{})
	box := &pipeBox{t: t, srvs: []connector{h.srv, next.srv}}
	r, err := Dial(context.Background(), box.dial, ConnectOptions{Name: "test", Version: "test", Hold: "h"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	task, _ := h.start(r, "one")
	box.cut(0)
	st := finished(t, task)
	if !errors.Is(st.Err, agenttool.ErrTaskLost) || !errors.Is(st.Err, errTaskGone) ||
		!strings.HasPrefix(st.Message, goneText+"; the program that started it") || strings.Contains(st.Message, "may still be running") {
		t.Fatalf("the task: %s %v", st.Status, st.Err)
	}
}

// A join again that is refused, with a reason or without one, is final: the
// Remote stops, says why, and its tasks end detached, since the workspace has
// them; or lost, where there is no room for the hold, which is then gone.
func TestARefusedJoinIsFinal(t *testing.T) {
	t.Parallel()
	// A server with as many holds as it may, which has not the one asked.
	full := newHolding(t, &offer.HoldOptions{Max: 1})
	full.dial("x")
	there := &pipeBox{t: t, srvs: []connector{full.srv}}
	for name, tc := range map[string]struct {
		again  func(*testing.T) (sdk.Transport, error)
		reason string
		end    error
	}{
		"a holder's":  {func(t *testing.T) (sdk.Transport, error) { return refusing(t, handshake.HoldServer), nil }, handshake.HoldServer, agenttool.ErrTaskDetached},
		"other terms": {func(t *testing.T) (sdk.Transport, error) { return refusing(t, handshake.HoldTerms), nil }, handshake.HoldTerms, agenttool.ErrTaskDetached},
		"no reason, as an ssh script's": {func(*testing.T) (sdk.Transport, error) {
			return nil, refusedStart(errors.New("there is no directory to serve"))
		}, "", agenttool.ErrTaskDetached},
		// As Dialer documents for one of a caller's own.
		"a Dialer's own": {func(*testing.T) (sdk.Transport, error) {
			return nil, fmt.Errorf("the workspace is another's now: %w", ErrRefused)
		}, "", agenttool.ErrTaskDetached},
		"too many holds": {func(*testing.T) (sdk.Transport, error) { return there.dial(context.Background()) }, handshake.HoldCap, agenttool.ErrTaskLost},
		"one not known":  {func(t *testing.T) (sdk.Transport, error) { return refusing(t, "hold-unheard-of"), nil }, "hold-unheard-of", agenttool.ErrTaskDetached},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHolding(t, &offer.HoldOptions{})
			box := &pipeBox{t: t, srvs: []connector{h.srv}}
			var dials atomic.Int64
			w := &warned{}
			r, err := Dial(context.Background(), func(ctx context.Context) (sdk.Transport, error) {
				if dials.Add(1) == 1 {
					return box.dial(ctx)
				}
				return tc.again(t)
			}, ConnectOptions{Name: "test", Version: "test", Hold: "h", Warn: w.warn})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { r.Close() })
			task, pid := h.start(r, "one")
			box.cut(0)
			st := finished(t, task)
			if !errors.Is(st.Err, tc.end) {
				t.Fatalf("the task: %s %v, want %v", st.Status, st.Err, tc.end)
			}
			if tc.end == agenttool.ErrTaskDetached && (st.Status.Terminal() || Reason(st.Err) != tc.reason || !errors.Is(st.Err, ErrRefused)) {
				t.Errorf("the task: %s %v (reason %q), want refused, %s", st.Status, st.Err, Reason(st.Err), tc.reason)
			}
			_, err = r.Facts(context.Background(), Call{Tool: "ls", Call: agenttool.Call{Args: []byte(`{}`)}})
			if Reason(err) != tc.reason || !errors.Is(err, ErrRefused) || errors.Is(err, ErrUnreachable) {
				t.Errorf("the next request: %v", err)
			}
			if n := dials.Load(); n != 2 {
				t.Errorf("dialed %d times, want 2", n)
			}
			if !strings.Contains(w.String(), "refused") {
				t.Errorf("warnings: %q", w.String())
			}
			if dead(pid) {
				t.Fatal("the command ended")
			}
		})
	}
}

// A workspace that cannot be reached is tried for RejoinFor, by default as
// long as it keeps work running, or a day for one that keeps it without bound;
// only then are its tasks lost, whoever set the bound. Nothing dials by itself
// after, and the next request does. Not parallel: it sets the waits.
func TestAnUnreachableWorkspaceIsTriedForRejoinFor(t *testing.T) {
	most, unbounded := rejoinMost, rejoinUnbounded
	t.Cleanup(func() { rejoinMost, rejoinUnbounded = most, unbounded })
	rejoinMost, rejoinUnbounded = 100*time.Millisecond, 700*time.Millisecond
	if got := (&Remote{}).rejoinFor(&handshake.Hold{}); got != 700*time.Millisecond {
		t.Errorf("with no bound: %v", got)
	}
	for name, tc := range map[string]struct {
		working, rejoin, tries time.Duration
	}{
		"the hold's bound":      {500 * time.Millisecond, 0, 500 * time.Millisecond},
		"no bound":              {-1, 0, 700 * time.Millisecond},
		"the caller's, longer":  {300 * time.Millisecond, 500 * time.Millisecond, 500 * time.Millisecond},
		"the caller's, shorter": {time.Hour, 300 * time.Millisecond, 300 * time.Millisecond},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHolding(t, &offer.HoldOptions{Idle: 50 * time.Millisecond, Working: tc.working})
			box := &pipeBox{t: t, srvs: []connector{h.srv}}
			r, err := Dial(context.Background(), box.dial, ConnectOptions{Name: "test", Version: "test", Hold: "h", RejoinFor: tc.rejoin})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { r.Close() })
			task, pid := h.start(r, "one")
			box.mu.Lock()
			box.fail = errors.New("no route")
			box.mu.Unlock()
			from := time.Now()
			box.cut(0)
			st := finished(t, task)
			if !errors.Is(st.Err, ErrUnreachable) || errors.Is(st.Err, ErrRefused) || !strings.Contains(st.Message, "has not been reached") {
				t.Fatalf("the task: %s %v, want unreachable", st.Status, st.Err)
			}
			if !errors.Is(st.Err, agenttool.ErrTaskLost) || errors.Is(st.Err, agenttool.ErrTaskDetached) || !st.Status.Terminal() ||
				!strings.HasPrefix(st.Message, "agenttool: the task was lost: ") {
				t.Errorf("the task: %s %v, want lost", st.Status, st.Err)
			}
			if took := time.Since(from); took < tc.tries {
				t.Errorf("given up after %v, want %v", took, tc.tries)
			}
			dialed := box.dialed()
			if dialed < 3 {
				t.Errorf("dialed %d times", dialed)
			}
			time.Sleep(3 * rejoinMost)
			if box.dialed() != dialed {
				t.Error("it dials still, with no task open")
			}
			if _, err := r.Facts(context.Background(), Call{Tool: "ls", Call: agenttool.Call{Args: []byte(`{}`)}}); !errors.Is(err, ErrUnreachable) {
				t.Errorf("the next request: %v", err)
			}
			if box.dialed() == dialed {
				t.Error("the next request did not dial")
			}
			if tc.working > time.Second && dead(pid) {
				t.Error("the command ended")
			}
		})
	}
}

// Cancel and Answer wait for a connection that is being joined again no longer
// than RedialTimeout, and then say that nothing was done. A task that ended
// while they waited, since the Remote follows it no more, says that too.
func TestACancelDoesNotWaitForAWorkspaceNotReached(t *testing.T) {
	t.Parallel()
	// asked is the error of ask, which is not to wait for long.
	asked := func(t *testing.T, ask func(context.Context) error) error {
		t.Helper()
		done := make(chan error, 1)
		go func() { done <- ask(context.Background()) }()
		select {
		case err := <-done:
			return err
		case <-time.After(waitFor):
			t.Fatal("still waiting")
			return nil
		}
	}
	dial := func(t *testing.T, o ConnectOptions) (*holding, *Remote, *pipeBox, agenttool.Task, int) {
		t.Helper()
		h := newHolding(t, &offer.HoldOptions{})
		box := &pipeBox{t: t, srvs: []connector{h.srv}}
		o.Name, o.Version, o.Hold = "test", "test", "h"
		r, err := Dial(context.Background(), box.dial, o)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { r.Close() })
		task, pid := h.start(r, "one")
		return h, r, box, task, pid
	}
	t.Run("being joined", func(t *testing.T) {
		t.Parallel()
		const bound = time.Second
		_, _, box, task, pid := dial(t, ConnectOptions{RedialTimeout: bound})
		open := box.shut()
		box.cut(0)
		until(t, "the Remote dials again", func() bool { return box.dialed() == 2 })
		answerer := task.(agenttool.TaskAnswerer)
		for says, ask := range map[string]func(context.Context) error{
			"the work was not cancelled": task.Cancel,
			"the question was not answered": func(ctx context.Context) error {
				return answerer.Answer(ctx, "q", agenttool.Answer{Action: agenttool.ActionAccept})
			},
		} {
			from := time.Now()
			err := asked(t, ask)
			if !errors.Is(err, ErrUnreachable) || !strings.Contains(err.Error(), "not reached") || !strings.Contains(err.Error(), says) {
				t.Errorf("%v, want %q", err, says)
			}
			if took := time.Since(from); took < bound {
				t.Errorf("given up after %v", took)
			}
		}
		// The caller's own end is its own.
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := task.Cancel(ctx); !errors.Is(err, context.Canceled) {
			t.Errorf("a cancelled caller: %v", err)
		}
		if dead(pid) {
			t.Fatal("the command ended")
		}
		open()
		if err := asked(t, task.Cancel); err != nil {
			t.Fatalf("once joined again: %v", err)
		}
		if st := finished(t, task); st.Status != agenttool.TaskCancelled {
			t.Errorf("the task: %s %v", st.Status, st.Err)
		}
	})
	t.Run("given up on meanwhile", func(t *testing.T) {
		t.Parallel()
		_, _, box, task, _ := dial(t, ConnectOptions{RedialTimeout: time.Minute, RejoinFor: 300 * time.Millisecond})
		box.mu.Lock()
		box.fail = errors.New("no route")
		box.mu.Unlock()
		box.cut(0)
		until(t, "the Remote dials again", func() bool { return box.dialed() >= 2 })
		err := asked(t, task.Cancel)
		if !errors.Is(err, agenttool.ErrTaskLost) || !strings.Contains(err.Error(), "the work was not cancelled: ") || !strings.Contains(err.Error(), "has not been reached") {
			t.Errorf("%v", err)
		}
	})
}

// A server that answers that it did not reach what holds the work has not been
// reached for the work: the bound of an unreachable one runs, and its tasks
// then end lost.
func TestAHolderNotReachedForTheBoundLosesTheTasks(t *testing.T) {
	t.Parallel()
	const bound = 500 * time.Millisecond
	h := newHolding(t, &offer.HoldOptions{Idle: 50 * time.Millisecond, Working: bound})
	box := &pipeBox{t: t, srvs: []connector{h.srv}}
	var dials atomic.Int64
	r, err := Dial(context.Background(), func(ctx context.Context) (sdk.Transport, error) {
		if dials.Add(1) == 1 {
			return box.dial(ctx)
		}
		return refusing(t, handshake.HoldUnreachable), nil
	}, ConnectOptions{Name: "test", Version: "test", Hold: "h"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	task, _ := h.start(r, "one")
	from := time.Now()
	box.cut(0)
	st := finished(t, task)
	if !errors.Is(st.Err, agenttool.ErrTaskLost) || !errors.Is(st.Err, ErrUnreachable) || errors.Is(st.Err, ErrRefused) {
		t.Fatalf("the task: %s %v, want lost, unreachable", st.Status, st.Err)
	}
	if took := time.Since(from); took < bound {
		t.Errorf("given up after %v", took)
	}
	if _, err := r.Facts(context.Background(), Call{Tool: "ls", Call: agenttool.Call{Args: []byte(`{}`)}}); !errors.Is(err, ErrUnreachable) {
		t.Errorf("the next request: %v", err)
	}
}

// The bound of an unreachable workspace is counted from when it was last
// reached: one that answered with an error for a while is not given up on, nor
// are its tasks, until it has not been reached for the whole of it since.
func TestTheBoundIsCountedFromWhenTheWorkspaceWasLastReached(t *testing.T) {
	t.Parallel()
	const answering, bound = 500 * time.Millisecond, 800 * time.Millisecond
	h := newHolding(t, &offer.HoldOptions{})
	box := &pipeBox{t: t, srvs: []connector{h.srv}}
	var dials atomic.Int64
	var from atomic.Pointer[time.Time]
	r, err := Dial(context.Background(), func(ctx context.Context) (sdk.Transport, error) {
		if dials.Add(1) == 1 {
			return box.dial(ctx)
		}
		if time.Since(*from.Load()) < answering {
			return refusing(t, ""), nil
		}
		return nil, errors.New("no route")
	}, ConnectOptions{Name: "test", Version: "test", Hold: "h", RejoinFor: bound})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	task, _ := h.start(r, "one")
	now := time.Now()
	from.Store(&now)
	box.cut(0)
	st := finished(t, task)
	if !errors.Is(st.Err, agenttool.ErrTaskLost) || !errors.Is(st.Err, ErrUnreachable) {
		t.Fatalf("the task: %s %v, want lost", st.Status, st.Err)
	}
	if took := time.Since(now); took < bound+answering/2 {
		t.Errorf("given up %v after the loss, with the workspace reached until %v", took, answering)
	}
}

// Past the bound the tasks are lost and the Remote is not: the next call joins
// the hold again, where the work that was called lost still runs, and its
// record finds it.
func TestTheBoundEndsTheTasksAndNotTheRemote(t *testing.T) {
	t.Parallel()
	h := newHolding(t, &offer.HoldOptions{})
	box := &pipeBox{t: t, srvs: []connector{h.srv}}
	r, err := Dial(context.Background(), box.dial, ConnectOptions{Name: "test", Version: "test", Hold: "h", RejoinFor: 300 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	task, pid := h.start(r, "one")
	box.mu.Lock()
	box.fail = errors.New("no route")
	box.mu.Unlock()
	box.cut(0)
	if st := finished(t, task); !errors.Is(st.Err, agenttool.ErrTaskLost) {
		t.Fatalf("the task: %s %v, want lost", st.Status, st.Err)
	}
	box.mu.Lock()
	box.fail = nil
	box.mu.Unlock()
	if _, err := r.Call(context.Background(), Call{Tool: "ls", Call: agenttool.Call{ID: "ls", Args: []byte(`{}`)}}); err != nil {
		t.Fatalf("once the workspace is back: %v", err)
	}
	if hold, ok := r.Hold(); !ok || !hold.Found {
		t.Errorf("the hold: %+v %v, want the one there was", hold, ok)
	}
	if dead(pid) {
		t.Fatal("the command ended")
	}
	again, err := resumeBackground(r, task)
	if err != nil {
		t.Fatal(err)
	}
	h.end("one")
	succeeded(t, again, "one-ended")
}

// The next call after the bound is the same client's: a hold another program has
// joined meanwhile is not taken back from it.
func TestARemotePastItsBoundDoesNotTakeItsHoldBack(t *testing.T) {
	t.Parallel()
	h := newHolding(t, &offer.HoldOptions{})
	box := &pipeBox{t: t, srvs: []connector{h.srv}}
	r, err := Dial(context.Background(), box.dial, ConnectOptions{Name: "test", Version: "test", Hold: "h", RejoinFor: 300 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	task, _ := h.start(r, "one")
	box.mu.Lock()
	box.fail = errors.New("no route")
	box.mu.Unlock()
	box.cut(0)
	finished(t, task)
	other, _ := h.dial("h")
	box.mu.Lock()
	box.fail = nil
	box.mu.Unlock()
	ls := Call{Tool: "ls", Call: agenttool.Call{ID: "ls", Args: []byte(`{}`)}}
	if _, err := r.Call(context.Background(), ls); !errors.Is(err, ErrTaken) {
		t.Errorf("the one that was away: %v, want ErrTaken", err)
	}
	if _, err := other.Call(context.Background(), ls); err != nil {
		t.Errorf("the one that has the hold: %v", err)
	}
}

// Close while the workspace is away, as a program that gives up by a rule of its
// own does, leaves the open tasks detached, not lost.
func TestClosingWhileAwayLeavesTheTasksDetached(t *testing.T) {
	t.Parallel()
	h := newHolding(t, &offer.HoldOptions{})
	r, box := h.dial("h")
	task, _ := h.start(r, "one")
	box.mu.Lock()
	box.fail = errors.New("no route")
	box.mu.Unlock()
	box.cut(0)
	// Only the open task dials: once it has, it is waiting for the workspace.
	until(t, "the task is away", func() bool { return box.dialed() >= 2 })
	if err := r.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
	st := finished(t, task)
	if !errors.Is(st.Err, agenttool.ErrTaskDetached) || errors.Is(st.Err, agenttool.ErrTaskLost) || st.Status.Terminal() {
		t.Errorf("the task: %s %v, want detached", st.Status, st.Err)
	}
}

// A call or a command that was not sent because the workspace is away says that
// it did not run. A reading, which may have been sent once already, does not.
func TestACallNotSentSaysSo(t *testing.T) {
	t.Parallel()
	const says = "it was not sent, so it did not run"
	h := newHolding(t, &offer.HoldOptions{})
	box := &pipeBox{t: t, srvs: []connector{h.srv}}
	var dials atomic.Int64
	var how atomic.Value
	how.Store("")
	r, err := Dial(context.Background(), func(ctx context.Context) (sdk.Transport, error) {
		if dials.Add(1) == 1 {
			return box.dial(ctx)
		}
		if how.Load() == "answers" {
			return refusing(t, ""), nil
		}
		return nil, errors.New("no route")
	}, ConnectOptions{Name: "test", Version: "test", Hold: "h"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	box.cut(0)
	until(t, "the loss is noticed", func() bool { return down(r) })
	ctx := context.Background()
	ls := Call{Tool: "ls", Call: agenttool.Call{ID: "ls", Args: []byte(`{}`)}}
	check := func(when string) {
		t.Helper()
		_, called := r.Call(ctx, ls)
		_, started := r.Start(ctx, sleeper)
		_, served := r.StartServer(ctx, "one", io.Discard)
		for what, err := range map[string]error{"a call": called, "a command": started, "a server": served} {
			if err == nil || !strings.HasSuffix(err.Error(), says) {
				t.Errorf("%s, %s: %v", when, what, err)
			}
		}
		if _, err := r.Facts(ctx, ls); err == nil || strings.Contains(err.Error(), says) {
			t.Errorf("%s, a reading: %v", when, err)
		}
	}
	check("not reached")
	how.Store("answers")
	check("answering with an error")
}

// A workspace that answers a connection with an error was reached: that is not
// ErrUnreachable, at the first connection or joining again, and no bound of an
// unreachable one stops the Remote.
func TestAnExecutorThatAnswersWithAnErrorIsNotUnreachable(t *testing.T) {
	t.Parallel()
	o := ConnectOptions{Name: "test", Version: "test", Hold: "h", RejoinFor: 500 * time.Millisecond}
	r, err := Dial(context.Background(), func(context.Context) (sdk.Transport, error) { return refusing(t, ""), nil }, o)
	if err == nil {
		r.Close()
		t.Fatal("connected")
	}
	if errors.Is(err, ErrUnreachable) || errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "not here") {
		t.Errorf("the first connection: %v", err)
	}
	h := newHolding(t, &offer.HoldOptions{})
	box := &pipeBox{t: t, srvs: []connector{h.srv}}
	var dials atomic.Int64
	var well atomic.Bool
	r, err = Dial(context.Background(), func(ctx context.Context) (sdk.Transport, error) {
		if dials.Add(1) == 1 || well.Load() {
			return box.dial(ctx)
		}
		return refusing(t, ""), nil
	}, o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	task, _ := h.start(r, "one")
	box.cut(0)
	st := finished(t, task)
	if !errors.Is(st.Err, agenttool.ErrTaskDetached) || errors.Is(st.Err, ErrUnreachable) || st.Status.Terminal() {
		t.Fatalf("the task: %s %v, want detached, reached", st.Status, st.Err)
	}
	well.Store(true)
	if _, err := r.Facts(context.Background(), Call{Tool: "ls", Call: agenttool.Call{Args: []byte(`{}`)}}); err != nil {
		t.Errorf("the next request: %v", err)
	}
}

// An executor that changed is not followed, and the hold may have the tasks
// still: they end detached.
func TestAChangedExecutorLeavesTasksDetached(t *testing.T) {
	t.Parallel()
	h, other := newHolding(t, &offer.HoldOptions{}), newHolding(t, &offer.HoldOptions{})
	box := &pipeBox{t: t, srvs: []connector{h.srv, other.srv}}
	r, err := Dial(context.Background(), box.dial, ConnectOptions{Name: "test", Version: "test", Hold: "h"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	task, _ := h.start(r, "one")
	box.cut(0)
	st := finished(t, task)
	if !errors.Is(st.Err, ErrChanged) || !errors.Is(st.Err, agenttool.ErrTaskDetached) || st.Status.Terminal() {
		t.Fatalf("the task: %s %v, want detached, changed", st.Status, st.Err)
	}
}

// A request of a session whose hold was taken, refused before the connection is
// closed behind it, is ErrTaken.
func TestARefusedRequestOfATakenSessionIsErrTaken(t *testing.T) {
	t.Parallel()
	h := newHolding(t, &offer.HoldOptions{})
	var taken atomic.Bool
	h.srv.AddReceivingMiddleware(func(next sdk.MethodHandler) sdk.MethodHandler {
		return func(ctx context.Context, method string, req sdk.Request) (sdk.Result, error) {
			if taken.Load() {
				return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidRequest, Message: "executor: another connection has taken this hold over", Data: json.RawMessage(`{"reason":"` + handshake.HoldTaken + `"}`)}
			}
			return next(ctx, method, req)
		}
	})
	r, _ := h.dial("h")
	taken.Store(true)
	ls := Call{Tool: "ls", Call: agenttool.Call{ID: "ls", Args: []byte(`{}`)}}
	_, called := r.Call(context.Background(), ls)
	_, read := r.Facts(context.Background(), ls)
	for name, err := range map[string]error{"a call": called, "a reading": read} {
		if !errors.Is(err, ErrTaken) || Reason(err) != handshake.HoldTaken {
			t.Errorf("%s: %v (reason %q)", name, err, Reason(err))
		}
	}
}

// deadLink is a transport whose writes go nowhere once dead is set, as over a
// link that is gone and not yet seen to be.
type deadLink struct {
	io.WriteCloser
	dead *atomic.Bool
}

func (l deadLink) Write(p []byte) (int, error) {
	if l.dead.Load() {
		return len(p), nil
	}
	return l.WriteCloser.Write(p)
}

// Closing over a dead link waits out one timeout, not one for each open task.
// Not parallel: it sets the timeout.
func TestClosingOverADeadLinkWaitsOnce(t *testing.T) {
	was := probeTimeout
	t.Cleanup(func() { probeTimeout = was })
	probeTimeout = time.Second
	for name, id := range map[string]string{"cancelling": "", "leaving": "h"} {
		t.Run(name, func(t *testing.T) {
			h := newHolding(t, &offer.HoldOptions{})
			box := &pipeBox{t: t, srvs: []connector{h.srv}}
			var gone atomic.Bool
			r, err := Dial(context.Background(), func(ctx context.Context) (sdk.Transport, error) {
				tr, err := box.dial(ctx)
				if err != nil {
					return nil, err
				}
				io := tr.(*sdk.IOTransport)
				io.Writer = deadLink{io.Writer, &gone}
				return io, nil
			}, ConnectOptions{Name: "test", Version: "test", Hold: id})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { box.cut(0); r.Close() })
			const n = 6
			for i := range n {
				h.start(r, "t"+strconv.Itoa(i))
			}
			gone.Store(true)
			from := time.Now()
			_ = r.Close()
			if took := time.Since(from); took > n*probeTimeout/2 {
				t.Errorf("Close took %v with %d tasks open", took, n)
			}
		})
	}
}

// A Remote that cannot dial again leaves its tasks detached when the connection
// is lost, for another program.
func TestAConnectionWithNoDialerDetachesItsTasks(t *testing.T) {
	t.Parallel()
	h := newHolding(t, &offer.HoldOptions{})
	box := &pipeBox{t: t, srvs: []connector{h.srv}}
	tr, err := box.dial(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	r, err := Connect(context.Background(), tr, ConnectOptions{Name: "test", Version: "test", Hold: "h"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	task, pid := h.start(r, "one")
	box.cut(0)
	st := finished(t, task)
	if !errors.Is(st.Err, agenttool.ErrTaskDetached) || st.Status.Terminal() {
		t.Fatalf("the task: %s %v, want detached", st.Status, st.Err)
	}
	if dead(pid) {
		t.Fatal("the command ended")
	}
}

// A server that offers no holds, and a Remote that asks for none, are as
// before: Close cancels the tasks, and a lost connection loses them.
func TestWithoutAHoldARemoteIsAsBefore(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		holds *offer.HoldOptions
		id    string
	}{
		"asked, none offered": {nil, "h"},
		"offered, none asked": {&offer.HoldOptions{}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newHolding(t, tc.holds)
			r, box := h.dial(tc.id)
			if hold, ok := r.Hold(); ok {
				t.Fatalf("a hold: %+v", hold)
			}
			task, pid := h.start(r, "one")
			box.cut(0)
			if st := finished(t, task); !errors.Is(st.Err, agenttool.ErrTaskLost) {
				t.Fatalf("after a loss: %s %v", st.Status, st.Err)
			}
			until(t, "the command ends", func() bool { return dead(pid) })
			second, pid := h.start(r, "two")
			if err := r.Close(); err != nil {
				t.Fatal(err)
			}
			if st := finished(t, second); st.Status != agenttool.TaskCancelled {
				t.Errorf("after Close with no hold: %s %v, want cancelled", st.Status, st.Err)
			}
			until(t, "the command ends", func() bool { return dead(pid) })
		})
	}
}

// A program that takes over a hold made with another read limit is told it has
// the hold's.
func TestAHoldFoundWithAnotherReadLimitIsSaid(t *testing.T) {
	t.Parallel()
	h := newHolding(t, &offer.HoldOptions{})
	var w warned
	for _, limit := range []int64{1000, 2000} {
		box := &pipeBox{t: t, srvs: []connector{h.srv}}
		r, err := Dial(context.Background(), box.dial, ConnectOptions{Name: "test", Version: "test", Hold: "h", MaxReadBytes: limit, Warn: w.warn})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { r.Close() })
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.lines) != 1 || !strings.Contains(w.lines[0], "was made with 1000") {
		t.Errorf("warnings: %q", w.lines)
	}
}

// A first connection tells a refusal from an executor not reached, and a redial
// goes on trying where the server says it did not reach what holds the work.
func TestRefusedAndUnreachableAreToldApart(t *testing.T) {
	t.Parallel()
	o := ConnectOptions{Name: "test", Version: "test", Hold: "h"}
	for name, tc := range map[string]struct {
		dial      func(*testing.T) Dialer
		is, isNot error
	}{
		"refused": {func(t *testing.T) Dialer {
			return func(context.Context) (sdk.Transport, error) { return refusing(t, handshake.HoldTerms), nil }
		}, ErrRefused, ErrUnreachable},
		"the holder not reached": {func(t *testing.T) Dialer {
			return func(context.Context) (sdk.Transport, error) { return refusing(t, handshake.HoldUnreachable), nil }
		}, ErrUnreachable, ErrRefused},
		"no transport": {func(*testing.T) Dialer {
			return func(context.Context) (sdk.Transport, error) { return nil, errors.New("no route") }
		}, ErrUnreachable, ErrRefused},
	} {
		t.Run(name, func(t *testing.T) {
			r, err := Dial(context.Background(), tc.dial(t), o)
			if err == nil {
				r.Close()
				t.Fatal("connected")
			}
			if !errors.Is(err, tc.is) || errors.Is(err, tc.isNot) {
				t.Errorf("%v, want %v and not %v", err, tc.is, tc.isNot)
			}
		})
	}
	t.Run("tried again", func(t *testing.T) {
		h := newHolding(t, &offer.HoldOptions{})
		box := &pipeBox{t: t, srvs: []connector{h.srv}}
		var dials atomic.Int64
		r, err := Dial(context.Background(), func(ctx context.Context) (sdk.Transport, error) {
			if dials.Add(1) == 2 {
				return refusing(t, handshake.HoldUnreachable), nil
			}
			return box.dial(ctx)
		}, o)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { r.Close() })
		task, _ := h.start(r, "one")
		box.cut(0)
		h.end("one")
		succeeded(t, task, "one-ended")
		if n := dials.Load(); n != 3 {
			t.Errorf("dialed %d times, want 3", n)
		}
	})
}

// A workspace that is reached and does not hand a task over, for as long as the
// Remote tries to join again, ends that task alone: the Remote goes on.
func TestATaskNotHandedOverEndsAlone(t *testing.T) {
	t.Parallel()
	h := newHolding(t, &offer.HoldOptions{})
	var fail atomic.Bool
	h.srv.AddReceivingMiddleware(func(next sdk.MethodHandler) sdk.MethodHandler {
		return func(ctx context.Context, method string, req sdk.Request) (sdk.Result, error) {
			if method == "tasks/get" && fail.Load() {
				return nil, errors.New("not now")
			}
			return next(ctx, method, req)
		}
	})
	box := &pipeBox{t: t, srvs: []connector{h.srv}}
	r, err := Dial(context.Background(), box.dial, ConnectOptions{Name: "test", Version: "test", Hold: "h", RejoinFor: 500 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	task, _ := h.start(r, "one")
	fail.Store(true)
	box.cut(0)
	st := finished(t, task)
	if !errors.Is(st.Err, agenttool.ErrTaskDetached) || errors.Is(st.Err, ErrUnreachable) || st.Status.Terminal() {
		t.Fatalf("the task: %s %v, want detached, reached", st.Status, st.Err)
	}
	if _, err := r.Facts(context.Background(), Call{Tool: "ls", Call: agenttool.Call{Args: []byte(`{}`)}}); err != nil {
		t.Errorf("the next request: %v", err)
	}
}
