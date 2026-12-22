package box

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/ChristopherDavenport/agenttool"
	workspace "github.com/ChristopherDavenport/agentworkspace"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/internal/taskwrap"
	"github.com/ChristopherDavenport/workspace-mcp/offer"
	"github.com/ChristopherDavenport/workspace-mcp/tools"
	"github.com/ChristopherDavenport/workspace-mcp/toolset"
)

// placeKit is a peer kit whose derived places each have a directory of their own, so that a
// write can be told to land in one place and not another.
type placeKit struct {
	*peerKit
	mu    sync.Mutex
	dirs  map[string]string // the directory of each derived place, by id
	dials map[string]int    // how many times each derived place's offering was dialed
}

// peerCheck is the peer fake that can also run plans and name trees, through a checkMaker over
// the same directory.
type peerCheck struct {
	*peerFake
	cm *checkMaker
	// ranOver is the place id of each plan run, guarded by cm.cmu.
	ranOver []string
}

func (m *peerCheck) Make(ctx context.Context, req workspace.MakeRequest) (workspace.Made, error) {
	made, err := m.peerFake.Make(ctx, req)
	made.Workdir = ""
	made.Descriptor.Root = m.dir
	return made, err
}

// childTree is the tree a derived place of the fake has; the parent's is "tree-one".
var childTree = []workspace.RepoTree{{Path: ".", Tree: "tree-child"}}

func (m *peerCheck) Run(ctx context.Context, from string, plan workspace.Plan) (workspace.RunResult, error) {
	m.cm.cmu.Lock()
	m.ranOver = append(m.ranOver, from)
	m.cm.cmu.Unlock()
	res, err := m.cm.Run(ctx, from, plan)
	if m.kid(from) != nil {
		res.Trees = slices.Clone(childTree)
	}
	return res, err
}

func (m *peerCheck) Tree(ctx context.Context, id string) ([]workspace.RepoTree, error) {
	if m.kid(id) != nil {
		return slices.Clone(childTree), nil
	}
	return m.cm.Tree(ctx, id)
}

// newPlaceKitWith is a peer kit with the parent's place holding files, over which go-test
// and go-vet are derived, when files is not nil.
func newPlaceKitWith(t *testing.T, files map[string]string, edits ...func(*Options)) *placeKit {
	t.Helper()
	pk := &placeKit{dirs: map[string]string{}, dials: map[string]int{}}
	pk.peerKit = newPeerKit(t, func(o *Options) {
		if files != nil {
			pf := o.Maker.(*peerFake)
			cm := &checkMaker{fakeMaker: pf.fakeMaker, t: t, root: t.TempDir(), sem: make(chan struct{}, 1), trees: []workspace.RepoTree{{Path: ".", Tree: "tree-one"}}}
			writeTree(t, pf.dir, files)
			o.Maker = &peerCheck{peerFake: pf, cm: cm}
			o.KeptRuns = 8
			o.EcosystemChecks = EcosystemChecks{Enabled: []string{"go"}}
		}
		for _, e := range edits {
			e(o)
		}
		base := o.Dial
		o.Dial = func(ctx context.Context, argv []string) (sdk.Transport, error) {
			id := argv[len(argv)-1]
			if !strings.HasPrefix(id, "abcdef") {
				return base(ctx, argv)
			}
			pk.mu.Lock()
			defer pk.mu.Unlock()
			pk.dials[id]++
			dir, ws := localDir(t)
			if old, ok := pk.dirs[id]; ok {
				// A place that is opened again is the same directory.
				nws, err := workspace.NewLocal(old, tools.DefaultEnv(nil))
				if err != nil {
					return nil, err
				}
				t.Cleanup(func() { nws.Close() })
				dir, ws = old, nws
			} else {
				pk.dirs[id] = dir
			}
			inner, err := offer.NewServer(offer.ServeOptions{Name: "place", Version: "test", Processes: true},
				toolset.Env{Workspace: ws, Files: tools.NewFiles(ws)}, toolset.Standard())
			if err != nil {
				return nil, err
			}
			t.Cleanup(func() { inner.Close() })
			st, ct := sdk.NewInMemoryTransports()
			if _, err := inner.Connect(context.Background(), st, nil); err != nil {
				return nil, err
			}
			return ct, nil
		}
	})
	return pk
}

// sess is a parent session that made its place, driven without a transport.
func (pk *placeKit) sess() *session {
	pk.t.Helper()
	s, err := pk.srv.newSession()
	if err != nil {
		pk.t.Fatal(err)
	}
	if _, err := s.makePlace(bounded(pk.t), makeArgs{}); err != nil {
		pk.t.Fatal(err)
	}
	pk.t.Cleanup(func() { _ = s.end() })
	return s
}

func (pk *placeKit) deriveIn(s *session) derivedPlace {
	pk.t.Helper()
	token, verifier := mintToken(pk.t)
	res, err := s.derive(bounded(pk.t), verifier)
	if err != nil {
		pk.t.Fatal(err)
	}
	var d DeriveResult
	if err := json.Unmarshal([]byte(res.Output.Text), &d); err != nil {
		pk.t.Fatal(err)
	}
	return derivedPlace{DeriveResult: d, Secret: token}
}

// idTask is a task whose every text names a place id.
type idTask struct {
	id   string
	done chan struct{}
}

func (k *idTask) ID() string                   { return "t1" }
func (k *idTask) Done() <-chan struct{}        { return k.done }
func (k *idTask) Cancel(context.Context) error { return nil }
func (k *idTask) State(context.Context) (agenttool.TaskState, error) {
	return agenttool.TaskState{
		ID: "t1", Status: agenttool.TaskCompleted, Message: "ran in " + k.id,
		Result: &agenttool.Result{Output: agenttool.Text("result of " + k.id).Output, Details: failure{Partial: json.RawMessage(`"` + k.id + `"`)}},
		Err:    errors.New("failed in " + k.id),
	}, nil
}

// plainTask has none of the optional task interfaces; the types below add them.
type plainTask struct{ idTask }
type answerTaskFake struct {
	idTask
	got []string
}

func (a *answerTaskFake) Answer(_ context.Context, key string, _ agenttool.Answer) error {
	a.got = append(a.got, key)
	return nil
}

type outputTaskFake struct{ idTask }

func (outputTaskFake) Output(context.Context, int64) ([]byte, int64, error) {
	return []byte("out"), 3, nil
}

type questionTask struct {
	idTask
	id string
}

func (q *questionTask) State(context.Context) (agenttool.TaskState, error) {
	return agenttool.TaskState{ID: "t1", Status: agenttool.TaskInputRequired, Questions: map[string]agenttool.Elicitation{
		"q": {Message: "allow " + q.id + "?", URL: "https://x/" + q.id, Schema: json.RawMessage(`{"title":"` + q.id + `"}`)},
	}}, nil
}

// notifyFake says when it changes.
type notifyFake struct{ changed chan struct{} }

func (n notifyFake) Changed() <-chan struct{} { return n.changed }

// fakeBase is a task as taskwrap takes it.
type fakeBase struct{ agenttool.Task }

func (fakeBase) Wrapper() any { return nil }

// The cleaned task has exactly the optional interfaces of the task it wraps, in all eight
// combinations, each reaching the task, and is not wrapped twice.
func TestAWrappedTaskHasExactlyTheOptionalInterfacesOfTheTaskItWraps(t *testing.T) {
	pk := newPlaceKitWith(t, nil)
	s := pk.sess()
	pk.deriveIn(s)
	id := "abcdef012301"
	for bits := range 8 {
		answers, output, notifies := bits&1 != 0, bits&2 != 0, bits&4 != 0
		name := fmt.Sprintf("answers=%v,output=%v,notifies=%v", answers, output, notifies)
		base := idTask{id: id, done: make(chan struct{})}
		ans := &answerTaskFake{idTask: base}
		notify := notifyFake{changed: make(chan struct{})}
		var (
			a agenttool.TaskAnswerer
			o agenttool.TaskOutput
			n agenttool.TaskNotifier
		)
		if answers {
			a = ans
		}
		if output {
			o = &outputTaskFake{base}
		}
		if notifies {
			n = notify
		}
		w := s.cleanTask(taskwrap.With(fakeBase{&plainTask{base}}, a, o, n))
		ga, hasA := w.(agenttool.TaskAnswerer)
		go_, hasO := w.(agenttool.TaskOutput)
		gn, hasN := w.(agenttool.TaskNotifier)
		if hasA != answers || hasO != output || hasN != notifies {
			t.Errorf("%s: answerer %v output %v notifier %v", name, hasA, hasO, hasN)
			continue
		}
		if again := s.cleanTask(w); again != w {
			t.Errorf("%s: wrapped twice", name)
		}
		if st, _ := w.State(context.Background()); strings.Contains(st.Message, id) {
			t.Errorf("%s: the state names the place: %q", name, st.Message)
		}
		if hasA {
			if err := ga.Answer(context.Background(), "k1", agenttool.Answer{}); err != nil || !slices.Equal(ans.got, []string{"k1"}) {
				t.Errorf("%s: Answer did not reach the task: %v %v", name, err, ans.got)
			}
		}
		if hasO {
			if text, at, err := go_.Output(context.Background(), 0); err != nil || string(text) != "out" || at != 3 {
				t.Errorf("%s: Output: %q %d %v", name, text, at, err)
			}
		}
		if hasN {
			ch := gn.Changed()
			close(notify.changed)
			select {
			case <-ch:
			default:
				t.Errorf("%s: Changed is not the task's", name)
			}
		}
	}
}

// A watcher of a task of the place as the box relays it (the place's client's task, cleaned) is
// woken without a timer of its own: by the task's end, and by the client of the place closing.
func TestAWatcherOfARelayedTaskIsWoken(t *testing.T) {
	for _, tc := range []struct {
		name, command string
		closes        bool
		want          agenttool.TaskStatus
	}{
		{"the task ends", "sleep 2; echo finished", false, agenttool.TaskCompleted},
		{"the place's client closes", "sleep 30", true, agenttool.TaskCancelled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newPlaceKitWith(t, nil).sess()
			inner := connectIn(t, newFakeMaker(t).inner)
			ctx := agenttool.ContextWithTasks(bounded(t), &agenttool.LocalTasks{})
			res, err := inner.Call(ctx, call("background", `{"action":"start","command":"`+tc.command+`"}`))
			if err != nil || res.Task == nil {
				t.Fatalf("background = %q, %v; want a task", res.Output.String(), err)
			}
			task := s.cleanTask(res.Task)
			n, ok := task.(agenttool.TaskNotifier)
			if !ok {
				t.Fatal("the relayed task is not a TaskNotifier")
			}
			ch := n.Changed()
			if tc.closes {
				inner.Close()
			}
			for {
				st, err := task.State(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				if st.Status.Terminal() {
					if st.Status != tc.want {
						t.Errorf("state %+v, want %s", st, tc.want)
					}
					break
				}
				select {
				case <-ch:
				case <-bounded(t).Done():
					t.Fatal("no wake for the task's end")
				}
				ch = n.Changed()
			}
			select {
			case <-ch:
			case <-bounded(t).Done():
				t.Fatal("the channel of an ended task is open")
			}
		})
	}
}

func TestASessionOpenedBySecretRunsTheChecksOverItsOwnPlace(t *testing.T) {
	pk := newPlaceKitWith(t, goModule(), func(o *Options) {
		o.Checks = map[string]Check{"mine": {Plan: workspace.Plan{Run: []workspace.PlanCommand{{Argv: []string{"vet"}}}}, Description: "configured"}}
	})
	pc := pk.srv.o.Maker.(*peerCheck)
	p := pk.parent()
	d := pk.derive(p)
	child := pk.open(d.Secret)
	if got := statusNames(t, child.cli); !slicesEq(got, []string{"go-test", "go-vet", "mine"}) && !slicesEq(got, []string{"mine", "go-test", "go-vet"}) {
		t.Fatalf("the child's checks: %v", got)
	}
	var childID string
	for _, id := range pk.m.ids() {
		if pk.m.kid(id) != nil {
			childID = id
		}
	}
	if childID == "" {
		t.Fatal("no derived place")
	}
	for _, name := range []string{"mine", "go-vet"} {
		res := decodeAs[struct {
			State string               `json:"state"`
			Trees []workspace.RepoTree `json:"trees"`
		}](t, child.must("check", `{"name":"`+name+`"}`))
		if res.State != "passed" {
			t.Errorf("%s in the child: %+v", name, res)
		}
		if !reflect.DeepEqual(res.Trees, childTree) {
			t.Errorf("%s: the result's tree is %v, want the child's %v", name, res.Trees, childTree)
		}
	}
	pc.cm.cmu.Lock()
	ran := slices.Clone(pc.ranOver)
	pc.cm.cmu.Unlock()
	if len(ran) != 2 {
		t.Fatalf("plans run over %v", ran)
	}
	for _, id := range ran {
		if id != childID {
			t.Errorf("a plan ran over %s, not the child's place %s", id, childID)
		}
	}
	// The parent's own engine ran nothing, and its place is as it was.
	if got := statusRuns(t, p.cli); got != 0 {
		t.Errorf("the parent's engine holds %d runs", got)
	}
}

func slicesEq(a, b []string) bool { return slices.Equal(a, b) }

func goModule() map[string]string { return map[string]string{"go.mod": "module m\n"} }

func statusRuns(t *testing.T, c cli) int {
	t.Helper()
	text, isErr := c.do("check_status", `{}`)
	if isErr {
		t.Fatal(text)
	}
	return strings.Count(text, `"run":`)
}

func textsOf(ts []workspace.ProjectText) []string {
	var out []string
	for _, p := range ts {
		b, _ := json.Marshal(p)
		out = append(out, string(b))
	}
	return out
}

// A session opened for a derived place, by its token, has the checks of its parent's project,
// listed by check_status and in its statement.
func TestADerivedPlaceHasItsParentsDerivedChecks(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files map[string]string
		want  []string
	}{
		{"a parent with a Go module", map[string]string{"go.mod": "module m\n"}, []string{"go-test", "go-vet"}},
		{"a parent without a project", map[string]string{"notes.txt": "x"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pk := newPlaceKitWith(t, tc.files)
			s := pk.sess()
			if got := s.engine.Names(); !slicesEq(got, tc.want) {
				t.Fatalf("the parent's checks: %v, want %v", got, tc.want)
			}
			d := pk.deriveIn(s)
			child := pk.open(d.Secret)
			if got := statusNames(t, child.cli); !slicesEq(got, tc.want) {
				t.Errorf("the child's checks: %v, want %v", got, tc.want)
			}
			text := statementText(t, child.cli)
			for _, n := range tc.want {
				if !strings.Contains(text, "check "+n+":") {
					t.Errorf("the child's statement lacks check %s:\n%s", n, text)
				}
			}
		})
	}
}

// Of the parent's checks a derived place inherits only those fixed from the person's tree:
// the derived ones and the project's, not one added later.
func TestADerivedPlaceInheritsOnlyChecksFixedFromThePersonsTree(t *testing.T) {
	pk := newPlaceKitWith(t, goModule())
	s := pk.sess()
	plan := workspace.Plan{Run: []workspace.PlanCommand{{Argv: []string{"vet"}}}}
	if _, err := s.engine.Add(map[string]Check{
		"late":    {Plan: plan},
		"project": {Plan: plan, Origin: "from workspace.md"},
	}); err != nil {
		t.Fatal(err)
	}
	d := pk.deriveIn(s)
	child := pk.open(d.Secret)
	if got, want := statusNames(t, child.cli), []string{"go-test", "go-vet", "project"}; !slicesEq(got, want) {
		t.Errorf("the child's checks: %v, want %v", got, want)
	}
}

// A derived place has the parent's project checks, project text and notes.
func TestADerivedPlaceInheritsTheParentsProjectChecksTextAndNotes(t *testing.T) {
	files := goModule()
	files["workspace.md"] = projectMD
	pk := newPlaceKitWith(t, files, func(o *Options) {
		o.EcosystemChecks = EcosystemChecks{Enabled: []string{"all"}}
	})
	s := pk.sess()
	if len(s.projectTexts()) == 0 {
		t.Fatal("the parent read no project text")
	}
	d := pk.deriveIn(s)
	child := pk.open(d.Secret)
	names := statusNames(t, child.cli)
	for _, n := range []string{"unit", "nolock"} {
		if !slices.Contains(names, n) {
			t.Fatalf("the child lacks the project check %q: %v", n, names)
		}
	}
	ps, err := s.statement(bounded(t))
	if err != nil {
		t.Fatal(err)
	}
	cs, err := child.r.Place(bounded(t))
	if err != nil || cs == nil {
		t.Fatal(cs, err)
	}
	if len(cs.ProjectText) == 0 || !slicesEq(textsOf(cs.ProjectText), textsOf(ps.ProjectText)) {
		t.Errorf("project text: child %v, parent %v", cs.ProjectText, ps.ProjectText)
	}
	for _, n := range s.projNotes {
		if !strings.Contains(notesOf(cs), n) {
			t.Errorf("the child's statement lacks the note %q", n)
		}
	}
}

// A task's pending question has the child's place id taken out of every text, the handle put
// in its place.
func TestATasksQuestionsHaveTheChildsPlaceIDTakenOut(t *testing.T) {
	pk := newPlaceKitWith(t, nil)
	s := pk.sess()
	d := pk.deriveIn(s)
	id := pk.m.ids()[0]
	st, err := s.cleanTask(&questionTask{id: id}).State(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	q := st.Questions["q"]
	if strings.Contains(q.Message+q.URL+string(q.Schema), id) || !strings.Contains(q.Message, d.Handle) {
		t.Errorf("the question: %+v", q)
	}
}
