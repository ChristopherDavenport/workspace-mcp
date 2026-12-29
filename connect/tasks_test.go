package connect

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agenttool"
	tasktools "github.com/ChristopherDavenport/agentturn/tools/tasks"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/internal/taskwrap"
	"github.com/ChristopherDavenport/workspace-mcp/offer"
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
	if task.ID() == "" || st.ID != task.ID() || st.Status != agenttool.TaskWorking || agenttool.AboutOf(task) != "sleep 30" {
		t.Errorf("state = %+v (id %q), about %q; want a working task that runs sleep 30", st, task.ID(), agenttool.AboutOf(task))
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

// Over the wire a running task's output can be read, so the background
// tool is described as it is in process.
func TestTheBackgroundDescriptionIsTheSameOverTheWire(t *testing.T) {
	ctx := context.Background()
	local, _ := newInProcess(t, toolset.Standard())
	s := newServer(t)
	served, _ := s.remote(t)
	description := func(x Executor) string {
		t.Helper()
		tools, err := x.Tools(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, tl := range tools {
			if tl.Name() == "background" {
				return tl.Definition.Description
			}
		}
		t.Fatal("no background tool")
		return ""
	}
	want := description(local)
	if got := description(served); got != want || !strings.Contains(got, "Look at its output early with "+tasktools.OutputTool) {
		t.Errorf("served:\n%s\nin process:\n%s", got, want)
	}
}

// outputFrom reads task's output from since until there is some, at most 30
// seconds, and returns it with the offset after it.
func outputFrom(t *testing.T, task agenttool.Task, since int64) (string, int64) {
	t.Helper()
	out, ok := task.(agenttool.TaskOutput)
	if !ok {
		t.Fatalf("the task %T keeps no output", task)
	}
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		text, next, err := out.Output(context.Background(), since)
		if err != nil {
			t.Fatal(err)
		}
		if len(text) > 0 {
			return string(text), next
		}
		if time.Now().After(deadline) {
			t.Fatalf("no output from %d", since)
		}
	}
}

// readsItsOutputWhileItRuns starts, over r, a command in dir that prints a
// line, waits for the test, prints another and waits again. The first is
// read while it runs, then the second alone from the offset after it; once
// it has ended its result carries what the tool had not shown, and there is
// no output left to read.
func readsItsOutputWhileItRuns(t *testing.T, r *Remote, dir string) {
	t.Helper()
	task := startBackground(t, r, "while [ ! -e start ]; do sleep 0.05; done; echo one; while [ ! -e go ]; do sleep 0.05; done; echo two; while [ ! -e end ]; do sleep 0.05; done")
	release := func(name string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	release("start")
	first, next := outputFrom(t, task, 0)
	if first != "one\n" || next != 4 {
		t.Fatalf("while running: %q, %d", first, next)
	}
	release("go")
	second, next := outputFrom(t, task, next)
	if second != "two\n" || next != 8 {
		t.Fatalf("from the offset: %q, %d", second, next)
	}
	release("end")
	st := endOf(t, task)
	if st.Status != agenttool.TaskCompleted || st.Result == nil {
		t.Fatalf("end %+v", st)
	}
	// The state line names the command; the output follows it. Neither line
	// was printed when the start call returned, and reading the task's
	// output is not the model being shown it, so the end carries both.
	if _, unread, _ := strings.Cut(st.Result.Output.String(), "\n"); unread != "one\ntwo" {
		t.Errorf("the result carries %q: %q", unread, st.Result.Output.String())
	}
	text, after, err := task.(agenttool.TaskOutput).Output(context.Background(), 0)
	if err != nil || len(text) != 0 || after != 8 {
		t.Errorf("once ended: %q, %d, %v", text, after, err)
	}
}

// The output of a command running behind a served offering is read over MCP
// while it runs.
func TestARunningTasksOutputIsReadOverTheWire(t *testing.T) {
	s := newServer(t)
	r, _ := s.remote(t)
	readsItsOutputWhileItRuns(t, r, s.dir)
}

// Over HTTP no task is made, so the background tool offers its own actions,
// says that no message comes, and names no task tool the model cannot reach
// there.
func TestTheBackgroundToolOffersItsOwnActionsOverHTTP(t *testing.T) {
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
		for _, want := range []string{"list shows the processes", "No message comes when a process ends"} {
			if !strings.Contains(d, want) {
				t.Errorf("the description lacks %q:\n%s", want, d)
			}
		}
		for _, not := range []string{"comes to you by itself", "as a message", tasktools.OutputTool, tasktools.CancelTool, tasktools.ListTool, "wakes you"} {
			if strings.Contains(d, not) {
				t.Errorf("the description says %q, which HTTP does not give:\n%s", not, d)
			}
		}
		return
	}
	t.Fatal("no background tool")
}

// Over HTTP no task is offered (HTTPTransport), nor with NoTasks, so a background call
// returns at once whether its context takes tasks or not, as it did before
// tasks; over a stdio or in-memory connection a call whose context takes
// tasks becomes one, and one whose context takes none runs in the call.
func TestABackgroundCallReturnsAtOnceWhereTheCallerTakesNoTask(t *testing.T) {
	for _, c := range []struct {
		name  string
		http  bool // over HTTP
		none  bool // connected with NoTasks
		tasks bool // the call's context takes tasks
		task  bool // so the call comes back as one
	}{
		{name: "over HTTP, no tasks", http: true},
		{name: "over HTTP, tasks on the context", http: true, tasks: true},
		{name: "in memory, no tasks"},
		{name: "in memory, tasks on the context", tasks: true, task: true},
		{name: "in memory, NoTasks, tasks on the context", none: true, tasks: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			if c.tasks {
				ctx = agenttool.ContextWithTasks(ctx, &agenttool.LocalTasks{})
			}
			s := newServer(t)
			var x Executor
			switch {
			case c.http:
				x = dialHTTP(t, s.serveHTTP(t).URL, offer.KeepAlive)
			case c.none:
				x = s.withoutTasks(t)
			default:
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
// it, in process and served alike: task_output reads its output, and
// task_cancel stops it.
func TestTheFirstResultOfABackgroundTaskNamesTheTaskTools(t *testing.T) {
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
			for _, tool := range []string{tasktools.OutputTool, tasktools.CancelTool} {
				if !strings.Contains(got, tool) {
					t.Errorf("the result does not name %s:\n%s", tool, got)
				}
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
// and no others: all eight combinations.
func TestAWrappedTaskKeepsTheOptionalInterfacesOfItsTask(t *testing.T) {
	for bits := range 8 {
		answers, out, notifies := bits&1 != 0, bits&2 != 0, bits&4 != 0
		t.Run(fmt.Sprintf("answers=%v,output=%v,notifies=%v", answers, out, notifies), func(t *testing.T) {
			r := &Remote{}
			r.ctx, r.cancel = context.WithCancel(context.Background())
			t.Cleanup(r.cancel)
			inner := taskOf(plainTask{id: "t"}, answers, out, notifies)
			got := r.track(&conn{ended: make(chan struct{})}, inner)
			_, a := got.(agenttool.TaskAnswerer)
			_, o := got.(agenttool.TaskOutput)
			_, n := got.(agenttool.TaskNotifier)
			if a != answers || o != out || n != notifies {
				t.Errorf("answers %v, output %v, notifies %v; want %v, %v, %v", a, o, n, answers, out, notifies)
			}
			if got.ID() != "t" || agenttool.AboutOf(got) != "a job" {
				t.Errorf("ID %q, about %q", got.ID(), agenttool.AboutOf(got))
			}
		})
	}
}

// taskOf is base with the optional interfaces asked for.
func taskOf(base plainTask, answers, out, notifies bool) agenttool.Task {
	var (
		a agenttool.TaskAnswerer
		o agenttool.TaskOutput
		n agenttool.TaskNotifier
	)
	if answers {
		a = answerTaskOf{base}
	}
	if out {
		o = outputTaskOf{base}
	}
	if notifies {
		n = newChangingTask()
	}
	return taskwrap.With(fakeBase{base}, a, o, n)
}

// fakeBase is a plainTask as taskwrap takes it.
type fakeBase struct{ plainTask }

func (fakeBase) Wrapper() any         { return nil }
func (fakeBase) About() string        { return "a job" }
func (fakeBase) Ref() json.RawMessage { return nil }

// changingTask is a task that says when it changes, as the test makes it.
type changingTask struct {
	mu      sync.Mutex
	changed chan struct{}
	done    chan struct{}
	st      agenttool.TaskState
	reads   int
}

func newChangingTask() *changingTask {
	return &changingTask{changed: make(chan struct{}), done: make(chan struct{}), st: agenttool.TaskState{ID: "c", Status: agenttool.TaskWorking}}
}

func (c *changingTask) ID() string                   { return "c" }
func (c *changingTask) Done() <-chan struct{}        { return c.done }
func (c *changingTask) Cancel(context.Context) error { return nil }

func (c *changingTask) State(context.Context) (agenttool.TaskState, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.reads++
	return c.st, nil
}

func (c *changingTask) Changed() <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.changed
}

// change sets the message, and ends the task with end.
func (c *changingTask) change(message string, end bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.st.Message = message
	if end {
		c.st.Status = agenttool.TaskCompleted
		close(c.done)
		close(c.changed)
		return
	}
	close(c.changed)
	c.changed = make(chan struct{})
}

// woken waits for ch to close, failing the test after 10 seconds.
func woken(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		t.Fatal("the watcher was not woken")
	}
}

// open fails the test if ch is closed.
func open(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
		t.Fatal("the channel is closed and nothing changed")
	case <-time.After(20 * time.Millisecond):
	}
}

// A watcher of a Remote's task is woken by the executor's task's changes and
// end, without reading the state, and by what ends the task here alone: the
// Remote closing and the connection lost.
func TestAWatcherOfATaskIsWoken(t *testing.T) {
	for _, c := range []struct {
		name   string
		wake   func(r *Remote, b *pipeBox, inner *changingTask)
		status agenttool.TaskStatus
		ends   bool
	}{
		{name: "a change", wake: func(_ *Remote, _ *pipeBox, inner *changingTask) { inner.change("half", false) }, status: agenttool.TaskWorking},
		{name: "the task ends", wake: func(_ *Remote, _ *pipeBox, inner *changingTask) { inner.change("done", true) }, status: agenttool.TaskCompleted, ends: true},
		{name: "the Remote closes", wake: func(r *Remote, _ *pipeBox, _ *changingTask) { r.Close() }, status: agenttool.TaskCancelled, ends: true},
		{name: "the connection is lost", wake: func(_ *Remote, b *pipeBox, _ *changingTask) { b.cut(0) }, status: agenttool.TaskFailed, ends: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			b, _, _ := testBox(t)
			r, _ := dialBox(t, b)
			inner := newChangingTask()
			task := r.track(currentOf(t, r), inner)
			n := task.(agenttool.TaskNotifier)
			ch := n.Changed()
			if again := n.Changed(); again != ch {
				t.Error("two watchers before a change got two channels")
			}
			open(t, ch)
			if inner.reads != 0 {
				t.Errorf("%d reads of the state before anything changed", inner.reads)
			}
			c.wake(r, b, inner)
			woken(t, ch)
			st, err := task.State(context.Background())
			if err != nil || st.Status != c.status {
				t.Fatalf("state %+v, %v; want %s", st, err, c.status)
			}
			next := n.Changed()
			if c.ends {
				woken(t, next)
				woken(t, task.Done())
				return
			}
			open(t, next)
			// The next change wakes too.
			inner.change("more", false)
			woken(t, next)
		})
	}
}

// A watcher of an executor's background task, which gets a channel, reads the
// state and waits, with no timer of its own, is woken for the task's end.
func TestAWatcherOfABackgroundTaskNeedNotPoll(t *testing.T) {
	ctx := context.Background()
	s := newServer(t)
	r, _ := s.remote(t)
	task := startBackground(t, r, "sleep 2; echo finished")
	n, ok := task.(agenttool.TaskNotifier)
	if !ok {
		t.Fatal("a Remote's task is not a TaskNotifier")
	}
	deadline := time.After(30 * time.Second)
	for {
		ch := n.Changed()
		st, err := task.State(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if st.Status.Terminal() {
			if st.Status != agenttool.TaskCompleted {
				t.Errorf("state %+v", st)
			}
			return
		}
		select {
		case <-ch:
		case <-deadline:
			t.Fatal("no wake for the task's end")
		}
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
			// A failed command is a result with IsError and no Go error,
			// as in process.
			if err != nil {
				t.Fatalf("a Go error: %v", err)
			}
			got := res.Output.String()
			if got != c.want {
				t.Errorf("text %q, want %q", got, c.want)
			}
			if res.IsError != c.isError {
				t.Errorf("IsError = %v, want %v", res.IsError, c.isError)
			}
		})
	}
}
