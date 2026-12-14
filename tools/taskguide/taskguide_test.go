package taskguide

import (
	"strings"
	"testing"
)

// TestStartedSaysWhatTheModelNeeds checks the guidance names the work
// and the task, says the result arrives by itself, says not to poll,
// says that ending the turn is how to wait, and names the task tools,
// which a real model needed in order not to poll. It names no tool to
// wait with: there is none.
func TestStartedSaysWhatTheModelNeeds(t *testing.T) {
	got := Started("Background process [3]", "task-abc")
	for _, want := range []string{
		"Background process [3] is running as task task-abc.",
		"comes to you by itself",
		"do not poll it",
		"end your turn: that is how you wait",
		"wakes you",
		OutputTool, CancelTool,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("Started lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "task_wait") {
		t.Errorf("Started names a tool to wait with:\n%s", got)
	}
}

// TestStartedNoOutputPromisesNoOutput checks the guidance for a task
// that keeps no output names the task and its stop tool, and no output
// tool, as Started does otherwise.
func TestStartedNoOutputPromisesNoOutput(t *testing.T) {
	for _, c := range []struct {
		name string
		got  string
		want []string
		not  []string
	}{
		{name: "started", got: Started("Background process [3]", "task-abc"), want: []string{OutputTool, CancelTool}},
		{name: "no output", got: StartedNoOutput("Background process [3]", "task-abc"),
			want: []string{"Background process [3] is running as task task-abc.", "comes to you by itself", "do not poll it", CancelTool},
			not:  []string{OutputTool, "output"}},
	} {
		for _, w := range c.want {
			if !strings.Contains(c.got, w) {
				t.Errorf("%s lacks %q:\n%s", c.name, w, c.got)
			}
		}
		for _, n := range c.not {
			if strings.Contains(c.got, n) {
				t.Errorf("%s says %q:\n%s", c.name, n, c.got)
			}
		}
	}
}

// TestDescriptionsSayResultsArrive checks every task tool says results
// arrive by themselves and not to call it in a loop.
func TestDescriptionsSayResultsArrive(t *testing.T) {
	for name, desc := range map[string]string{
		ListTool: ListDesc, OutputTool: OutputDesc, CancelTool: CancelDesc,
	} {
		for _, want := range []string{"arrive by themselves", "to wait for one, end your turn", "Never call it in a loop"} {
			if !strings.Contains(desc, want) {
				t.Errorf("%s's description lacks %q", name, want)
			}
		}
	}
}
