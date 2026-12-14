package tools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/ChristopherDavenport/agenttool"

	"github.com/ChristopherDavenport/workspace-mcp/tools/taskguide"
)

// TestTheServedOptionsSayWhatTheModelHas checks each option's description
// promises only what the tool offers: WithoutTaskOutput drops the promise
// of a task's output, and WithoutTasks drops the task tools and the task
// wording altogether, since a call under it makes no task.
func TestTheServedOptionsSayWhatTheModelHas(t *testing.T) {
	for _, c := range []struct {
		name string
		opts []ProcessOption
		want []string
		not  []string
	}{
		{name: "default", want: []string{"becomes a task", "Look at its output early with " + taskguide.OutputTool, taskguide.CancelTool, taskguide.ListTool}},
		{name: "without task output", opts: []ProcessOption{WithoutTaskOutput()},
			want: []string{"becomes a task", "shows only its status", taskguide.CancelTool, taskguide.ListTool},
			not:  []string{"Look at its output early"}},
		{name: "without tasks", opts: []ProcessOption{WithoutTasks()},
			want: []string{"with no task", "its end is not delivered to you", "nothing here lists it"},
			not:  []string{"becomes a task", taskguide.OutputTool, taskguide.CancelTool, taskguide.ListTool, "end your turn"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			pt := Process(newWS(t, t.TempDir()), 0, c.opts...)
			desc := pt.Description()
			for _, w := range c.want {
				if !strings.Contains(desc, w) {
					t.Errorf("description lacks %q: %s", w, desc)
				}
			}
			for _, n := range c.not {
				if strings.Contains(desc, n) {
					t.Errorf("description says %q: %s", n, desc)
				}
			}
		})
	}
}

// TestAStartUnderServedOptionsGivesItsGuidance checks a start that becomes
// a task says the guidance of its options: with WithoutTaskOutput the
// immediate result names only the stop tool, never the output tool.
func TestAStartUnderServedOptionsGivesItsGuidance(t *testing.T) {
	pt := Process(newWS(t, t.TempDir()), 0, WithoutTaskOutput())
	ctx := agenttool.ContextWithTasks(context.Background(), &agenttool.LocalTasks{})
	res, err := pt.Execute(ctx, agenttool.Call{ID: "c1", Args: json.RawMessage(`{"action":"start","command":"sleep 30"}`)})
	if err != nil || res.Task == nil {
		t.Fatalf("%+v %v", res, err)
	}
	defer func() { _ = res.Task.Cancel(context.Background()); <-res.Task.Done() }()
	text := res.Output.Text
	for _, want := range []string{"is running as task " + res.Task.ID(), "comes to you by itself", taskguide.CancelTool} {
		if !strings.Contains(text, want) {
			t.Errorf("immediate result lacks %q: %s", want, text)
		}
	}
	if strings.Contains(text, taskguide.OutputTool) {
		t.Errorf("immediate result names the output tool: %s", text)
	}
}
