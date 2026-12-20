package box

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agenttool"
	workspace "github.com/ChristopherDavenport/agentworkspace"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/internal/bind"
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

func newPlaceKit(t *testing.T, on bool) *placeKit { return newPlaceKitWith(t, on, nil) }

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

// newPlaceKitWith is newPlaceKit with the parent's place holding files, over which go-test
// and go-vet are derived, when files is not nil.
func newPlaceKitWith(t *testing.T, on bool, files map[string]string, edits ...func(*Options)) *placeKit {
	t.Helper()
	pk := &placeKit{dirs: map[string]string{}, dials: map[string]int{}}
	pk.peerKit = newPeerKit(t, func(o *Options) {
		o.PlaceArgument = on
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

// call is a call of the session's relayed tools as a client makes it: its claim first, which
// may rewrite the arguments, then the call.
func (pk *placeKit) call(s *session, tool, args string) (string, error) {
	pk.t.Helper()
	ctx := agenttool.ContextWithTasks(bounded(pk.t), nil)
	c := bind.Call{Tool: tool, Call: agenttool.Call{ID: tool + "-call", Args: json.RawMessage(args)}}
	f, err := s.l.Facts(ctx, c)
	if err != nil {
		return err.Error(), err
	}
	if f.Rewrite != nil {
		c.Args = f.Rewrite
	}
	res, err := s.l.Call(ctx, c)
	if err != nil {
		return err.Error(), err
	}
	return tools.Text(res), nil
}

func (pk *placeKit) childDir(t *testing.T) string {
	t.Helper()
	pk.mu.Lock()
	defer pk.mu.Unlock()
	if len(pk.dirs) != 1 {
		t.Fatalf("derived places dialed: %v", pk.dirs)
	}
	for _, d := range pk.dirs {
		return d
	}
	return ""
}

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func TestThePlaceArgumentIsInEveryRelayedSchemaOnlyWhenOn(t *testing.T) {
	for _, on := range []bool{false, true} {
		pk := newPlaceKit(t, on)
		p := pk.session()
		got, err := p.r.Tools(bounded(t))
		if err != nil {
			t.Fatal(err)
		}
		relayed := map[string]bool{}
		for _, w := range pk.srv.rel.tools {
			relayed[w.Name()] = true
		}
		n := 0
		for _, g := range got {
			b, _ := json.Marshal(g)
			has := strings.Contains(string(b), placeDescription)
			switch {
			case relayed[g.Name()]:
				n++
				if has != on {
					t.Errorf("on=%v: the schema of %s has the place argument: %v", on, g.Name(), has)
				}
				if !on {
					w := pk.srv.rel.tools[0]
					for _, x := range pk.srv.rel.tools {
						if x.Name() == g.Name() {
							w = x
						}
					}
					a, _ := readOf(g)
					b, _ := readOf(w)
					if !reflect.DeepEqual(a, b) {
						t.Errorf("off: %s is not the relay's record", g.Name())
					}
				}
			case has && on && (g.Name() == "return" || strings.HasPrefix(g.Name(), "check")):
				// The box's own tools that act in a place take it too (see the box tools' test).
			case has:
				t.Errorf("on=%v: %s is not relayed and takes the place argument", on, g.Name())
			}
		}
		if n == 0 {
			t.Fatal("no relayed tool listed")
		}
		// The relay's own records never change: sameListing compares them.
		for _, w := range pk.srv.rel.tools {
			if strings.Contains(string(w.Definition.Parameters), placeDescription) {
				t.Errorf("the relay's record of %s was changed", w.Name())
			}
		}
	}
}

func TestAWriteWithPlaceLandsInTheDerivedPlaceAndTheReverse(t *testing.T) {
	pk := newPlaceKit(t, true)
	s := pk.sess()
	d := pk.deriveIn(s)
	if text, err := pk.call(s, "write", `{"path":"a.txt","content":"child","place":"`+d.Handle+`"}`); err != nil {
		t.Fatalf("write in p1: %v: %s", err, text)
	}
	cd := pk.childDir(t)
	if b, err := os.ReadFile(filepath.Join(cd, "a.txt")); err != nil || string(b) != "child" {
		t.Errorf("the child's file: %q, %v", b, err)
	}
	if exists(filepath.Join(pk.m.dir, "a.txt")) {
		t.Error("the write reached the parent's place")
	}
	if _, err := pk.call(s, "write", `{"path":"b.txt","content":"parent"}`); err != nil {
		t.Fatal(err)
	}
	if !exists(filepath.Join(pk.m.dir, "b.txt")) || exists(filepath.Join(cd, "b.txt")) {
		t.Error("a write with no place did not stay in the parent's place")
	}
	// A read with place sees the child's file, not the parent's.
	if text, err := pk.call(s, "read", `{"path":"a.txt","place":"p1"}`); err != nil || !strings.Contains(text, "child") {
		t.Errorf("read in p1: %q, %v", text, err)
	}
	if _, err := pk.call(s, "read", `{"path":"a.txt"}`); err == nil {
		t.Error("the parent has the child's file")
	}
}

func TestARoutedCallsFactsAreThePlacesWithThePlaceSubject(t *testing.T) {
	pk := newPlaceKit(t, true)
	s := pk.sess()
	d := pk.deriveIn(s)
	ctx := bounded(t)
	subjects := func(args string) []string {
		f, err := s.l.Facts(ctx, bind.Call{Tool: "write", Call: agenttool.Call{ID: "w", Args: json.RawMessage(args)}})
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, c := range f.Calls {
			out = append(out, c.Text)
		}
		return out
	}
	with := subjects(`{"path":"a.txt","content":"x","place":"` + d.Handle + `"}`)
	if !slicesHas(with, "place:p1") {
		t.Errorf("facts of a routed call: %v", with)
	}
	for _, x := range with {
		for _, id := range pk.m.ids() {
			if strings.Contains(x, id) {
				t.Errorf("a claim names a place id: %v", with)
			}
		}
	}
	if without := subjects(`{"path":"a.txt","content":"x"}`); slicesHas(without, "place:p1") {
		t.Errorf("facts of a call with no place: %v", without)
	}
	// An empty claim stays empty and non-nil; a claim of the call itself is left alone.
	if f := withPlaceSubject(noSubjects(), "p1", json.RawMessage(`{"a":1}`)); f.Calls == nil || len(f.Calls) != 1 {
		t.Errorf("an empty claim with the subject: %+v", f)
	}
	// A claim of the call itself (nil) is written out: the call with its own arguments, and the
	// subject beside it.
	f := withPlaceSubject(agenttool.Facts{}, "p1", json.RawMessage(`{"a":1}`))
	if len(f.Calls) != 2 || string(f.Calls[0].Args) != `{"a":1}` || f.Calls[0].Tool != "" || f.Calls[1].Text != "place:p1" {
		t.Errorf("a claim of the call itself: %+v", f)
	}
}

func slicesHas(s []string, x string) bool {
	for _, y := range s {
		if y == x {
			return true
		}
	}
	return false
}

func TestARoutedCallUsesTheRoutedSessionsGuard(t *testing.T) {
	pk := newPlaceKit(t, true)
	s := pk.sess()
	d := pk.deriveIn(s)
	// The first call opens the place.
	if _, err := pk.call(s, "ls", `{"place":"`+d.Handle+`"}`); err != nil {
		t.Fatal(err)
	}
	es := s.embeddedSessions()
	if len(es) != 1 {
		t.Fatalf("embedded sessions: %d", len(es))
	}
	var parentGuard, childGuard atomic.Int32
	s.l.guard = func(context.Context, string, []byte) error { parentGuard.Add(1); return errors.New("parent guard") }
	es[0].l.guard = func(context.Context, string, []byte) error { childGuard.Add(1); return errors.New("child guard") }
	text, err := pk.call(s, "write", `{"path":"g.txt","content":"x","place":"p1"}`)
	if err == nil || !strings.Contains(text, "child guard") || parentGuard.Load() != 0 || childGuard.Load() == 0 {
		t.Errorf("routed write: %q, %v (parent guard %d, child guard %d)", text, err, parentGuard.Load(), childGuard.Load())
	}
	if _, err := pk.call(s, "write", `{"path":"g.txt","content":"x"}`); err == nil || !strings.Contains(err.Error(), "parent guard") {
		t.Errorf("an unrouted write: %v", err)
	}
}

func TestAPlaceArgumentThatNamesNoOpenPlaceIsRefusedInFixedWords(t *testing.T) {
	pk := newPlaceKit(t, true)
	s := pk.sess()
	d1, d2, d3 := pk.deriveIn(s), pk.deriveIn(s), pk.deriveIn(s)
	call := func(h string) string {
		text, err := pk.call(s, "ls", `{"place":"`+h+`"}`)
		if err == nil {
			t.Fatalf("a call in %s was not refused: %s", h, text)
		}
		return text
	}
	if text := call("p9"); !strings.Contains(text, `no derived place with the handle "p9" is open`) {
		t.Errorf("unknown: %q", text)
	}
	// dropped: the table forgets it, and the handle is unknown to calls.
	if _, err := pk.call(s, "ls", `{"place":"`+d1.Handle+`"}`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.drop(bounded(t), d1.Handle); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	n := len(s.table)
	s.mu.Unlock()
	if n != 0 {
		t.Errorf("the table holds %d entries after a drop", n)
	}
	if text := call(d1.Handle); !strings.Contains(text, "is open to this session") || !strings.Contains(text, "no derived place") {
		t.Errorf("dropped: %q", text)
	}
	// held: a peer opened p2 and returned it.
	c2 := pk.open(d2.Secret)
	c2.must("return", `{}`)
	if text := call(d2.Handle); !strings.Contains(text, "held or brought") {
		t.Errorf("held: %q", text)
	}
	// open through another connection.
	c3 := pk.open(d3.Secret)
	if text := call(d3.Handle); !strings.Contains(text, "open through another connection") {
		t.Errorf("another connection: %q", text)
	}
	_ = c3
	// A key in another case is refused, naming it; the place argument must be a string.
	if text, err := pk.call(s, "ls", `{"Place":"p1"}`); err == nil || !strings.Contains(text, `"Place"`) {
		t.Errorf("a Place key: %q, %v", text, err)
	}
	if _, err := pk.call(s, "ls", `{"place":3}`); err == nil {
		t.Error("a place that is not a string was taken")
	}
	if _, err := pk.call(s, "ls", `{"place":""}`); err == nil {
		t.Error("an empty place was taken")
	}
	for _, id := range pk.m.ids() {
		for _, x := range []string{call("p9"), call(d1.Handle), call(d2.Handle), call(d3.Handle)} {
			if strings.Contains(x, id) {
				t.Errorf("a refusal names a place id: %s", x)
			}
		}
	}
}

func TestTwoFirstCallsInAPlaceOpenItOnce(t *testing.T) {
	pk := newPlaceKit(t, true)
	s := pk.sess()
	d := pk.deriveIn(s)
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := pk.call(s, "ls", `{"place":"`+d.Handle+`"}`)
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Error(err)
		}
	}
	pk.mu.Lock()
	defer pk.mu.Unlock()
	for id, n := range pk.dials {
		if n != 1 {
			t.Errorf("the place %s was dialed %d times", id, n)
		}
	}
	if len(pk.dials) != 1 {
		t.Errorf("dials: %v", pk.dials)
	}
}

func TestAPlaceOpenedForACallCannotBeRedeemedAndTheReverse(t *testing.T) {
	pk := newPlaceKit(t, true)
	s := pk.sess()
	d := pk.deriveIn(s)
	if _, err := pk.call(s, "ls", `{"place":"p1"}`); err != nil {
		t.Fatal(err)
	}
	if text, isErr := pk.tryOpen(d.Secret); !isErr || !strings.Contains(text, opensNothing) {
		t.Errorf("redeeming a place a call holds: %q, %v", text, isErr)
	}
	// The reverse is in the refusal test (another connection); here the place comes back to
	// the secret once the parent's embedded session lets go.
}

func TestTheParentsEndRestsTheEmbeddedPlaceAndTheSecretOpensItAgain(t *testing.T) {
	pk := newPlaceKit(t, true)
	s := pk.sess()
	d := pk.deriveIn(s)
	if _, err := pk.call(s, "write", `{"path":"a.txt","content":"x","place":"p1"}`); err != nil {
		t.Fatal(err)
	}
	_ = s.end() // the parent is left with a live peer: that is an error of the end, not of this test
	if len(pk.m.rested) != 1 {
		t.Fatalf("the maker was asked to rest %v", pk.m.rested)
	}
	s.mu.Lock()
	n := len(s.table)
	s.mu.Unlock()
	if n != 0 {
		t.Errorf("the table holds %d entries after the end", n)
	}
	again := pk.open(d.Secret)
	if len(pk.m.reopened) != 1 {
		t.Errorf("reopened %v", pk.m.reopened)
	}
	// The work done through the argument is in the place.
	if b, err := os.ReadFile(filepath.Join(pk.childDir(t), "a.txt")); err != nil || string(b) != "x" {
		t.Errorf("the file: %q, %v", b, err)
	}
	again.must("return", `{}`)
}

func TestATaskInAnEmbeddedPlaceKeepsTheParentActive(t *testing.T) {
	pk := newPlaceKit(t, true)
	s := pk.sess()
	pk.deriveIn(s)
	if _, err := pk.call(s, "ls", `{"place":"p1"}`); err != nil {
		t.Fatal(err)
	}
	before := s.active()
	es := s.embeddedSessions()
	if len(es) != 1 {
		t.Fatalf("embedded: %d", len(es))
	}
	release := es[0].hold()
	if got := s.active(); got != before+1 {
		t.Errorf("active with a task in the embedded place: %d, want %d", got, before+1)
	}
	release()
	if got := s.active(); got != before {
		t.Errorf("active after the task: %d, want %d", got, before)
	}
}

// resumer is an executor that finds tasks again, or says they are lost.
type resumer struct {
	bind.Executor
	task agenttool.Task
	seen atomic.Int32
}

func (r *resumer) ResumeTask(context.Context, string, agenttool.Background) (agenttool.Task, error) {
	r.seen.Add(1)
	if r.task == nil {
		return nil, agenttool.ErrTaskLost
	}
	return r.task, nil
}

func TestATaskStartedWithAPlaceResumesInThatPlace(t *testing.T) {
	pk := newPlaceKit(t, true)
	s := pk.sess()
	pk.deriveIn(s)
	if _, err := pk.call(s, "ls", `{"place":"p1"}`); err != nil {
		t.Fatal(err)
	}
	es := s.embeddedSessions()[0]
	own, there := &resumer{}, &resumer{task: fakeTask{}}
	s.l.mu.Lock()
	s.l.x = own
	s.l.mu.Unlock()
	es.l.mu.Lock()
	es.l.x = there
	es.l.mu.Unlock()
	got, err := s.l.ResumeTask(bounded(t), "background", agenttool.Background{ID: "7"})
	if err != nil || got == nil || there.seen.Load() != 1 {
		t.Errorf("resume: %v, %v (embedded asked %d times)", got, err, there.seen.Load())
	}
	// A task nobody has is lost.
	there.task = nil
	if _, err := s.l.ResumeTask(bounded(t), "background", agenttool.Background{ID: "8"}); !errors.Is(err, agenttool.ErrTaskLost) {
		t.Errorf("a lost task: %v", err)
	}
}

type fakeTask struct{ agenttool.Task }

// The place's own tools ignore a field they do not know, so "refused as today" is: not
// routed. A child's session and a server with the option off send the call to their own place.
func TestAChildSessionAndAServerWithTheOptionOffDoNotRouteThePlaceArgument(t *testing.T) {
	for _, on := range []bool{true, false} {
		pk := newPlaceKit(t, on)
		parent := pk.parent()
		pk.derive(parent)
		d2 := pk.derive(parent)
		child := pk.open(d2.Secret) // p2
		child.must("write", `{"path":"c.txt","content":"child","place":"p1"}`)
		pk.mu.Lock()
		dirs := len(pk.dirs)
		pk.mu.Unlock()
		if dirs != 1 {
			t.Errorf("on=%v: a child's call with a place opened another place: %d dialed", on, dirs)
		}
		if b, err := os.ReadFile(filepath.Join(pk.childDir(t), "c.txt")); err != nil || string(b) != "child" {
			t.Errorf("on=%v: the child's own place: %q, %v", on, b, err)
		}
		if !on {
			parent.must("write", `{"path":"p.txt","content":"parent","place":"p1"}`)
			if !exists(filepath.Join(pk.m.dir, "p.txt")) {
				t.Error("off: a write with a place did not stay in the parent's place")
			}
		}
	}
}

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
			pk := newPlaceKitWith(t, true, tc.files)
			s := pk.sess()
			if got := s.engine.Names(); !slicesEq(got, tc.want) {
				t.Fatalf("the parent's checks: %v, want %v", got, tc.want)
			}
			d1, d2 := pk.deriveIn(s), pk.deriveIn(s)
			// Opened through the table.
			if _, err := pk.call(s, "ls", `{"place":"`+d1.Handle+`"}`); err != nil {
				t.Fatal(err)
			}
			es := s.embeddedSessions()[0]
			if got := es.engine.Names(); !slicesEq(got, tc.want) {
				t.Errorf("the embedded place's checks: %v, want %v", got, tc.want)
			}
			// Opened by secret from a second session.
			child := pk.open(d2.Secret)
			if got := statusNames(t, child.cli); !slicesEq(got, tc.want) {
				t.Errorf("the second session's place's checks: %v, want %v", got, tc.want)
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

func slicesEq(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func goModule() map[string]string { return map[string]string{"go.mod": "module m\n"} }

func TestTheBoxToolsThatCanActInAPlaceTakeThePlaceArgument(t *testing.T) {
	for _, on := range []bool{true, false} {
		pk := newPlaceKitWith(t, on, goModule())
		p := pk.session()
		list, err := p.r.Tools(bounded(t))
		if err != nil {
			t.Fatal(err)
		}
		takes := map[string]bool{"check": true, "check_status": true, "check_output": true, "return": true}
		seen := 0
		for _, tl := range list {
			b, _ := json.Marshal(tl)
			has := strings.Contains(string(b), placeDescription)
			relayed := false
			for _, w := range pk.srv.rel.tools {
				relayed = relayed || w.Name() == tl.Name()
			}
			switch {
			case relayed:
			case takes[tl.Name()]:
				seen++
				if has != on {
					t.Errorf("on=%v: %s has the place argument: %v", on, tl.Name(), has)
				}
			case has:
				t.Errorf("on=%v: %s takes the place argument", on, tl.Name())
			}
		}
		if seen != len(takes) {
			t.Errorf("on=%v: saw %d of the tools", on, seen)
		}
		if !on {
			// A place key is refused naming it.
			p.must("make", `{}`)
			if text, isErr := refused(p, "check_status", `{"place":"p1"}`); !isErr || !strings.Contains(text, "place") {
				t.Errorf("off: check_status with a place: %q, %v", text, isErr)
			}
		}
	}
}

func TestChecksInADerivedPlaceThroughThePlaceArgument(t *testing.T) {
	pk := newPlaceKitWith(t, true, goModule())
	p := pk.parent()
	d := pk.derive(p)
	pc := pk.srv.o.Maker.(*peerCheck)
	// The status of p1 lists the inherited checks, and opens the place.
	var st struct {
		Checks []struct {
			Check string `json:"check"`
		} `json:"checks"`
	}
	if err := json.Unmarshal([]byte(p.must("check_status", `{"place":"p1"}`)), &st); err != nil || len(st.Checks) != 2 {
		t.Fatalf("check_status in p1: %+v, %v", st, err)
	}
	if v := pk.views(p)["p1"]; v.State != "working (open in this session)" {
		t.Errorf("derived: %+v", v)
	}
	// A run in p1 is a run of the maker over p1, counted in the parent's idle tracking while it runs.
	p.tasks = true
	if text := p.must("check", `{"name":"go-vet","place":"p1"}`); !strings.Contains(text, "passed") {
		t.Errorf("check in p1: %s", text)
	}
	if pc.cm.planCount() != 1 {
		t.Fatalf("plans run: %d", pc.cm.planCount())
	}
	// check_output finds the run where it was made, and not in the parent's own engine.
	if text, isErr := p.do("check_output", `{"run":1,"step":"run","command":0,"place":"p1"}`); isErr || !strings.Contains(text, "run 0 ok") {
		t.Errorf("check_output in p1: %q, %v", text, isErr)
	}
	if text, _ := p.do("check_output", `{"run":1,"step":"run","command":0}`); strings.Contains(text, "run 0 ok") {
		t.Errorf("check_output found p1's run in the parent: %q", text)
	}
	// The claim names the place by handle and never by id.
	f, err := p.r.Facts(bounded(t), call("check", `{"name":"go-vet","place":"p1"}`))
	if err != nil {
		t.Fatal(err)
	}
	var texts []string
	for _, c := range f.Calls {
		texts = append(texts, c.Text)
	}
	if !slicesHas(texts, "place:p1") {
		t.Errorf("claim: %v", texts)
	}
	for _, id := range pk.m.ids() {
		for _, x := range texts {
			if strings.Contains(x, id) {
				t.Errorf("claim names a place id: %v", texts)
			}
		}
	}
	_ = d
}

func TestASessionOpenedBySecretRunsTheChecksOverItsOwnPlace(t *testing.T) {
	pk := newPlaceKitWith(t, true, goModule(), func(o *Options) {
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

func statusRuns(t *testing.T, c cli) int {
	t.Helper()
	text, isErr := c.do("check_status", `{}`)
	if isErr {
		t.Fatal(text)
	}
	return strings.Count(text, `"run":`)
}

func TestReturnWithAPlaceHandsThePlacesWorkOver(t *testing.T) {
	pk := newPlaceKitWith(t, true, goModule())
	p := pk.parent()
	d := pk.derive(p)
	p.must("write", `{"path":"c.txt","content":"x","place":"p1"}`)
	text := p.must("return", `{"place":"p1"}`)
	for _, id := range pk.m.ids() {
		if strings.Contains(text, id) {
			t.Errorf("the return names a place id: %s", text)
		}
	}
	eventually(t, "the place to be held", func() bool { return pk.views(p)["p1"].State == "held" })
	if text, isErr := refused(p, "ls", `{"place":"p1"}`); !isErr || !strings.Contains(text, "held or brought") {
		t.Errorf("a call in a held place: %q, %v", text, isErr)
	}
	if text, isErr := p.do("bring", `{"handle":"p1"}`); isErr {
		t.Errorf("bring: %q", text)
	}
	if v := pk.views(p)["p1"]; v.State != "brought" {
		t.Errorf("after bring: %+v", v)
	}
	// The parent's own return is not the child's.
	_ = d
}

func TestTheOtherBoxToolsRefuseAPlaceKeyAndTheServiceToolsSayWhy(t *testing.T) {
	pk := newPlaceKitWith(t, true, goModule())
	p := pk.parent()
	pk.derive(p)
	for _, tool := range []string{"abandon", "status", "discards", "derived"} {
		if text, isErr := refused(p, tool, `{"place":"p1"}`); !isErr || !strings.Contains(text, `"place"`) {
			t.Errorf("%s with a place: %q, %v", tool, text, isErr)
		}
	}
	if text, isErr := refused(p, "check", `{"name":"go-vet","Place":"p1"}`); !isErr || !strings.Contains(text, `"Place"`) {
		t.Errorf("check with a Place key: %q, %v", text, isErr)
	}
	s := pk.sess()
	svc := s.routed(s.servicesTool(), kindService)
	_, err := svc.Execute(bounded(t), agenttool.Call{Args: json.RawMessage(`{"place":"p1"}`)})
	if err == nil || !strings.Contains(err.Error(), `"place"`) || !strings.Contains(err.Error(), "the service tools act on this session's own place") {
		t.Errorf("a service tool with a place: %v", err)
	}
}

func TestTheStatementSaysTheToolsTakeAPlaceOnlyWhenTheOptionIsOn(t *testing.T) {
	for _, on := range []bool{true, false} {
		pk := newPlaceKit(t, on)
		p := pk.parent()
		got := strings.Contains(statementText(t, p.cli), "take an optional `place` naming a derived place's handle; without it they act here")
		if got != on {
			t.Errorf("on=%v: the statement has the note: %v", on, got)
		}
	}
}

// refused is the text with which a call is refused at its claim or its run, and whether it was.
func refused(p *psession, tool, args string) (string, bool) {
	p.t.Helper()
	if _, err := p.r.Facts(bounded(p.t), call(tool, args)); err != nil {
		return err.Error(), true
	}
	res, err := p.r.Call(bounded(p.t), call(tool, args))
	if err != nil {
		return err.Error(), true
	}
	return tools.Text(res), false
}

func TestAPlaceDroppedWhileItOpensFailsTheCallAndHangsNothing(t *testing.T) {
	pk := newPlaceKit(t, true)
	s := pk.sess()
	d := pk.deriveIn(s)
	pk.srv.whileOpening = func(h string) {
		reg := pk.srv.peerReg
		reg.mu.Lock()
		s.book().children[h].state = peerGone
		reg.mu.Unlock()
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if text, err := pk.call(s, "ls", `{"place":"`+d.Handle+`"}`); err == nil || !strings.Contains(text, "no derived place") {
			t.Errorf("the first call: %q, %v", text, err)
		}
		pk.srv.whileOpening = nil
		if text, err := pk.call(s, "ls", `{"place":"`+d.Handle+`"}`); err == nil || !strings.Contains(text, "no derived place") {
			t.Errorf("the next call: %q, %v", text, err)
		}
		s.mu.Lock()
		n := len(s.table)
		s.mu.Unlock()
		if n != 0 {
			t.Errorf("the table holds %d entries", n)
		}
		_ = s.end()
	}()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("a call or the end hangs")
	}
}

func TestTheParentsReturnToolLeavesNoEmbeddedSessionsAndNoRestError(t *testing.T) {
	for _, tool := range []string{"return", "abandon"} {
		pk := newPlaceKit(t, true)
		s := pk.sess()
		pk.deriveIn(s)
		if _, err := pk.call(s, "ls", `{"place":"p1"}`); err != nil {
			t.Fatal(err)
		}
		var res agenttool.Result
		var err error
		if tool == "return" {
			res, err = s.endWith(bounded(t), "return", pk.m.Return)
		} else {
			res, err = s.endWith(bounded(t), "abandon", pk.m.Abandon)
		}
		if err != nil {
			t.Fatalf("%s: %v %v", tool, res, err)
		}
		s.mu.Lock()
		n := len(s.table)
		s.mu.Unlock()
		if n != 0 {
			t.Errorf("%s: the table holds %d entries", tool, n)
		}
		if err := s.end(); err != nil {
			t.Errorf("%s: the end: %v", tool, err)
		}
		pk.srv.mu.Lock()
		errs := pk.srv.errs
		pk.srv.mu.Unlock()
		if len(errs) != 0 || len(pk.m.rested) != 0 {
			t.Errorf("%s: errors %v, rested %v", tool, errs, pk.m.rested)
		}
	}
}

func TestEveryRoutedResultHasTheChildsPlaceIDTakenOut(t *testing.T) {
	pk := newPlaceKitWith(t, true, goModule())
	p := pk.parent()
	pk.derive(p)
	pc := pk.srv.o.Maker.(*peerCheck)
	id := pk.m.ids()[0]
	pc.cm.cmu.Lock()
	pc.cm.runFn = func(context.Context, workspace.Plan) (workspace.RunResult, error) {
		return workspace.RunResult{}, errors.New("checkout: the run in place " + id + " failed")
	}
	pc.cm.cmu.Unlock()
	p.tasks = true
	text, _ := p.do("check", `{"name":"go-vet","place":"p1"}`)
	if strings.Contains(text, id) {
		t.Errorf("the check's result names the place id: %s", text)
	}
	if !strings.Contains(text, "p1") {
		t.Logf("the result does not name the handle (fine if the error is fixed words): %s", text)
	}
	for _, c := range []struct{ tool, args string }{{"check_status", `{"place":"p1"}`}, {"check_output", `{"run":1,"step":"run","command":0,"place":"p1"}`}} {
		text, _ := p.do(c.tool, c.args)
		if strings.Contains(text, id) {
			t.Errorf("%s names the place id: %s", c.tool, text)
		}
	}
	// A unit test of the seam: a routed relayed call's error naming the id.
	s := pk.sess()
	pk.deriveIn(s)
	s.mu.Lock()
	s.issued = map[string]string{"abc123": "p1"}
	s.mu.Unlock()
	res, err := s.cleanEnd(agenttool.Result{}, errors.New("failed in abc123"))
	if err == nil || strings.Contains(err.Error(), "abc123") || strings.Contains(tools.Text(res), "abc123") {
		t.Errorf("cleanEnd: %v", err)
	}
}

func TestADerivedPlaceInheritsOnlyChecksFixedFromThePersonsTree(t *testing.T) {
	pk := newPlaceKitWith(t, true, goModule())
	s := pk.sess()
	plan := workspace.Plan{Run: []workspace.PlanCommand{{Argv: []string{"vet"}}}}
	if _, err := s.engine.Add(map[string]Check{
		"late":    {Plan: plan},
		"project": {Plan: plan, Origin: "from workspace.md"},
	}); err != nil {
		t.Fatal(err)
	}
	d := pk.deriveIn(s)
	if _, err := pk.call(s, "ls", `{"place":"`+d.Handle+`"}`); err != nil {
		t.Fatal(err)
	}
	es := s.embeddedSessions()[0]
	if got, want := es.engine.Names(), []string{"go-test", "go-vet", "project"}; !slicesEq(got, want) {
		t.Errorf("the child's checks: %v, want %v", got, want)
	}
}

func TestAnHTTPChildConnectionListsThePlainSchemas(t *testing.T) {
	k := newHTTPKit(t, HTTPOptions{}, func(o *Options) { o.PlaceArgument = true })
	parent := k.mustDial("")
	parent.must("make", `{}`)
	d := k.derive(parent)
	child := k.mustDial(d.Secret)
	has := func(p *psession) (n int) {
		got, err := p.r.Tools(bounded(t))
		if err != nil {
			t.Fatal(err)
		}
		for _, g := range got {
			b, _ := json.Marshal(g)
			if strings.Contains(string(b), placeDescription) {
				n++
			}
		}
		return n
	}
	if has(parent) == 0 {
		t.Error("the parent's tools do not take the place argument")
	}
	if n := has(child); n != 0 {
		t.Errorf("%d of the child connection's tools take the place argument", n)
	}
}

func TestAPlaceKeyInAnotherCaseIsRefusedEverywhere(t *testing.T) {
	pk := newPlaceKitWith(t, true, goModule())
	s := pk.sess()
	d := pk.deriveIn(s)
	ctx := agenttool.ContextWithTasks(bounded(t), nil)
	for _, key := range []string{"Place", "pLaCe", "PLACE"} {
		args := json.RawMessage(`{"path":".","` + key + `":"` + d.Handle + `"}`)
		c := bind.Call{Tool: "ls", Call: agenttool.Call{ID: "x", Args: args}}
		refused := func(what string, err error) {
			if err == nil || !strings.Contains(err.Error(), `"`+key+`"`) {
				t.Errorf("%s with %s: %v", what, key, err)
			}
		}
		_, err := s.l.Facts(ctx, c)
		refused("Facts", err)
		_, err = s.l.Call(ctx, c)
		refused("Call", err)
		_, errs, err := s.l.BatchFacts(ctx, []bind.Call{c})
		if err == nil && len(errs) == 1 {
			err = errs[0]
		}
		refused("BatchFacts", err)
		if r := s.l.Replay(ctx, c); r != agenttool.ReplayUnknown {
			t.Errorf("Replay with %s: %v", key, r)
		}
		// The box's own routed tools.
		for _, tool := range []string{"check_status", "check", "return"} {
			a := json.RawMessage(`{"name":"go-vet","` + key + `":"` + d.Handle + `"}`)
			for _, tl := range s.routedTools(t) {
				if tl.Name() != tool {
					continue
				}
				_, _, ferr := agenttool.FactsOf(ctx, tl, a)
				refused(tool+" facts", ferr)
				_, xerr := tl.Execute(ctx, agenttool.Call{ID: "y", Args: a})
				refused(tool+" call", xerr)
			}
		}
	}
	if n := len(s.embeddedSessions()); n != 0 {
		t.Errorf("a refused call opened %d places", n)
	}
}

// routedTools are the box's own tools that take the place argument, as the server wraps them.
func (s *session) routedTools(t *testing.T) []agenttool.Tool {
	t.Helper()
	var out []agenttool.Tool
	for _, set := range []toolset.Builder{s.routeSet(s.checkSet(), kindEngine), s.routeSet(s.lifecycle(), kindReturn, toolReturn)} {
		got, err := set(toolset.Env{})
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, got.Tools...)
	}
	return out
}

func TestAnIdleEmbeddedSessionRestsItsPlaceAndTheNextCallOpensItAgain(t *testing.T) {
	pk := newPlaceKit(t, true)
	pk.srv.now = pk.clock.now
	s := pk.sess()
	d := pk.deriveIn(s)
	if _, err := pk.call(s, "write", `{"path":"a.txt","content":"x","place":"p1"}`); err != nil {
		t.Fatal(err)
	}
	// Not idle long enough: nothing is released.
	pk.clock.advance(4 * time.Minute)
	pk.srv.sweepEmbedded()
	if len(pk.m.rested) != 0 || len(s.embeddedSessions()) != 1 {
		t.Fatalf("released early: rested %v", pk.m.rested)
	}
	pk.clock.advance(2 * time.Minute)
	pk.srv.sweepEmbedded()
	if len(pk.m.rested) != 1 || len(s.embeddedSessions()) != 0 {
		t.Fatalf("not released: rested %v, open %d", pk.m.rested, len(s.embeddedSessions()))
	}
	s.mu.Lock()
	n := len(s.table)
	s.mu.Unlock()
	if n != 0 {
		t.Errorf("the table holds %d entries", n)
	}
	// Its secret opens it from another session, which then ends.
	other := pk.open(d.Secret)
	if b, err := os.ReadFile(filepath.Join(pk.childDir(t), "a.txt")); err != nil || string(b) != "x" {
		t.Errorf("the work: %q, %v", b, err)
	}
	_ = other.r.Close()
	eventually(t, "the second session to rest the place", func() bool {
		pk.m.pmu.Lock()
		defer pk.m.pmu.Unlock()
		return len(pk.m.rested) == 2
	})
	// The next routed call reopens it.
	if text, err := pk.call(s, "read", `{"path":"a.txt","place":"p1"}`); err != nil || !strings.Contains(text, "x") {
		t.Errorf("the call after the release: %q, %v", text, err)
	}
	if len(s.embeddedSessions()) != 1 {
		t.Error("the place was not opened again")
	}
}

func TestAnEmbeddedSessionWithATaskOrACallInFlightIsNotReleased(t *testing.T) {
	pk := newPlaceKit(t, true)
	pk.srv.now = pk.clock.now
	s := pk.sess()
	pk.deriveIn(s)
	if _, err := pk.call(s, "ls", `{"place":"p1"}`); err != nil {
		t.Fatal(err)
	}
	es := s.embeddedSessions()[0]
	release := es.hold()
	pk.clock.advance(time.Hour)
	pk.srv.sweepEmbedded()
	if len(s.embeddedSessions()) != 1 || len(pk.m.rested) != 0 {
		t.Fatal("a place with a task running was released")
	}
	release()
	// The task's time does not count as idle: a full bound must pass after it.
	pk.clock.advance(time.Minute)
	pk.srv.sweepEmbedded()
	if len(s.embeddedSessions()) != 1 {
		t.Error("released a minute after a task ended")
	}
	pk.clock.advance(5 * time.Minute)
	pk.srv.sweepEmbedded()
	if len(s.embeddedSessions()) != 0 {
		t.Error("an idle place was not released")
	}
	// A call in use holds it.
	if _, err := pk.call(s, "ls", `{"place":"p1"}`); err != nil {
		t.Fatal(err)
	}
	_, done, err := s.embedFor(bounded(t), "p1")
	if err != nil {
		t.Fatal(err)
	}
	pk.clock.advance(time.Hour)
	pk.srv.sweepEmbedded()
	if len(s.embeddedSessions()) != 1 {
		t.Error("a place in use was released")
	}
	done()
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

// taskExec is a place's executor whose call becomes a task and whose resume finds one.
type taskExec struct {
	bind.Executor
	task agenttool.Task
}

func (x *taskExec) Call(context.Context, bind.Call) (agenttool.Result, error) {
	return agenttool.Result{Output: agenttool.Text("started").Output, Task: x.task}, nil
}
func (x *taskExec) ResumeTask(context.Context, string, agenttool.Background) (agenttool.Task, error) {
	return x.task, nil
}

func TestARoutedTasksTextHasTheChildsPlaceIDTakenOutAlsoWhenResumed(t *testing.T) {
	pk := newPlaceKit(t, true)
	s := pk.sess()
	d := pk.deriveIn(s)
	if _, err := pk.call(s, "ls", `{"place":"`+d.Handle+`"}`); err != nil {
		t.Fatal(err)
	}
	id := pk.m.ids()[0]
	es := s.embeddedSessions()[0]
	es.l.mu.Lock()
	es.l.x = &taskExec{Executor: es.l.x, task: &idTask{id: id, done: make(chan struct{})}}
	es.l.mu.Unlock()
	look := func(what string, task agenttool.Task) {
		st, err := task.State(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		var all []string
		all = append(all, st.Message, st.Err.Error(), tools.Text(*st.Result))
		if f, ok := st.Result.Details.(failure); ok {
			all = append(all, string(f.Partial))
		}
		for _, x := range all {
			if strings.Contains(x, id) {
				t.Errorf("%s: the parent's client reads the place id: %q", what, x)
			}
		}
		if !strings.Contains(st.Message, d.Handle) {
			t.Errorf("%s: the handle is not there: %q", what, st.Message)
		}
	}
	res, err := s.l.Call(bounded(t), bind.Call{Tool: "bash", Call: agenttool.Call{ID: "b", Args: json.RawMessage(`{"command":"x","place":"` + d.Handle + `"}`)}})
	if err != nil || res.Task == nil {
		t.Fatalf("the routed call: %+v, %v", res, err)
	}
	look("a routed call's task", res.Task)
	// Found again after a restart of the harness: the path through the table.
	back, err := s.l.ResumeTask(bounded(t), "bash", agenttool.Background{})
	if err != nil {
		t.Fatal(err)
	}
	look("a resumed task", back)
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

type bothTaskFake struct{ answerTaskFake }

func (bothTaskFake) Output(context.Context, int64) ([]byte, int64, error) { return nil, 0, nil }

func TestAWrappedTaskHasExactlyTheOptionalInterfacesOfTheTaskItWraps(t *testing.T) {
	pk := newPlaceKit(t, true)
	s := pk.sess()
	pk.deriveIn(s)
	id := "abcdef012301"
	base := idTask{id: id, done: make(chan struct{})}
	ans := &answerTaskFake{idTask: base}
	both := &bothTaskFake{answerTaskFake: *ans}
	for _, tc := range []struct {
		name            string
		task            agenttool.Task
		answers, output bool
	}{
		{"plain", &plainTask{base}, false, false},
		{"answers", ans, true, false},
		{"output", &outputTaskFake{base}, false, true},
		{"both", both, true, true},
	} {
		w := s.cleanTask(tc.task)
		_, a := w.(agenttool.TaskAnswerer)
		_, o := w.(agenttool.TaskOutput)
		if a != tc.answers || o != tc.output {
			t.Errorf("%s: answerer %v output %v, want %v %v", tc.name, a, o, tc.answers, tc.output)
		}
		if again := s.cleanTask(w); again != w {
			t.Errorf("%s: wrapped twice", tc.name)
		}
	}
	w := s.cleanTask(ans).(agenttool.TaskAnswerer)
	if err := w.Answer(context.Background(), "k1", agenttool.Answer{}); err != nil || len(ans.got) != 1 || ans.got[0] != "k1" {
		t.Errorf("Answer did not reach the task: %v %v", err, ans.got)
	}
	if text, n, err := s.cleanTask(&outputTaskFake{base}).(agenttool.TaskOutput).Output(context.Background(), 0); err != nil || string(text) != "out" || n != 3 {
		t.Errorf("Output: %q %d %v", text, n, err)
	}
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

func TestATasksQuestionsHaveTheChildsPlaceIDTakenOut(t *testing.T) {
	pk := newPlaceKit(t, true)
	s := pk.sess()
	d := pk.deriveIn(s)
	if _, err := pk.call(s, "ls", `{"place":"`+d.Handle+`"}`); err != nil {
		t.Fatal(err)
	}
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

func TestADerivedPlaceInheritsTheParentsProjectChecksTextAndNotes(t *testing.T) {
	files := goModule()
	files["workspace.md"] = projectMD
	pk := newPlaceKitWith(t, true, files, func(o *Options) {
		o.EcosystemChecks = EcosystemChecks{Enabled: []string{"all"}}
	})
	s := pk.sess()
	if len(s.projectTexts()) == 0 {
		t.Fatal("the parent read no project text")
	}
	d := pk.deriveIn(s)
	if _, err := pk.call(s, "ls", `{"place":"`+d.Handle+`"}`); err != nil {
		t.Fatal(err)
	}
	es := s.embeddedSessions()[0]
	have, _ := es.engine.Snapshot()
	for _, n := range []string{"unit", "nolock"} {
		ck, ok := have[n]
		if !ok {
			t.Fatalf("the child lacks the project check %q: %v", n, es.engine.Names())
		}
		if !strings.HasPrefix(ck.Origin, "from workspace.md") || ck.Project != "workspace.md" {
			t.Errorf("%s: origin %q, project %q", n, ck.Origin, ck.Project)
		}
	}
	if ck := have["nolock"]; ck.NotDefinitive != "restores nothing: the files it runs against are the working tree's" {
		t.Errorf("nolock not-definitive reason: %q", ck.NotDefinitive)
	}
	if ck := have["unit"]; ck.NotDefinitive != "" && len(ck.Plan.Restore) == 0 {
		t.Errorf("unit lost its restore: %+v", ck)
	}
	// The child's statement shows what the parent's does.
	ps, err := s.statement(bounded(t))
	if err != nil {
		t.Fatal(err)
	}
	cs, err := es.statement(bounded(t))
	if err != nil {
		t.Fatal(err)
	}
	if len(cs.ProjectText) == 0 || !slicesEq(textsOf(cs.ProjectText), textsOf(ps.ProjectText)) {
		t.Errorf("project text: child %v, parent %v", cs.ProjectText, ps.ProjectText)
	}
	for _, n := range es.projNotes {
		if !strings.Contains(notesOf(cs), n) {
			t.Errorf("the child's statement lacks the note %q", n)
		}
	}
	if !slicesEq(es.projNotes, s.projNotes) {
		t.Errorf("project notes: child %v, parent %v", es.projNotes, s.projNotes)
	}
	// check_status of the handle lists the project checks.
	ctx := agenttool.ContextWithTasks(bounded(t), nil)
	for _, tl := range s.routedTools(t) {
		if tl.Name() != "check_status" {
			continue
		}
		res, err := tl.Execute(ctx, agenttool.Call{ID: "cs", Args: json.RawMessage(`{"place":"` + d.Handle + `"}`)})
		text := tools.Text(res)
		if err != nil || !strings.Contains(text, "unit") || !strings.Contains(text, "nolock") {
			t.Errorf("check_status with place: %v\n%s", err, text)
		}
	}
}

func textsOf(ts []workspace.ProjectText) []string {
	var out []string
	for _, p := range ts {
		b, _ := json.Marshal(p)
		out = append(out, string(b))
	}
	return out
}
