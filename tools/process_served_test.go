package tools

import (
	"strings"
	"testing"

	tasktools "github.com/ChristopherDavenport/agentturn/tools/tasks"
)

// TestTheDescriptionSaysWhatTheModelHas checks the description promises
// only what the tool offers: a task whose output can be read, or,
// WithoutTasks, where a call makes no task, the tool's own actions, with no
// task tool named and no message promised.
func TestTheDescriptionSaysWhatTheModelHas(t *testing.T) {
	for _, c := range []struct {
		name string
		opts []ProcessOption
		want []string
		not  []string
	}{
		{name: "default", want: []string{"becomes a task", "Look at its output early with " + tasktools.OutputTool, tasktools.CancelTool, tasktools.ListTool}},
		{name: "without tasks", opts: []ProcessOption{WithoutTasks()},
			want: []string{"list shows the processes", "since you last read it", "stop ends one", "at most 120 seconds", "No message comes when a process ends", "do not poll it in a loop"},
			not:  []string{"task", "comes to you", "end your turn"}},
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
