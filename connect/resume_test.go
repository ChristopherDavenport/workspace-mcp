//go:build ignore

package connect

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/ChristopherDavenport/agenttool"

	"github.com/ChristopherDavenport/workspace-mcp/toolset"
)

// foundTask is a task a resumer found again, ended at once.
type foundTask struct{ id string }

func (f foundTask) ID() string { return f.id }
func (f foundTask) State(context.Context) (agenttool.TaskState, error) {
	return agenttool.TaskState{ID: f.id, Status: agenttool.TaskCompleted}, nil
}
func (f foundTask) Done() <-chan struct{} {
	c := make(chan struct{})
	close(c)
	return c
}
func (foundTask) Cancel(context.Context) error { return nil }

// resumers is an extension with a tool that finds its tasks again from
// the started record's ref and one that resumes none.
func resumers() extension.Extension {
	return extension.Extension{
		Name: "jobs",
		Tools: func(toolset.Env) []agenttool.Tool {
			return []agenttool.Tool{
				plain("resumes", agenttool.WithTaskResumer(func(_ context.Context, started agenttool.Background) (agenttool.Task, error) {
					var ref struct{ Job string }
					if json.Unmarshal(started.Ref, &ref) != nil || ref.Job == "" {
						return nil, agenttool.ErrTaskLost
					}
					return foundTask{id: started.ID + "/" + ref.Job}, nil
				})),
				plain("forgets"),
			}
		},
	}
}

// A tool's resumer is reached through the execution plane: the
// in-process executor lists the property, and Set's adapter is a
// resumer that asks the executor for the tool it names. A tool that
// resumes nothing, a ref its tool does not know and a tool the
// executor does not have all read as lost.
func TestATasksResumerIsCarriedThroughThePlane(t *testing.T) {
	ctx := context.Background()
	x, _ := newInProcess(t, resumers())
	tools, err := x.Tools(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, tl := range tools {
		if want := tl.Name() == "resumes"; tl.Resumes != want {
			t.Errorf("%s: Resumes = %v, want %v", tl.Name(), tl.Resumes, want)
		}
	}
	s, err := Bind(ctx, x)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name, tool, ref string
		want            string // the found task's id, "" for lost
	}{
		{name: "found", tool: "resumes", ref: `{"Job":"j7"}`, want: "t1/j7"},
		{name: "unknown ref", tool: "resumes", ref: `{}`},
		{name: "no resumer", tool: "forgets", ref: `{"Job":"j7"}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			b, ok := s.ByName(c.tool)
			if !ok {
				t.Fatalf("no tool %s", c.tool)
			}
			if got, want := agenttool.IsTaskResumer(b.Adapter), c.tool == "resumes"; got != want {
				t.Errorf("IsTaskResumer = %v, want %v", got, want)
			}
			started := agenttool.Background{Phase: agenttool.BackgroundStarted, Kind: agenttool.BackgroundKindTask, ID: "t1", Ref: json.RawMessage(c.ref)}
			task, err := agenttool.ResumeTaskOf(ctx, b.Adapter, started)
			switch {
			case c.want == "" && !errors.Is(err, agenttool.ErrTaskLost):
				t.Errorf("ResumeTaskOf = %v, %v; want ErrTaskLost", task, err)
			case c.want != "" && (err != nil || task.ID() != c.want):
				t.Errorf("ResumeTaskOf = %v, %v; want task %s", task, err, c.want)
			}
		})
	}
	r, ok := x.(TaskResumer)
	if !ok {
		t.Fatal("the in-process executor is not a TaskResumer")
	}
	if _, err := r.ResumeTask(ctx, "gone", agenttool.Background{ID: "t1"}); !errors.Is(err, agenttool.ErrTaskLost) {
		t.Errorf("ResumeTask of a tool the executor lacks = %v, want ErrTaskLost", err)
	}
}
