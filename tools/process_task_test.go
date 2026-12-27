package tools

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agenttool"
)

// Under a harness that takes tasks (agenttool RFC 0002), a start still running after the settle hands back a task:
// the immediate result says so, its output reaches the task's writer,
// and its end is the task's result.
func TestAStartUnderTasksBecomesATask(t *testing.T) {
	dir := t.TempDir()
	pt := Process(newWS(t, dir), 0)
	tasks := &agenttool.LocalTasks{KeepOutput: 4096}
	ctx := agenttool.ContextWithTasks(context.Background(), tasks)
	args := `{"action":"start","command":"echo first; while [ ! -e go ]; do sleep 0.05; done; echo last"}`
	res, err := pt.Execute(ctx, agenttool.Call{ID: "c1", Args: json.RawMessage(args)})
	if err != nil {
		t.Fatal(err)
	}
	if res.Task == nil || !strings.Contains(res.Output.Text, "running as task "+res.Task.ID()) || !strings.Contains(res.Output.Text, "do not poll") {
		t.Fatalf("immediate result %q, task %v", res.Output.Text, res.Task)
	}
	// What it printed is read while it runs: the task's work copies the
	// process's output to it, what came before the task among it.
	output := res.Task.(agenttool.TaskOutput)
	var running []byte
	for deadline := time.Now().Add(10 * time.Second); string(running) != "first\n"; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("task output while running %q", running)
		}
		running, _, _ = output.Output(context.Background(), 0)
	}
	if err := os.WriteFile(filepath.Join(dir, "go"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	select {
	case <-res.Task.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("the task did not end")
	}
	st, _ := res.Task.State(context.Background())
	if st.Status != agenttool.TaskCompleted || st.Result == nil || !strings.Contains(st.Result.Output.Text, "exited 0") || !strings.Contains(st.Result.Output.Text, "last") {
		t.Fatalf("end %+v result %+v", st, st.Result)
	}
	// The output is let go with the end: what is delivered is the result.
	if out, next, err := output.Output(context.Background(), 0); err != nil || len(out) != 0 || next != int64(len("first\nlast\n")) {
		t.Fatalf("task output once ended %q, %d, %v", out, next, err)
	}
}

// heldTasks runs a task's work only once hold returns, as a busy machine, or a harness that
// queues its tasks, may.
type heldTasks struct {
	agenttool.LocalTasks
	hold func()
}

func (h *heldTasks) Start(ctx context.Context, fn agenttool.TaskFunc) (agenttool.Task, error) {
	return h.LocalTasks.Start(ctx, func(w context.Context) (agenttool.Result, error) {
		h.hold()
		return fn(w)
	})
}

// A task says what it runs when it is handed back, however late its work starts; work that
// is held until after the call does not hold the call.
func TestATaskSaysWhatItRunsAsItIsHandedBack(t *testing.T) {
	answered := make(chan struct{})
	for _, c := range []struct {
		name string
		hold func()
		want string
	}{
		{"work that starts late", func() { time.Sleep(200 * time.Millisecond) }, "running: sleep 30"},
		{"work held until the call answered", func() { <-answered }, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			if c.want == "" {
				old := sayWait
				sayWait = 50 * time.Millisecond
				t.Cleanup(func() { sayWait = old })
			}
			pt := Process(newWS(t, t.TempDir()), 0)
			ctx := agenttool.ContextWithTasks(context.Background(), &heldTasks{hold: c.hold})
			res, err := pt.Execute(ctx, agenttool.Call{ID: "c1", Args: json.RawMessage(`{"action":"start","command":"sleep 30"}`)})
			if err != nil || res.Task == nil {
				t.Fatalf("%+v %v", res, err)
			}
			// What it is about is there however late the work starts.
			if about := agenttool.AboutOf(res.Task); about != "sleep 30" {
				t.Errorf("about %q", about)
			}
			st, err := res.Task.State(context.Background())
			if err != nil || st.Message != c.want {
				t.Errorf("message %q, %v; want %q", st.Message, err, c.want)
			}
			if c.want == "" {
				close(answered)
			}
			_ = res.Task.Cancel(context.Background())
			select {
			case <-res.Task.Done():
			case <-time.After(10 * time.Second):
				t.Fatal("cancel did not end the task")
			}
		})
	}
}

// The result of a task's process carries the last 16 KiB of the output the
// model has not read, and says how much was left out.
func TestATasksResultCarriesTheLast16KiBUnread(t *testing.T) {
	dir := t.TempDir()
	pt := Process(newWS(t, dir), 0)
	ctx := agenttool.ContextWithTasks(context.Background(), &agenttool.LocalTasks{})
	args := `{"action":"start","command":"while [ ! -e start ]; do sleep 0.05; done; head -c 40000 /dev/zero | tr '\\0' x"}`
	res, err := pt.Execute(ctx, agenttool.Call{ID: "c1", Args: json.RawMessage(args)})
	if err != nil || res.Task == nil {
		t.Fatalf("%+v %v", res, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "start"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case <-res.Task.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("the task did not end")
	}
	st, _ := res.Task.State(context.Background())
	if st.Result == nil {
		t.Fatalf("state %+v", st)
	}
	_, tail, ok := strings.Cut(st.Result.Output.Text, "\n[23616 bytes of unread output left out; the last 16384 follow]\n")
	if !ok || tail != strings.Repeat("x", 16384) {
		t.Fatalf("result of %d bytes: %.300q", len(st.Result.Output.Text), st.Result.Output.Text)
	}
}

// Cancelling the task a start became ends the process, and the task
// ends cancelled with the reason given.
func TestCancellingTheTaskStopsTheProcess(t *testing.T) {
	pt := Process(newWS(t, t.TempDir()), 0)
	ctx := agenttool.ContextWithTasks(context.Background(), &agenttool.LocalTasks{})
	args := `{"action":"start","command":"sleep 30"}`
	res, err := pt.Execute(ctx, agenttool.Call{ID: "c1", Args: json.RawMessage(args)})
	if err != nil || res.Task == nil {
		t.Fatalf("%+v %v", res, err)
	}
	_ = res.Task.Cancel(agenttool.ContextWithCancelReason(context.Background(), "by the model"))
	select {
	case <-res.Task.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("cancel did not end the task")
	}
	st, _ := res.Task.State(context.Background())
	if st.Status != agenttool.TaskCancelled || st.Message != "by the model" {
		t.Fatalf("state %+v", st)
	}
	list, _ := call(context.Background(), pt, `{"action":"list"}`)
	if strings.Contains(list, "running") {
		t.Fatalf("still running: %q", list)
	}
}

// The model is offered one set of verbs: background
// only starts, its description points at the task tools, and under a
// harness that takes tasks the old list, output, wait and stop are
// refused with the task tool to use instead. Without tasks they still
// answer (process_test.go).
func TestTheBackgroundToolOffersOnlyStart(t *testing.T) {
	pt := Process(newWS(t, t.TempDir()), 0)
	var schema struct {
		Properties map[string]struct {
			Enum []string `json:"enum"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(pt.Parameters(), &schema); err != nil {
		t.Fatal(err)
	}
	if got := schema.Properties["action"].Enum; len(got) != 1 || got[0] != "start" {
		t.Errorf("action enum = %v, want [start]", got)
	}
	for _, gone := range []string{"id", "timeout_seconds"} {
		if _, ok := schema.Properties[gone]; ok {
			t.Errorf("the model is offered %s", gone)
		}
	}
	for _, want := range []string{"task_output", "task_cancel", "tasks", "To wait for it, end your turn"} {
		if !strings.Contains(pt.Description(), want) {
			t.Errorf("description lacks %s: %s", want, pt.Description())
		}
	}
	ctx := agenttool.ContextWithTasks(context.Background(), &agenttool.LocalTasks{})
	res, err := pt.Execute(ctx, agenttool.Call{ID: "c1", Args: json.RawMessage(`{"action":"start","command":"sleep 30"}`)})
	if err != nil || res.Task == nil {
		t.Fatalf("%+v %v", res, err)
	}
	defer func() { _ = res.Task.Cancel(context.Background()); <-res.Task.Done() }()
	for action, want := range map[string]string{
		`{"action":"list"}`:          "tasks lists it",
		`{"action":"output","id":1}`: "task_output reads it",
		`{"action":"wait","id":1}`:   "ending your turn waits for it",
		`{"action":"stop","id":1}`:   "task_cancel stops it",
		`{"action":"stop","ID":1}`:   `"ID"`,
	} {
		_, err := pt.Execute(ctx, agenttool.Call{ID: "c2", Args: json.RawMessage(action)})
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s under tasks: %v, want an error naming %q", action, err, want)
		}
	}
	select {
	case <-res.Task.Done():
		t.Error("a refused stop ended the process")
	default:
	}
}

// A process that became a task keeps its message at the last line of its
// output as the output comes: a client that cannot read the output sees
// where it is. Blank lines do not count, and the end sets the last line.
func TestATaskMessageIsTheLastLineOfItsOutput(t *testing.T) {
	pt := Process(newWS(t, t.TempDir()), 0)
	tasks := &agenttool.LocalTasks{KeepOutput: 4096}
	ctx := agenttool.ContextWithTasks(context.Background(), tasks)
	args := `{"action":"start","command":"echo alpha; echo beta; sleep 3; echo gamma; echo; echo"}`
	res, err := pt.Execute(ctx, agenttool.Call{ID: "c1", Args: json.RawMessage(args)})
	if err != nil || res.Task == nil {
		t.Fatalf("%+v %v", res, err)
	}
	// Once the settle has passed, beta is the last line for about 1.5s,
	// before gamma is printed; the message reaches it while the task runs.
	seen := false
	for deadline := time.Now().Add(10 * time.Second); !seen && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		st, _ := res.Task.State(context.Background())
		seen = st.Message == "beta"
	}
	if !seen {
		t.Fatal("the task's message never said beta, the last line while it ran")
	}
	select {
	case <-res.Task.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("the task did not end")
	}
	st, _ := res.Task.State(context.Background())
	if st.Status != agenttool.TaskCompleted || st.Message != "gamma" {
		t.Fatalf("end %+v: want the message gamma, the last non-empty line", st)
	}
}

// A task's message is a line of the process's output as taskLine shows
// it: the last non-empty line, with credentials removed where the call's
// plan says so, control characters as spaces, and at most taskLineMax
// bytes, cut at a character boundary.
func TestTheTaskMessageIsTheLastOutputLine(t *testing.T) {
	long := strings.Repeat("é", 150) // 300 bytes, two to a character
	for _, tc := range []struct {
		name   string
		out    string
		redact bool
		want   string
	}{
		{"no output", "", false, ""},
		{"blank lines only", "  \n\t\n\n", false, ""},
		{"the last non-empty line", "one\ntwo\n\n  \n", false, "two"},
		{"no newline", "partial", false, "partial"},
		{"control characters", "ok\x1b[0m\x07\n", false, "ok [0m"},
		{"credentials, where the plan says", "clone https://me:secret@example.com/r\n", true, "clone https://***@example.com/r"},
		{"credentials, as the call was typed", "clone https://me:secret@example.com/r\n", false, "clone https://me:secret@example.com/r"},
		{"cut at a character", "x" + long, false, "x" + strings.Repeat("é", 99)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &proc{out: []byte(tc.out), redact: tc.redact}
			if got := r.lastOutputLine(); got != tc.want {
				t.Errorf("message %q, want %q", got, tc.want)
			}
		})
	}
}

// A resumed session's started record of a process task is lost whatever
// it carries, and the error says why and what was done: nothing without
// a ref, and a ref this workspace cannot act on ends nothing.
func TestResumingAProcessTaskLosesIt(t *testing.T) {
	pt := Process(newWS(t, t.TempDir()), 0)
	for _, tc := range []struct {
		name string
		ref  string
		want string
	}{
		{"no ref", "", "the session restarted"},
		{"another kind", `{"kind":"elsewhere"}`, "its process was not ended"},
		{"malformed", `[1]`, "its process was not ended"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			started := agenttool.Background{Phase: agenttool.BackgroundStarted, Kind: agenttool.BackgroundKindTask, ID: "task-1"}
			if tc.ref != "" {
				started.Ref = json.RawMessage(tc.ref)
			}
			task, err := agenttool.ResumeTaskOf(context.Background(), pt, started)
			if task != nil || !errors.Is(err, agenttool.ErrTaskLost) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("task %v, err %v: want ErrTaskLost saying %q", task, err, tc.want)
			}
		})
	}
}

// A process that ends badly ends its task with the same text a good end
// has, flagged isError: a non-zero exit, a signal. An exit 0 is not
// flagged, and neither is a process the model stopped.
func TestATaskEndedByAFailedProcessIsFlagged(t *testing.T) {
	for _, c := range []struct {
		name, command, text string
		isError             bool
	}{
		{name: "exit 0", command: "sleep 2; echo ok", text: "exited 0 after", isError: false},
		{name: "exit 3", command: "sleep 2; echo bad; exit 3", text: "exited 3 after", isError: true},
		{name: "killed by a signal", command: "sleep 2; kill -9 $$", text: "exited", isError: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			pt := Process(newWS(t, t.TempDir()), 0)
			ctx := agenttool.ContextWithTasks(context.Background(), &agenttool.LocalTasks{})
			args, _ := json.Marshal(map[string]string{"action": "start", "command": c.command})
			res, err := pt.Execute(ctx, agenttool.Call{ID: "c1", Args: args})
			if err != nil || res.Task == nil {
				t.Fatalf("%+v %v", res, err)
			}
			if res.IsError {
				t.Errorf("the immediate result is flagged")
			}
			select {
			case <-res.Task.Done():
			case <-time.After(10 * time.Second):
				t.Fatal("the task did not end")
			}
			st, _ := res.Task.State(context.Background())
			if st.Status != agenttool.TaskCompleted || st.Result == nil {
				t.Fatalf("end %+v", st)
			}
			got := st.Result.Output.Text
			if !strings.HasPrefix(got, "[1] ") || !strings.Contains(got, c.text) || strings.HasPrefix(got, "Error") {
				t.Errorf("text %q, want the plain state line with %q", got, c.text)
			}
			if st.Result.IsError != c.isError {
				t.Errorf("IsError = %v, want %v", st.Result.IsError, c.isError)
			}
		})
	}
}

// The actions that report an end flag a failed one too; one that stops
// the process does not, and neither does a report of one still running.
func TestAnEndReportedByAnActionIsFlaggedWhenItFailed(t *testing.T) {
	for _, c := range []struct {
		name, command, action string
		isError               bool
	}{
		{name: "wait on exit 0", command: "exit 0", action: "wait", isError: false},
		{name: "wait on exit 3", command: "exit 3", action: "wait", isError: true},
		{name: "output after exit 3", command: "exit 3", action: "output", isError: true},
		{name: "wait on a running one", command: "sleep 30", action: "output", isError: false},
		{name: "stop", command: "sleep 30", action: "stop", isError: false},
	} {
		t.Run(c.name, func(t *testing.T) {
			pt := Process(newWS(t, t.TempDir()), 0)
			_, err := pt.Execute(context.Background(), agenttool.Call{ID: "c1", Args: json.RawMessage(`{"action":"start","command":"` + c.command + `"}`)})
			if err != nil {
				t.Fatal(err)
			}
			res, err := pt.Execute(context.Background(), agenttool.Call{ID: "c2", Args: json.RawMessage(`{"action":"` + c.action + `","id":1}`)})
			if err != nil {
				t.Fatal(err)
			}
			if res.IsError != c.isError {
				t.Errorf("IsError = %v, want %v: %s", res.IsError, c.isError, res.Output.Text)
			}
			if c.command == "sleep 30" && c.action != "stop" {
				_, _ = pt.Execute(context.Background(), agenttool.Call{ID: "c3", Args: json.RawMessage(`{"action":"stop","id":1}`)})
			}
		})
	}
}
