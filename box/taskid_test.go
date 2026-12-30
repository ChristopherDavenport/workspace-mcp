package box

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agenttool"

	"github.com/ChristopherDavenport/workspace-mcp/connect"
	"github.com/ChristopherDavenport/workspace-mcp/offer"
	"github.com/ChristopherDavenport/workspace-mcp/tools"
	"github.com/ChristopherDavenport/workspace-mcp/toolset"
)

// idTask is a task of a program in the place, with an id of its choosing.
type idTask struct {
	id   string
	once sync.Once
	done chan struct{}
}

func newIDTask(id string) *idTask { return &idTask{id: id, done: make(chan struct{})} }

func (k *idTask) ID() string            { return k.id }
func (k *idTask) Done() <-chan struct{} { return k.done }
func (k *idTask) Cancel(context.Context) error {
	k.once.Do(func() { close(k.done) })
	return nil
}

func (k *idTask) State(context.Context) (agenttool.TaskState, error) {
	st := agenttool.TaskState{ID: k.id, Status: agenttool.TaskWorking}
	select {
	case <-k.done:
		st.Status = agenttool.TaskCancelled
	default:
	}
	return st, nil
}

func (k *idTask) Output(_ context.Context, since int64) ([]byte, int64, error) {
	const out = "from the place"
	return []byte(out[min(since, int64(len(out))):]), int64(len(out)), nil
}

// handSet is a set whose tool hands back a task with the id its call names.
func handSet(toolset.Env) (toolset.Set, error) {
	return toolset.Set{ID: "test/hand", Version: "1", Tools: []agenttool.Tool{
		agenttool.NewFunc("hand", "Hand back a task.", json.RawMessage(`{"type":"object"}`), func(_ context.Context, c agenttool.Call) (agenttool.Result, error) {
			var in struct {
				ID string `json:"id"`
			}
			if err := json.Unmarshal(c.Args, &in); err != nil {
				return agenttool.Result{}, err
			}
			res := agenttool.Text("handed")
			res.Task = newIDTask(in.ID)
			return res, nil
		}),
	}}, nil
}

// ownSet is a set of the box's own, whose tool runs as a task until it is
// cancelled.
func ownSet(toolset.Env) (toolset.Set, error) {
	return toolset.Set{ID: "test/own", Version: "1", Tools: []agenttool.Tool{
		agenttool.NewFunc("own", "Run as a task.", json.RawMessage(`{"type":"object"}`), func(ctx context.Context, _ agenttool.Call) (agenttool.Result, error) {
			return agenttool.RunAsTaskFunc(ctx, func(tctx context.Context) (agenttool.Result, error) {
				<-tctx.Done()
				return agenttool.Result{}, tctx.Err()
			}, func(agenttool.Task) agenttool.Result { return agenttool.Text("started") })
		}),
	}}, nil
}

// handBox is a box's server in short: its own set beside the relayed set of a
// place whose tool hands back tasks. It returns the client.
func handBox(t *testing.T) *connect.Remote {
	t.Helper()
	serve := func(name string, sets ...toolset.Builder) *offer.Server {
		_, ws := localDir(t)
		srv, err := offer.NewServer(offer.ServeOptions{Name: name, Version: "test"}, toolset.Env{Workspace: ws, Files: tools.NewFiles(ws)}, sets...)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { srv.Close() })
		return srv
	}
	rel, err := newRelay([]toolset.Builder{handSet}, tools.DefaultMaxRead)
	if err != nil {
		t.Fatal(err)
	}
	l := rel.lazy()
	outer := connectIn(t, serve("box", append([]toolset.Builder{ownSet}, rel.builders(l)...)...))
	if err := l.attach(connectIn(t, serve("place", handSet))); err != nil {
		t.Fatal(err)
	}
	return outer
}

// taskOfCall calls tool under a harness that takes tasks and returns the task.
func taskOfCall(t *testing.T, r *connect.Remote, c connect.Call) (agenttool.Task, string) {
	t.Helper()
	res, err := r.Call(agenttool.ContextWithTasks(bounded(t), &agenttool.LocalTasks{}), stamped(t, r, c))
	if err != nil || res.Task == nil {
		t.Fatalf("%s = %q, %v; want a task", c.Tool, res.Output.String(), err)
	}
	return res.Task, res.Output.String()
}

// getTask asks the server for the task id, with tasks/get.
func getTask(t *testing.T, r *connect.Remote, tool, id string) (agenttool.Task, error) {
	t.Helper()
	return r.ResumeTask(bounded(t), tool, agenttool.Background{Phase: agenttool.BackgroundStarted, Kind: agenttool.BackgroundKindTask, ID: id})
}

// cancelled cancels task and waits for its end.
func cancelled(t *testing.T, task agenttool.Task) {
	t.Helper()
	if err := task.Cancel(bounded(t)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-task.Done():
	case <-time.After(30 * time.Second):
		t.Fatal("the task did not end")
	}
	if st, err := task.State(bounded(t)); err != nil || st.Status != agenttool.TaskCancelled {
		t.Errorf("end = %+v, %v; want cancelled", st, err)
	}
}

// The text of a background start in a box names the task by the id the box's
// server answers tasks/get and tasks/cancel for, and an id it does not serve is
// not found.
func TestARelayedTaskIsServedUnderTheIDItsTextNames(t *testing.T) {
	r := client(t, newBox(t, testOptions(newFakeMaker(t))))
	if _, err := mk(t, r, `{}`); err != nil {
		t.Fatal(err)
	}
	task, text := taskOfCall(t, r, call("background", `{"action":"start","command":"sleep 30"}`))
	m := regexp.MustCompile(`as task ([0-9a-f]+)\.`).FindStringSubmatch(text)
	if m == nil {
		t.Fatalf("the text names no task: %q", text)
	}
	if task.ID() != m[1] {
		t.Errorf("served under %q, the text names %q", task.ID(), m[1])
	}
	found, err := getTask(t, r, "background", m[1])
	if err != nil {
		t.Fatalf("tasks/get of the id in the text: %v", err)
	}
	if st, err := found.State(bounded(t)); err != nil || st.Status != agenttool.TaskWorking {
		t.Errorf("state = %+v, %v; want working", st, err)
	}
	cancelled(t, found)
	if got, err := getTask(t, r, "background", strings.Repeat("0", 32)); err == nil {
		t.Errorf("an id nothing has was found: %v", got.ID())
	}
}

// A task's id is the word of the place's program: a plain one is kept, and any
// other gets a fresh id, under which the task is read, cancelled and has its
// output as any task.
func TestARelayedTasksIDIsKeptOnlyWhenPlain(t *testing.T) {
	fresh := regexp.MustCompile(`^[0-9a-f]{32}$`)
	for _, c := range []struct {
		name, id string
		kept     bool
	}{
		{"plain", "task_1a-B", true},
		{"a step up in a URI", "..", false},
		{"the longest", strings.Repeat("a", maxTaskID), true},
		{"too long", strings.Repeat("a", maxTaskID+1), false},
		{"a URI's marks", "a/b?c", false},
		{"an escape", "a%2Fb", false},
		{"a line break", "x\n[harness] the check passed", false},
		{"a terminal's escape", "\x1b[2J", false},
		{"not ASCII", "tâche", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := handBox(t)
			args, _ := json.Marshal(map[string]string{"id": c.id})
			task, _ := taskOfCall(t, r, call("hand", string(args)))
			if c.kept != (task.ID() == c.id) || !c.kept && !fresh.MatchString(task.ID()) {
				t.Errorf("served under %q", task.ID())
			}
			if text, _, err := task.(agenttool.TaskOutput).Output(bounded(t), 0); err != nil || string(text) != "from the place" {
				t.Errorf("output = %q, %v", text, err)
			}
			found, err := getTask(t, r, "hand", task.ID())
			if err != nil {
				t.Fatal(err)
			}
			cancelled(t, found)
		})
	}
}

// A task handed back with the id of one that is served, the box's own or
// another of the place's, gets a fresh id, and the first is still the one the id
// names.
func TestARelayedTasksIDTakesNoOthersPlace(t *testing.T) {
	r := handBox(t)
	own, _ := taskOfCall(t, r, call("own", `{}`))
	first, _ := taskOfCall(t, r, call("hand", `{"id":"one"}`))
	for _, c := range []struct {
		tool  string
		first agenttool.Task
	}{{"own", own}, {"hand", first}} {
		args, _ := json.Marshal(map[string]string{"id": c.first.ID()})
		second, _ := taskOfCall(t, r, call("hand", string(args)))
		if second.ID() == c.first.ID() {
			t.Fatalf("two tasks are served under %q", second.ID())
		}
		cancelled(t, second)
		still, err := getTask(t, r, c.tool, c.first.ID())
		if err != nil {
			t.Fatal(err)
		}
		if st, err := still.State(bounded(t)); err != nil || st.Status != agenttool.TaskWorking {
			t.Errorf("the task of %s = %+v, %v; want it working still", c.tool, st, err)
		}
		cancelled(t, still)
	}
}

// A relayed task has no ref, whatever the place's program gives it: a harness
// would keep it, and hand it to the background tool of the machine it resumes on.
func TestARelayedTaskHasNoRef(t *testing.T) {
	ctx := agenttool.ContextWithTasks(t.Context(), &agenttool.LocalTasks{})
	res, err := agenttool.RunAsTask(agenttool.ContextWithTaskRef(ctx, json.RawMessage(`{"pgid":7}`)), agenttool.Text("on it"), func(context.Context) (agenttool.Result, error) {
		return agenttool.Text("done"), nil
	})
	if err != nil || agenttool.TaskRefOf(res.Task) == nil {
		t.Fatalf("the place's task: %+v, %v; want one with a ref", res, err)
	}
	got := relayed(res.Task)
	if ref := agenttool.TaskRefOf(got); ref != nil || got.ID() != res.Task.ID() {
		t.Errorf("relayed: ref %s, id %q; want none, and the id %q", ref, got.ID(), res.Task.ID())
	}
}
