package connect

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agenttool"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/offer"
	"github.com/ChristopherDavenport/workspace-mcp/tools/taskguide"
	"github.com/ChristopherDavenport/workspace-mcp/toolset"
)

// startBackground is a background start of command over r, under a
// harness that takes tasks, so the call comes back as the task it became
// (agenttool RFC 0002). A call that ran in the call instead fails the test.
func startBackground(t *testing.T, r *Remote, command string) agenttool.Task {
	t.Helper()
	res, err := callBackground(agenttool.ContextWithTasks(context.Background(), &agenttool.LocalTasks{}), r, command)
	if err != nil {
		t.Fatal(err)
	}
	if res.Task == nil {
		t.Fatalf("the call ran in the call, not as a task: %q", res.Output.String())
	}
	return res.Task
}

// callBackground is a background start of command through x, with ctx.
func callBackground(ctx context.Context, x Executor, command string) (agenttool.Result, error) {
	args, err := json.Marshal(map[string]string{"action": "start", "command": command})
	if err != nil {
		return agenttool.Result{}, err
	}
	return x.Call(ctx, Call{Tool: "background", Call: agenttool.Call{ID: "b1", Args: args}})
}

// endOf waits for task to end, at most 30 seconds, and reads its end.
func endOf(t *testing.T, task agenttool.Task) agenttool.TaskState {
	t.Helper()
	select {
	case <-task.Done():
	case <-time.After(30 * time.Second):
		t.Fatal("the task did not end")
	}
	st, err := task.State(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// A background call that is still running after its settle is served as
// an MCP task: the call answers with the task, which reads as working
// and says what it runs.
func TestABackgroundCallBecomesAnMCPTask(t *testing.T) {
	s := newServer(t)
	r, _ := s.remote(t)
	task := startBackground(t, r, "sleep 30")
	t.Cleanup(func() { task.Cancel(context.Background()) })
	st, err := task.State(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if task.ID() == "" || st.ID != task.ID() || st.Status != agenttool.TaskWorking || !strings.Contains(st.Message, "sleep 30") {
		t.Errorf("state = %+v (id %q); want a working task that runs sleep 30", st, task.ID())
	}
}

// A task the session cancels ends cancelled, and a task whose command
// ends delivers its end: the exit status and the output it printed,
// read over tasks/get once it has ended.
func TestABackgroundTaskEndsAsItIsCancelledOrFinishes(t *testing.T) {
	for _, c := range []struct {
		name, command string
		cancel        bool
		want          agenttool.TaskStatus
		in            []string // in a completed task's result
		isError       bool     // the result is flagged isError, over the wire too
	}{
		{name: "cancelled", command: "sleep 30", cancel: true, want: agenttool.TaskCancelled},
		{name: "finishes", command: "sleep 2; echo finished", want: agenttool.TaskCompleted, in: []string{"exited 0", "finished"}},
		{name: "exits 3", command: "sleep 2; exit 3", want: agenttool.TaskCompleted, in: []string{"exited 3"}, isError: true},
		{name: "killed", command: "sleep 2; kill -9 $$", want: agenttool.TaskCompleted, in: []string{"exited"}, isError: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newServer(t)
			r, _ := s.remote(t)
			task := startBackground(t, r, c.command)
			if c.cancel {
				if err := task.Cancel(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
			st := endOf(t, task)
			if st.Status != c.want {
				t.Fatalf("status = %s (%q), want %s", st.Status, st.Message, c.want)
			}
			if c.in == nil {
				return
			}
			if st.Result == nil {
				t.Fatalf("a completed task with no result")
			}
			for _, want := range c.in {
				if got := st.Result.Output.String(); !strings.Contains(got, want) {
					t.Errorf("result %q lacks %q", got, want)
				}
			}
			if st.Result.IsError != c.isError {
				t.Errorf("IsError = %v, want %v (%q)", st.Result.IsError, c.isError, st.Result.Output.String())
			}
		})
	}
}

// A task is found again on the connection that started it, as the
// in-process path finds a task whose session is still running. A session
// on another connection, or a tool the executor lacks, finds it lost
// (agenttool.ErrTaskLost), as the in-process background tool does once
// the session that started its process has ended.
func TestAResumedBackgroundTaskIsFoundOnItsConnection(t *testing.T) {
	for _, c := range []struct {
		name string
		same bool   // the session that started the task resumes it
		tool string // the tool the record names
		want bool   // found: otherwise lost
	}{
		{name: "the same session finds it", same: true, tool: "background", want: true},
		{name: "another connection finds it lost", tool: "background"},
		{name: "a tool the executor lacks finds it lost", same: true, tool: "gone"},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			s := newServer(t)
			r, _ := s.remote(t)
			task := startBackground(t, r, "sleep 30")
			t.Cleanup(func() { task.Cancel(ctx) })
			started := agenttool.Background{Phase: agenttool.BackgroundStarted, Kind: agenttool.BackgroundKindTask, ID: task.ID()}
			resumer := r
			if !c.same {
				resumer, _ = s.remote(t)
			}
			got, err := resumer.ResumeTask(ctx, c.tool, started)
			if !c.want {
				if !errors.Is(err, agenttool.ErrTaskLost) {
					t.Errorf("ResumeTask = %v, %v; want ErrTaskLost", got, err)
				}
				return
			}
			if err != nil || got.ID() != task.ID() {
				t.Fatalf("ResumeTask = %v, %v; want task %s", got, err, task.ID())
			}
			if st, err := got.State(ctx); err != nil || st.Status != agenttool.TaskWorking {
				t.Errorf("the found task's state = %+v, %v; want working", st, err)
			}
		})
	}
}

// The in-process background tool loses a task whose record names no
// process to find again, as the served one does across connections.
func TestTheInProcessBackgroundTaskIsLostOnResume(t *testing.T) {
	x, _ := newInProcess(t, toolset.Standard())
	r, ok := x.(TaskResumer)
	if !ok {
		t.Fatal("the in-process executor is not a TaskResumer")
	}
	started := agenttool.Background{Phase: agenttool.BackgroundStarted, Kind: agenttool.BackgroundKindTask, ID: "t1"}
	if _, err := r.ResumeTask(context.Background(), "background", started); !errors.Is(err, agenttool.ErrTaskLost) {
		t.Errorf("ResumeTask = %v, want ErrTaskLost", err)
	}
}

// Over the wire the background tool's description says its output is not
// available there; in process it does not.
func TestTheBackgroundDescriptionSaysOutputIsNotAvailableOverTheWire(t *testing.T) {
	ctx := context.Background()
	local, _ := newInProcess(t, toolset.Standard())
	s := newServer(t)
	served, _ := s.remote(t)
	const note = "Over this connection a task's output is not available yet"
	for _, c := range []struct {
		name string
		x    Executor
		want bool
	}{
		{name: "in process", x: local, want: false},
		{name: "served", x: served, want: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			tools, err := c.x.Tools(ctx)
			if err != nil {
				t.Fatal(err)
			}
			for _, tl := range tools {
				if tl.Name() != "background" {
					continue
				}
				if got := strings.Contains(tl.Definition.Description, note); got != c.want {
					t.Errorf("the description says the output is not available = %v, want %v:\n%s", got, c.want, tl.Definition.Description)
				}
				return
			}
			t.Fatal("no background tool")
		})
	}
}

// Over HTTP no task is made, so the background description says the
// process is left to run on, that its end is not delivered, and names no
// task tool the model cannot reach there.
func TestTheBackgroundDescriptionSaysNoTaskIsMadeOverHTTP(t *testing.T) {
	ctx := context.Background()
	x := dialHTTP(t, newServer(t).serveHTTP(t).URL, offer.KeepAlive)
	tools, err := x.Tools(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, tl := range tools {
		if tl.Name() != "background" {
			continue
		}
		d := tl.Definition.Description
		for _, want := range []string{"left to run on after the call returns", "its end is not delivered to you"} {
			if !strings.Contains(d, want) {
				t.Errorf("the description lacks %q:\n%s", want, d)
			}
		}
		for _, not := range []string{"comes to you by itself", "as a message", taskguide.OutputTool, taskguide.CancelTool, taskguide.ListTool, "wakes you"} {
			if strings.Contains(d, not) {
				t.Errorf("the description says %q, which HTTP does not give:\n%s", not, d)
			}
		}
		return
	}
	t.Fatal("no background tool")
}

// Over HTTP no task is offered (HTTPTransport), so a background call
// returns at once whether its context takes tasks or not, as it did before
// tasks; over a stdio or in-memory connection a call whose context takes
// tasks becomes one, and one whose context takes none runs in the call.
func TestABackgroundCallReturnsAtOnceWhereTheCallerTakesNoTask(t *testing.T) {
	for _, c := range []struct {
		name  string
		http  bool // over HTTP
		tasks bool // the call's context takes tasks
		task  bool // so the call comes back as one
	}{
		{name: "over HTTP, no tasks", http: true},
		{name: "over HTTP, tasks on the context", http: true, tasks: true},
		{name: "in memory, no tasks"},
		{name: "in memory, tasks on the context", tasks: true, task: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			if c.tasks {
				ctx = agenttool.ContextWithTasks(ctx, &agenttool.LocalTasks{})
			}
			s := newServer(t)
			var x Executor
			if c.http {
				x = dialHTTP(t, s.serveHTTP(t).URL, offer.KeepAlive)
			} else {
				x, _ = s.remote(t)
			}
			began := time.Now()
			res, err := callBackground(ctx, x, "sleep 5")
			if err != nil {
				t.Fatal(err)
			}
			if took := time.Since(began); took > 3*time.Second {
				t.Errorf("the call took %v; a sleep 5 should return at once", took)
			}
			if (res.Task != nil) != c.task {
				t.Fatalf("task = %v, want %v: %q", res.Task != nil, c.task, res.Output.String())
			}
			if res.Task != nil {
				t.Cleanup(func() { res.Task.Cancel(context.Background()) })
			}
		})
	}
}

// The first result of a background task says what the model may do with
// it: in process it names task_output, which reads its output; served,
// where MCP carries no output, it names only task_cancel.
func TestTheFirstResultOfABackgroundTaskPromisesOutputOnlyWhereItIsKept(t *testing.T) {
	for _, c := range []struct {
		name   string
		served bool
	}{
		{name: "in process", served: false},
		{name: "served", served: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			var x Executor
			if c.served {
				x, _ = newServer(t).remote(t)
			} else {
				x, _ = newInProcess(t, toolset.Standard())
			}
			ctx := agenttool.ContextWithTasks(context.Background(), &agenttool.LocalTasks{})
			res, err := callBackground(ctx, x, "sleep 30")
			if err != nil {
				t.Fatal(err)
			}
			if res.Task == nil {
				t.Fatalf("the call ran in the call: %q", res.Output.String())
			}
			t.Cleanup(func() { res.Task.Cancel(context.Background()) })
			got := res.Output.String()
			if !strings.Contains(got, res.Task.ID()) {
				t.Errorf("the result does not name the task %s:\n%s", res.Task.ID(), got)
			}
			if has := strings.Contains(got, taskguide.OutputTool); has == c.served {
				t.Errorf("the result names %s = %v, want %v:\n%s", taskguide.OutputTool, has, !c.served, got)
			}
			if !strings.Contains(got, taskguide.CancelTool) {
				t.Errorf("the result does not name %s:\n%s", taskguide.CancelTool, got)
			}
		})
	}
}

// A connection lost while its task runs ends the task as lost, with the
// executor connection's message, and the Remote is not closed: stdio, a
// connection cut as a process killed, and in memory, the session ended.
func TestALostConnectionEndsItsTaskAsLost(t *testing.T) {
	for _, c := range []struct {
		name string
		lose func(t *testing.T, s executorServer, b *pipeBox, ss *sdk.ServerSession)
	}{
		{name: "stdio, the connection cut", lose: func(_ *testing.T, _ executorServer, b *pipeBox, _ *sdk.ServerSession) { b.cut(0) }},
		{name: "in memory, the session ends", lose: func(_ *testing.T, _ executorServer, _ *pipeBox, ss *sdk.ServerSession) { ss.Close() }},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newServer(t)
			b := &pipeBox{srvs: []connector{s.srv}}
			var r *Remote
			var ss *sdk.ServerSession
			if c.name == "in memory, the session ends" {
				r, ss = s.remote(t)
			} else {
				r, _ = dialBox(t, b)
			}
			task := startBackground(t, r, "sleep 30")
			c.lose(t, s, b, ss)
			st := endOf(t, task)
			if st.Status != agenttool.TaskFailed || !errors.Is(st.Err, agenttool.ErrTaskLost) {
				t.Fatalf("state = %s (%v), want failed and lost", st.Status, st.Err)
			}
			if want := "the executor connection was lost"; !strings.HasSuffix(st.Err.Error(), want) || st.Message != st.Err.Error() {
				t.Errorf("the end says %q (message %q), want it to end with %q", st.Err, st.Message, want)
			}
			if r.isClosed() {
				t.Error("the Remote closed with the connection")
			}
		})
	}
}

// A task of a connection lost is not found again by the redialed session
// (a new session on the executor), which finds it lost; the redialed
// connection works, and the task's end was the loss, not a detach.
func TestAResumeAfterARedialFindsItsTaskLost(t *testing.T) {
	ctx := context.Background()
	s := newServer(t)
	b := &pipeBox{srvs: []connector{s.srv}}
	r, _ := dialBox(t, b)
	task := startBackground(t, r, "sleep 30")
	started := agenttool.Background{Phase: agenttool.BackgroundStarted, Kind: agenttool.BackgroundKindTask, ID: task.ID()}
	b.cut(0)
	if st := endOf(t, task); !errors.Is(st.Err, agenttool.ErrTaskLost) {
		t.Fatalf("the task ended %s (%v), want lost", st.Status, st.Err)
	}
	if err := os.WriteFile(filepath.Join(s.dir, "notes.txt"), []byte("notes\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := r.Call(ctx, readCall)
	if err != nil || !strings.Contains(res.Output.String(), "notes") {
		t.Fatalf("the redialed connection: %q, %v", res.Output.String(), err)
	}
	if n := b.dialed(); n != 2 {
		t.Errorf("dialed %d times, want 2", n)
	}
	if got, err := r.ResumeTask(ctx, "background", started); !errors.Is(err, agenttool.ErrTaskLost) {
		t.Errorf("ResumeTask = %v, %v; want ErrTaskLost", got, err)
	}
}

// Closing the Remote ends its tasks as cancelled, session closed, as
// the process ends in process; a task cancelled by the model ends as
// cancelled. Either way its process is dead when the task has ended.
func TestAStoppedTaskEndsItsProcess(t *testing.T) {
	for _, c := range []struct {
		name string
		stop func(r *Remote, task agenttool.Task) error
		want string // the end's message
	}{
		{name: "the Remote closes", stop: func(r *Remote, _ agenttool.Task) error { return r.Close() }, want: "session closed"},
		{name: "the task is cancelled", stop: func(_ *Remote, task agenttool.Task) error {
			return task.Cancel(context.Background())
		}, want: ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newServer(t)
			r, _ := s.remote(t)
			task := startBackground(t, r, "echo $$ > pid.txt; exec sleep 30")
			pid := taskPidOf(t, s.dir)
			if err := c.stop(r, task); err != nil {
				t.Fatal(err)
			}
			st := endOf(t, task)
			if st.Status != agenttool.TaskCancelled || st.Message != c.want {
				t.Errorf("the end = %s %q, want cancelled %q", st.Status, st.Message, c.want)
			}
			waitGone(t, pid)
		})
	}
}

// taskPidOf waits for the command to write its pid to pid.txt in dir.
func taskPidOf(t *testing.T, dir string) int {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if b, err := os.ReadFile(filepath.Join(dir, "pid.txt")); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && pid > 0 {
				return pid
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("the command never wrote its pid")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// waitGone waits for the process pid to be gone, at most 10 seconds.
func waitGone(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for errors.Is(syscall.Kill(pid, 0), nil) {
		if time.Now().After(deadline) {
			t.Fatalf("process %d is still running", pid)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A task's wrapper keeps the optional interfaces of the task it wraps,
// and no others.
func TestAWrappedTaskKeepsTheOptionalInterfacesOfItsTask(t *testing.T) {
	for _, c := range []struct {
		name         string
		inner        agenttool.Task
		answers, out bool
	}{
		{name: "plain", inner: plainTask{id: "p"}},
		{name: "answers", inner: answerTaskOf{plainTask{id: "a"}}, answers: true},
		{name: "output", inner: outputTaskOf{plainTask{id: "o"}}, out: true},
		{name: "both", inner: bothTaskOf{plainTask{id: "b"}}, answers: true, out: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := &Remote{}
			r.ctx, r.cancel = context.WithCancel(context.Background())
			t.Cleanup(r.cancel)
			got := r.track(&conn{ended: make(chan struct{})}, c.inner)
			_, answers := got.(agenttool.TaskAnswerer)
			_, out := got.(agenttool.TaskOutput)
			if answers != c.answers || out != c.out {
				t.Errorf("answers %v, output %v; want %v, %v", answers, out, c.answers, c.out)
			}
			if got.ID() != c.inner.ID() {
				t.Errorf("ID %q, want %q", got.ID(), c.inner.ID())
			}
		})
	}
}

// plainTask is a task that only has its handle; the others add what the
// wrapper must keep.
type plainTask struct{ id string }

func (p plainTask) ID() string { return p.id }
func (p plainTask) State(context.Context) (agenttool.TaskState, error) {
	return agenttool.TaskState{ID: p.id, Status: agenttool.TaskWorking}, nil
}
func (p plainTask) Done() <-chan struct{}        { return make(chan struct{}) }
func (p plainTask) Cancel(context.Context) error { return nil }

type answerTaskOf struct{ plainTask }

func (answerTaskOf) Answer(context.Context, string, agenttool.Answer) error { return nil }

type outputTaskOf struct{ plainTask }

func (outputTaskOf) Output(context.Context, int64) ([]byte, int64, error) { return nil, 0, nil }

type bothTaskOf struct{ plainTask }

func (bothTaskOf) Answer(context.Context, string, agenttool.Answer) error { return nil }
func (bothTaskOf) Output(context.Context, int64) ([]byte, int64, error)   { return nil, 0, nil }

// A bash command that fails is an error result on the wire too: the
// same text as a good end, isError set, over the MCP round trip.
func TestABashFailureIsAnErrorResultOverTheWire(t *testing.T) {
	for _, c := range []struct {
		name, command, want string
		isError             bool
	}{
		{name: "exit 0", command: "echo hi", want: "hi\n[exit 0]"},
		{name: "exit 3", command: "echo hi; exit 3", want: "hi\n[exit 3]", isError: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newServer(t)
			r, _ := s.remote(t)
			args, _ := json.Marshal(map[string]string{"command": c.command})
			res, err := r.Call(context.Background(), Call{Tool: "bash", Call: agenttool.Call{ID: "b1", Args: args}})
			// The MCP client reads isError as a Go error whose message is
			// the text, with IsError on the result.
			got := res.Output.String()
			if err != nil {
				if !c.isError {
					t.Fatal(err)
				}
				got = err.Error()
			} else if c.isError {
				t.Errorf("no error for a failed command: %q", got)
			}
			if got != c.want {
				t.Errorf("text %q, want %q", got, c.want)
			}
			if res.IsError != c.isError {
				t.Errorf("IsError = %v, want %v", res.IsError, c.isError)
			}
		})
	}
}
