package box

import (
	"context"
	"encoding/json"

	"github.com/ChristopherDavenport/agenttool"
)

// cleanTask is t as the parent's client reads it: every text its state carries, as it changes
// (progress, the final result, an error, a pending question), has the children's place ids taken
// out. Only the text the BOX adds can name a place id (its own sentences, the maker's errors); the
// place's own program never knows the id of its place, so what a relayed tool's task prints is as
// it was, and TaskOutput's bytes (what the work prints) are forwarded untouched.
//
// The wrapper has exactly the optional interfaces the wrapped task has, which agenttool and the
// connect package type-assert on: TaskAnswerer (Answer) and TaskOutput (Output); TaskResumer is a
// tool's, not a task's. A type has no method only some of its values have, so there is a type for
// each combination, chosen by the same assertions. A task the box already wraps is not wrapped again.
func (s *session) cleanTask(t agenttool.Task) agenttool.Task {
	if t == nil {
		return nil
	}
	switch t.(type) {
	case cleanedTask, cleanedAnswerTask, cleanedOutputTask, cleanedAnswerOutputTask:
		if sameCleaner(t, s) {
			return t
		}
	}
	w := &cleanedBase{Task: t, s: s}
	_, answers := t.(agenttool.TaskAnswerer)
	_, output := t.(agenttool.TaskOutput)
	switch {
	case answers && output:
		return cleanedAnswerOutputTask{w}
	case answers:
		return cleanedAnswerTask{w}
	case output:
		return cleanedOutputTask{w}
	}
	return cleanedTask{w}
}

func sameCleaner(t agenttool.Task, s *session) bool {
	switch x := t.(type) {
	case cleanedTask:
		return x.s == s
	case cleanedAnswerTask:
		return x.s == s
	case cleanedOutputTask:
		return x.s == s
	case cleanedAnswerOutputTask:
		return x.s == s
	}
	return false
}

type cleanedBase struct {
	agenttool.Task
	s *session
}

type (
	cleanedTask             struct{ *cleanedBase }
	cleanedAnswerTask       struct{ *cleanedBase }
	cleanedOutputTask       struct{ *cleanedBase }
	cleanedAnswerOutputTask struct{ *cleanedBase }
)

func (a cleanedAnswerTask) Answer(ctx context.Context, key string, ans agenttool.Answer) error {
	return a.Task.(agenttool.TaskAnswerer).Answer(ctx, key, ans)
}

func (o cleanedOutputTask) Output(ctx context.Context, since int64) ([]byte, int64, error) {
	return o.Task.(agenttool.TaskOutput).Output(ctx, since)
}

func (a cleanedAnswerOutputTask) Answer(ctx context.Context, key string, ans agenttool.Answer) error {
	return a.Task.(agenttool.TaskAnswerer).Answer(ctx, key, ans)
}

func (o cleanedAnswerOutputTask) Output(ctx context.Context, since int64) ([]byte, int64, error) {
	return o.Task.(agenttool.TaskOutput).Output(ctx, since)
}

func (c *cleanedBase) State(ctx context.Context) (agenttool.TaskState, error) {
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
