package tools

import (
	"strings"
	"testing"

	"github.com/ChristopherDavenport/workspace-mcp/tools/taskguide"
)

// TestTheDescriptionSaysWhatTheModelHas checks the description promises
// only what the tool offers: a task whose output can be read, unless
// WithoutTasks, which drops the task tools and the task wording altogether,
// since a call under it makes no task.
func TestTheDescriptionSaysWhatTheModelHas(t *testing.T) {
	for _, c := range []struct {
		name string
		opts []ProcessOption
		want []string
		not  []string
	}{
		{name: "default", want: []string{"becomes a task", "Look at its output early with " + taskguide.OutputTool, taskguide.CancelTool, taskguide.ListTool}},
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
