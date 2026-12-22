package box

import (
	"context"
	"encoding/json"

	"github.com/ChristopherDavenport/agenttool"

	"github.com/ChristopherDavenport/workspace-mcp/internal/taskwrap"
)

// cleanTask is t as the parent's client reads it: every text its state carries, as it changes
// (progress, the final result, an error, a pending question), has the children's place ids taken
// out. Only the text the BOX adds can name a place id (its own sentences, the maker's errors); the
// place's own program never knows the id of its place, so what a relayed tool's task prints is as
// it was, and TaskOutput's bytes (what the work prints) are forwarded untouched.
//
// The wrapper has exactly the optional interfaces the wrapped task has, which agenttool and the
// connect package type-assert on: TaskAnswerer (Answer), TaskOutput (Output) and TaskNotifier
// (Changed), each the wrapped task's own (taskwrap); TaskResumer is a tool's, not a task's. A task
// this session already wraps is not wrapped again.
func (s *session) cleanTask(t agenttool.Task) agenttool.Task {
	if t == nil {
		return nil
	}
	if w, ok := t.(taskwrap.Task); ok && w.Wrapper() == s {
		return t
	}
	answers, _ := t.(agenttool.TaskAnswerer)
	output, _ := t.(agenttool.TaskOutput)
	notifies, _ := t.(agenttool.TaskNotifier)
	return taskwrap.With(&cleaned{Task: t, s: s}, answers, output, notifies)
}

// cleaned is a task whose state is cleaned for the session s.
type cleaned struct {
	agenttool.Task
	s *session
}

// Wrapper is the session c cleans for (taskwrap.Task).
func (c *cleaned) Wrapper() any { return c.s }

func (c *cleaned) State(ctx context.Context) (agenttool.TaskState, error) {
	st, err := c.Task.State(ctx)
	st.Message = c.s.clean(st.Message)
	if st.Result != nil {
		r, _ := c.s.cleanEnd(*st.Result, nil)
		st.Result = &r
	}
	st.Err = c.s.cleanErr(st.Err)
	if st.Questions != nil {
		qs := make(map[string]agenttool.Elicitation, len(st.Questions))
		for k, q := range st.Questions {
			q.Message = c.s.clean(q.Message)
			q.URL = c.s.clean(q.URL)
			if q.Schema != nil {
				q.Schema = json.RawMessage(c.s.clean(string(q.Schema)))
			}
			qs[k] = q
		}
		st.Questions = qs
	}
	return st, c.s.cleanErr(err)
}
