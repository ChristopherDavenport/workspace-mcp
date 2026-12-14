package tools

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agenttool"
)

// Under a harness that takes tasks (agenttool RFC 0002), a start still running after the settle hands back a task:
// the immediate result says so, its output reaches the task's writer,
// and its end is the task's result.
func TestAStartUnderTasksBecomesATask(t *testing.T) {
	pt := Process(newWS(t, t.TempDir()), 0)
	tasks := &agenttool.LocalTasks{KeepOutput: 4096}
	ctx := agenttool.ContextWithTasks(context.Background(), tasks)
	args := `{"action":"start","command":"echo first; sleep 2; echo last"}`
	res, err := pt.Execute(ctx, agenttool.Call{ID: "c1", Args: json.RawMessage(args)})
	if err != nil {
		t.Fatal(err)
	}
	if res.Task == nil || !strings.Contains(res.Output.Text, "running as task "+res.Task.ID()) || !strings.Contains(res.Output.Text, "do not poll") {
		t.Fatalf("immediate result %q, task %v", res.Output.Text, res.Task)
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
	out, _, _ := res.Task.(agenttool.TaskOutput).Output(context.Background(), 0)
	if !strings.Contains(string(out), "first") || !strings.Contains(string(out), "last") {
		t.Fatalf("task output %q", out)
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
