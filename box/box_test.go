package box

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agenttool"
	workspace "github.com/ChristopherDavenport/agentworkspace"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/connect"
	"github.com/ChristopherDavenport/workspace-mcp/offer"
	"github.com/ChristopherDavenport/workspace-mcp/tools"
	"github.com/ChristopherDavenport/workspace-mcp/toolset"
)

// fakeMaker is a maker over one directory. Each Make makes a place whose work
// is that directory, and it records what the server asks of it. Its place's
// offering is an offer server over the directory, dialed in memory.
type fakeMaker struct {
	dir   string
	inner *offer.Server

	mu         sync.Mutex
	reqs       []workspace.MakeRequest
	made       []string
	fetchRes   *workspace.FetchResult // what Fetch answers; nil is a fetch that landed
	fetched    []fetchCall
	returned   []string
	abandoned  []string
	abandonErr error // what Abandon answers, when set
	returnErr  error // what Return answers once its hold ends, when set
	makeErr    error // what Make answers beside the place it made, when set

	// makeHook and returnHook hold a call of Make and of Return once it has
	// begun, until the test releases them. nil lets the call run on.
	makeHook, returnHook *hook

	returning    atomic.Int32 // the Return calls running now
	maxReturning atomic.Int32 // the most Return calls ever running at once
}

// hook holds a fake maker's call once it has begun: a call sends on entered
// when it reaches the hook, then waits until release is closed. Each wait is
// bounded, so a test that never releases a hook fails rather than hangs.
type hook struct {
	entered chan struct{}
	release chan struct{}
}

// newHook is a hook nothing has reached and nothing has released.
func newHook() *hook {
	return &hook{entered: make(chan struct{}, 16), release: make(chan struct{})}
}

// wait is the hook's call: it announces the call, then waits until the hook is
// released, the context ends (its error is returned) or 30 seconds pass. A nil
// hook passes at once.
func (h *hook) wait(ctx context.Context) error {
	if h == nil {
		return nil
	}
	select {
	case h.entered <- struct{}{}:
	default:
	}
	select {
	case <-h.release:
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(30 * time.Second):
	}
	return nil
}

// pass is wait with no context, for a call that is not bounded.
func (h *hook) pass() {
	_ = h.wait(context.Background())
}

// failAbandons makes the fake maker's Abandon answer err from now on.
func (m *fakeMaker) failAbandons(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.abandonErr = err
}

// failReturns makes the fake maker's Return answer err from now on.
func (m *fakeMaker) failReturns(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.returnErr = err
}

// failMakes makes the fake maker's Make answer err beside the place it made,
// so the place is left behind with its error.
func (m *fakeMaker) failMakes(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.makeErr = err
}

// fetchCall is one call of the fake maker's Fetch: the place it was given and
// the request.
type fetchCall struct {
	id  string
	req workspace.FetchRequest
}

// newFakeMaker is a fake maker over a fresh directory, with its place's
// offering serving the standard set there at the default read limit.
func newFakeMaker(t *testing.T) *fakeMaker {
	t.Helper()
	return newFakeMakerAt(t, 0)
}

// newFakeMakerAt is newFakeMaker whose place's offering serves reads at
// maxRead (zero is the default).
func newFakeMakerAt(t *testing.T, maxRead int64) *fakeMaker {
	t.Helper()
	dir, ws := localDir(t)
	inner, err := offer.NewServer(offer.ServeOptions{Name: "place", Version: "test", Processes: true, MaxReadBytes: maxRead},
		toolset.Env{Workspace: ws, Files: tools.NewFiles(ws)}, toolset.Standard())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { inner.Close() })
	return &fakeMaker{dir: dir, inner: inner}
}

// fakePlace is a made place: a network with no route and a process limit, both
// the maker's word.
func fakePlace() workspace.Place {
	return workspace.Place{
		Network: &workspace.Network{Source: workspace.SourceMade, Mode: workspace.NetworkNone},
		Limits:  &workspace.Limits{Source: workspace.SourceMade, PIDs: 256},
	}
}

func (m *fakeMaker) Make(_ context.Context, req workspace.MakeRequest) (workspace.Made, error) {
	m.mu.Lock()
	id := fmt.Sprintf("0123456789%02x", len(m.made)+1)
	m.reqs = append(m.reqs, req)
	m.made = append(m.made, id)
	makeErr := m.makeErr
	m.mu.Unlock()
	m.makeHook.pass()
	return workspace.Made{ID: id, Workdir: m.dir, Place: fakePlace(), Persistent: req.Persistent}, makeErr
}

// fakeFetchOutput is the output the fake maker's Fetch answers, so a test can
// tell the answer came from it.
const fakeFetchOutput = "fetched by the fake maker"

func (m *fakeMaker) Fetch(_ context.Context, id string, req workspace.FetchRequest) (workspace.FetchResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.fetched = append(m.fetched, fetchCall{id: id, req: req})
	if m.fetchRes != nil {
		return *m.fetchRes, nil
	}
	return workspace.FetchResult{Ran: true, Output: fakeFetchOutput, Files: []string{"sub/out.txt"}}, nil
}

// fetches reads the fake maker's record of Fetch calls under its lock.
func (m *fakeMaker) fetches() []fetchCall {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]fetchCall(nil), m.fetched...)
}

// Return counts the calls running at once, and holds at its hook, which it
// reaches after it has recorded the call. A hold that its context ends answers
// that context's error.
func (m *fakeMaker) Return(ctx context.Context, id string) (workspace.Returned, error) {
	n := m.returning.Add(1)
	defer m.returning.Add(-1)
	for {
		top := m.maxReturning.Load()
		if n <= top || m.maxReturning.CompareAndSwap(top, n) {
			break
		}
	}
	m.mu.Lock()
	m.returned = append(m.returned, id)
	m.mu.Unlock()
	if err := m.returnHook.wait(ctx); err != nil {
		return workspace.Returned{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return workspace.Returned{}, m.returnErr
}

func (m *fakeMaker) Abandon(_ context.Context, id string) (workspace.Returned, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.abandoned = append(m.abandoned, id)
	return workspace.Returned{}, m.abandonErr
}

func (m *fakeMaker) Discards(context.Context, string) (workspace.DiscardList, error) {
	return workspace.DiscardList{}, nil
}

func (m *fakeMaker) Status(context.Context, string) (workspace.PlaceStatus, error) {
	return workspace.PlaceStatus{}, nil
}

func (m *fakeMaker) Sweep(context.Context) ([]workspace.Swept, error) { return nil, nil }

// dial connects the place's offering in memory. argv is not read: the test's
// ExecArgv names no process.
func (m *fakeMaker) dial(_ context.Context, _ []string) (sdk.Transport, error) {
	st, ct := sdk.NewInMemoryTransports()
	if _, err := m.inner.Connect(context.Background(), st, nil); err != nil {
		return nil, err
	}
	return ct, nil
}

// reqsMode is the mode of the last make's request.
func (m *fakeMaker) reqsMode() workspace.MakeMode {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.reqs) == 0 {
		return ""
	}
	return m.reqs[len(m.reqs)-1].Mode
}

// recorded reads the maker's record under its lock.
func (m *fakeMaker) recorded() (made, returned, abandoned []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.made...), append([]string(nil), m.returned...), append([]string(nil), m.abandoned...)
}

// testOptions are the server's options over m: the standard set, a request
// over /work/repo and an offering argv that names the place.
func testOptions(m *fakeMaker) Options {
	return Options{
		Name: "box", Version: "test", Maker: m,
		ExecArgv: func(_ context.Context, id string, _ []string) ([]string, error) {
			return []string{"inner", id}, nil
		},
		Request: workspace.MakeRequest{Location: "/work/repo"},
		Offer:   func(workspace.Made) []string { return []string{"offer"} },
		Sets:    []toolset.Builder{toolset.Standard()},
		Dial:    m.dial,
	}
}

// closeWithin closes srv, which waits for its sessions' ends, and fails the
// test if that takes more than 30 seconds.
func closeWithin(t *testing.T, srv *Server) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- srv.Close() }()
	select {
	case err := <-done:
		return err
	case <-time.After(30 * time.Second):
		t.Error("the server did not close: a session did not end")
		return nil
	}
}

// newBox is a server over o, closed when the test ends.
func newBox(t *testing.T, o Options) *Server {
	t.Helper()
	srv, err := NewServer(o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := closeWithin(t, srv); err != nil {
			t.Errorf("closing the server: %v", err)
		}
	})
	return srv
}

// client connects a client to srv in memory, closed when the test ends.
func client(t *testing.T, srv *Server) *connect.Remote {
	t.Helper()
	st, ct := sdk.NewInMemoryTransports()
	if _, err := srv.Connect(context.Background(), st); err != nil {
		t.Fatal(err)
	}
	r, err := connect.Connect(context.Background(), ct, connect.ConnectOptions{Name: "client", Version: "test", Sets: askHarness})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	return r
}

// run calls tool with args on r, the call stamped as a decision would stamp it.
func run(t *testing.T, r *connect.Remote, tool, args string) (agenttool.Result, error) {
	t.Helper()
	return r.Call(bounded(t), stamped(t, r, call(tool, args)))
}

// runReturn calls return on r as an inline call: the client takes no task, so
// the call answers when the return ends. A task the server ran anyway is
// waited for.
func runReturn(t *testing.T, r *connect.Remote) (agenttool.Result, error) {
	t.Helper()
	res, err := r.Call(agenttool.ContextWithTasks(bounded(t), nil), stamped(t, r, call(toolReturn, "{}")))
	if err == nil && res.Task != nil {
		select {
		case <-res.Task.Done():
		case <-time.After(30 * time.Second):
			t.Fatal("the return task did not end")
		}
	}
	return res, err
}

// madeAnswer is what make answers: the place and its statement.
type madeAnswer struct {
	Made  workspace.Made  `json:"made"`
	Place workspace.Place `json:"place"`
}

// mk calls make with args and decodes its answer.
func mk(t *testing.T, r *connect.Remote, args string) (madeAnswer, error) {
	t.Helper()
	var ans madeAnswer
	res, err := run(t, r, toolMake, args)
	if err != nil {
		return ans, err
	}
	if err := json.Unmarshal([]byte(tools.Text(res)), &ans); err != nil {
		t.Fatalf("make answered %q: %v", tools.Text(res), err)
	}
	return ans, nil
}

// oneTool is a set of one tool, which the standard set is not.
func oneTool(toolset.Env) (toolset.Set, error) {
	return toolset.Set{
		ID: "test/one", Version: "1",
		Tools: []agenttool.Tool{agenttool.NewFunc("only", "The only tool of the test set.",
			json.RawMessage(`{"type":"object"}`),
			func(context.Context, agenttool.Call) (agenttool.Result, error) { return agenttool.Text("only"), nil })},
	}, nil
}

func TestBeforeMakeThereIsNoPlace(t *testing.T) {
	srv := newBox(t, testOptions(newFakeMaker(t)))
	r := client(t, srv)
	const want = "no place: call make first"
	if _, err := r.Call(bounded(t), call("read", `{"path":"notes.txt"}`)); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("read before make gave %v; want an error containing %q", err, want)
	}
	if _, err := r.Place(bounded(t)); err == nil || !strings.Contains(err.Error(), "not made yet") {
		t.Errorf("the place statement before make gave %v; want not made yet", err)
	}
}

func TestMakeWriteRead(t *testing.T) {
	m := newFakeMaker(t)
	srv := newBox(t, testOptions(m))
	r := client(t, srv)
	ans, err := mk(t, r, `{}`)
	if err != nil {
		t.Fatalf("make: %v", err)
	}
	if made, _, _ := m.recorded(); len(made) != 1 || ans.Made.ID != made[0] {
		t.Fatalf("make answered place %q, want the made place %v", ans.Made.ID, made)
	}
	if _, err := run(t, r, "write", `{"path":"notes.txt","content":"hello"}`); err != nil {
		t.Fatalf("write: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(m.dir, "notes.txt"))
	if err != nil || string(got) != "hello" {
		t.Errorf("the place's file = %q, %v; want hello", got, err)
	}
	res, err := run(t, r, "read", `{"path":"notes.txt"}`)
	if err != nil || !strings.Contains(res.Output.String(), "hello") {
		t.Errorf("read back: %+v, %v", res, err)
	}
}

func TestThePlaceStatementCarriesTheMadeMembers(t *testing.T) {
	m := newFakeMaker(t)
	srv := newBox(t, testOptions(m))
	r := client(t, srv)
	if _, err := mk(t, r, `{}`); err != nil {
		t.Fatalf("make: %v", err)
	}
	p, err := r.Place(bounded(t))
	if err != nil || p == nil {
		t.Fatalf("the place statement = %+v, %v", p, err)
	}
	if p.Network == nil || p.Network.Mode != workspace.NetworkNone || p.Network.Source != workspace.SourceMade {
		t.Errorf("network = %+v; want the made no-route network", p.Network)
	}
	if p.Limits == nil || p.Limits.PIDs != 256 {
		t.Errorf("limits = %+v; want the made 256 processes", p.Limits)
	}
}

func TestReturnEndsThePlace(t *testing.T) {
	m := newFakeMaker(t)
	srv := newBox(t, testOptions(m))
	r := client(t, srv)
	ans, err := mk(t, r, `{}`)
	if err != nil {
		t.Fatalf("make: %v", err)
	}
	if _, err := runReturn(t, r); err != nil {
		t.Fatalf("return: %v", err)
	}
	if _, returned, _ := m.recorded(); len(returned) != 1 || returned[0] != ans.Made.ID {
		t.Errorf("the maker returned %v; want [%s]", returned, ans.Made.ID)
	}
	if _, err := r.Call(bounded(t), call("read", `{"path":"notes.txt"}`)); err == nil || !strings.Contains(err.Error(), "no place") {
		t.Errorf("read after return gave %v; want no place", err)
	}
	if _, err := mk(t, r, `{}`); err == nil || !strings.Contains(err.Error(), "made already") {
		t.Errorf("a second make gave %v; want it refused as made already", err)
	}
}

func TestASessionsEndReturnsItsPlace(t *testing.T) {
	m := newFakeMaker(t)
	srv := newBox(t, testOptions(m))
	r := client(t, srv)
	ans, err := mk(t, r, `{}`)
	if err != nil {
		t.Fatalf("make: %v", err)
	}
	if err := r.Close(); err != nil {
		t.Fatalf("closing the client: %v", err)
	}
	if err := closeWithin(t, srv); err != nil {
		t.Fatalf("the session's end: %v", err)
	}
	if _, returned, abandoned := m.recorded(); len(returned) != 1 || returned[0] != ans.Made.ID || len(abandoned) != 0 {
		t.Errorf("the maker returned %v and abandoned %v; want the place returned once", returned, abandoned)
	}
}

// TestMakeAnswersWhetherItFoundThePlace checks that make always answers found:
// true only when the location's running persistent place was taken, and that
// a make which found one makes nothing.
func TestMakeAnswersWhetherItFoundThePlace(t *testing.T) {
	running := func(context.Context, string) (workspace.Made, bool, error) {
		return workspace.Made{ID: "running-place", Workdir: "/work/repo", Place: fakePlace(), Persistent: true}, true, nil
	}
	none := func(context.Context, string) (workspace.Made, bool, error) { return workspace.Made{}, false, nil }
	for _, tc := range []struct {
		name       string
		args       string
		persistent func(context.Context, string) (workspace.Made, bool, error)
		wantFound  bool
		wantMakes  int
	}{
		{name: "a plain make makes its place", args: `{}`, persistent: nil, wantFound: false, wantMakes: 1},
		{name: "a persistent make with none running makes one", args: `{"persistent":true}`, persistent: none, wantFound: false, wantMakes: 1},
		{name: "a persistent make with a running place finds it", args: `{"persistent":true}`, persistent: running, wantFound: true, wantMakes: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newFakeMaker(t)
			o := testOptions(m)
			o.Allow.Persistent = true
			o.Persistent = tc.persistent
			r := client(t, newBox(t, o))
			res, err := run(t, r, toolMake, tc.args)
			if err != nil {
				t.Fatalf("make: %v", err)
			}
			var ans map[string]json.RawMessage
			if err := json.Unmarshal([]byte(tools.Text(res)), &ans); err != nil {
				t.Fatalf("make answered %q: %v", tools.Text(res), err)
			}
			raw, ok := ans["found"]
			if !ok {
				t.Fatalf("make answered %q with no found member", tools.Text(res))
			}
			var found bool
			if err := json.Unmarshal(raw, &found); err != nil {
				t.Fatalf("found = %s: %v", raw, err)
			}
			if found != tc.wantFound {
				t.Errorf("found = %v; want %v", found, tc.wantFound)
			}
			if made, _, _ := m.recorded(); len(made) != tc.wantMakes {
				t.Errorf("the maker made %v; want %d makes", made, tc.wantMakes)
			}
		})
	}
}

// TestAFoundPlaceThatFailsToStartIsLeftAndFoundAgain: a persistent make finds
// the running place and then its offering fails to start. The make is refused
// without the found place being abandoned (only let go), and a second make
// finds it again and answers found true, with the maker making nothing.
func TestAFoundPlaceThatFailsToStartIsLeftAndFoundAgain(t *testing.T) {
	m := newFakeMaker(t)
	o := testOptions(m)
	o.Allow.Persistent = true
	o.Persistent = func(context.Context, string) (workspace.Made, bool, error) {
		return workspace.Made{ID: "running-place", Workdir: "/work/repo", Place: fakePlace(), Persistent: true}, true, nil
	}
	// The first dial fails, so the place's offering does not start; later dials
	// reach the fake place's offering.
	var dials atomic.Int32
	o.Dial = func(ctx context.Context, argv []string) (sdk.Transport, error) {
		if dials.Add(1) == 1 {
			return nil, fmt.Errorf("the offering did not start")
		}
		return m.dial(ctx, argv)
	}
	r := client(t, newBox(t, o))
	if _, err := mk(t, r, `{"persistent":true}`); err == nil || !strings.Contains(err.Error(), "the offering did not start") {
		t.Fatalf("the make whose offering did not start gave %v; want its start error", err)
	}
	if made, _, abandoned := m.recorded(); len(made) != 0 || len(abandoned) != 0 {
		t.Errorf("made %v and abandoned %v; want the found place left alone", made, abandoned)
	}
	res, err := run(t, r, toolMake, `{"persistent":true}`)
	if err != nil {
		t.Fatalf("the second make: %v", err)
	}
	var ans struct {
		Found bool `json:"found"`
	}
	if err := json.Unmarshal([]byte(tools.Text(res)), &ans); err != nil {
		t.Fatalf("make answered %q: %v", tools.Text(res), err)
	}
	if !ans.Found {
		t.Errorf("the second make answered found = false; want the running place found again: %q", tools.Text(res))
	}
	if made, returned, abandoned := m.recorded(); len(made) != 0 || len(returned) != 0 || len(abandoned) != 0 {
		t.Errorf("made %v, returned %v, abandoned %v; want the maker to have done nothing", made, returned, abandoned)
	}
}

func TestAPersistentPlaceIsLeftAndItsHoldReleased(t *testing.T) {
	m := newFakeMaker(t)
	o := testOptions(m)
	o.Allow.Persistent = true
	o.Persistent = func(context.Context, string) (workspace.Made, bool, error) { return workspace.Made{}, false, nil }
	srv := newBox(t, o)
	first := client(t, srv)
	if _, err := mk(t, first, `{"persistent":true}`); err != nil {
		t.Fatalf("make persistent: %v", err)
	}
	if err := first.Close(); err != nil {
		t.Fatalf("closing the client: %v", err)
	}
	// The hold goes with the session's end, which is not waited for by a
	// call, so the next make is tried again until it is free.
	second := client(t, srv)
	deadline := time.Now().Add(30 * time.Second)
	for {
		_, err := mk(t, second, `{"persistent":true}`)
		if err == nil {
			break
		}
		if !strings.Contains(err.Error(), "persistent place is in use") || time.Now().After(deadline) {
			t.Fatalf("the second session's make: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if made, returned, abandoned := m.recorded(); len(made) != 2 || len(returned) != 0 || len(abandoned) != 0 {
		t.Errorf("made %v, returned %v, abandoned %v; want two makes and nothing returned", made, returned, abandoned)
	}
}

func TestRWIsRefusedUnlessAllowed(t *testing.T) {
	const want = "Allow.RW"
	refused := newFakeMaker(t)
	if _, err := mk(t, client(t, newBox(t, testOptions(refused))), `{"mode":"rw"}`); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("rw not allowed gave %v; want an error naming %s", err, want)
	}
	if made, _, _ := refused.recorded(); len(made) != 0 {
		t.Errorf("the maker made %v for a refused make", made)
	}
	m := newFakeMaker(t)
	o := testOptions(m)
	o.Allow.RW = true
	if _, err := mk(t, client(t, newBox(t, o)), `{"mode":"rw"}`); err != nil {
		t.Fatalf("rw allowed: %v", err)
	}
	if got := m.reqsMode(); got != workspace.ModeRW {
		t.Errorf("the maker was asked for mode %q; want rw", got)
	}
}

func TestPersistentIsRefusedUnlessAllowed(t *testing.T) {
	const want = "Allow.Persistent"
	m := newFakeMaker(t)
	if _, err := mk(t, client(t, newBox(t, testOptions(m))), `{"persistent":true}`); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("persistent not allowed gave %v; want an error naming %s", err, want)
	}
	if made, _, _ := m.recorded(); len(made) != 0 {
		t.Errorf("the maker made %v for a refused make", made)
	}
}

func TestAGroupIsRefusedUnlessAllowedAndNamed(t *testing.T) {
	for _, tc := range []struct{ name, args, want string }{
		{"off", `{"group":"site","member":"web"}`, "Allow.Groups"},
		{"no member", `{"group":"site"}`, "given together"},
		{"no group", `{"member":"web"}`, "given together"},
		{"a bad name", `{"group":"a.b","member":"web"}`, "not a group name"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newFakeMaker(t)
			o := testOptions(m)
			o.Allow.Groups = tc.name != "off"
			if _, err := mk(t, client(t, newBox(t, o)), tc.args); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("make %s gave %v; want an error naming %s", tc.args, err, tc.want)
			}
			if made, _, _ := m.recorded(); len(made) != 0 {
				t.Errorf("the maker made %v for a refused make", made)
			}
		})
	}
}

func TestAGroupReachesTheMaker(t *testing.T) {
	m := newFakeMaker(t)
	o := testOptions(m)
	o.Allow.Groups = true
	srv := newBox(t, o)
	if _, err := mk(t, client(t, srv), `{"group":"site","member":"web"}`); err != nil {
		t.Fatal(err)
	}
	if _, err := mk(t, client(t, srv), `{}`); err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.reqs) != 2 || m.reqs[0].Group == nil || *m.reqs[0].Group != (workspace.PlaceGroup{Name: "site", Member: "web"}) || m.reqs[1].Group != nil {
		t.Errorf("the maker was asked %+v; want the first in the group and the second in none", m.reqs)
	}
}

func TestASecondSessionIsRefusedTheHold(t *testing.T) {
	m := newFakeMaker(t)
	o := testOptions(m)
	o.Allow.Persistent = true
	o.Persistent = func(context.Context, string) (workspace.Made, bool, error) { return workspace.Made{}, false, nil }
	srv := newBox(t, o)
	first, second := client(t, srv), client(t, srv)
	if _, err := mk(t, first, `{"persistent":true}`); err != nil {
		t.Fatalf("the first session's make: %v", err)
	}
	_, err := mk(t, second, `{"persistent":true}`)
	const want = "this server's persistent place is in use"
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("the second session's make gave %v; want an error containing %q", err, want)
	}
}

// descriptionOf is the description of the tool name in r's listing.
func descriptionOf(t *testing.T, r *connect.Remote, name string) string {
	t.Helper()
	list, err := r.Tools(bounded(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, tl := range list {
		if tl.Name() != name {
			continue
		}
		b, err := json.Marshal(tl.Definition)
		if err != nil {
			t.Fatal(err)
		}
		var d struct {
			Description string `json:"description"`
		}
		if err := json.Unmarshal(b, &d); err != nil {
			t.Fatal(err)
		}
		return d.Description
	}
	t.Fatalf("the listing has no %s tool", name)
	return ""
}

// TestAMakeAtANonDefaultReadLimit: a box whose read limit is not the default
// makes its place, and the relayed read tool's description is the one the
// place's offering serves at that limit.
func TestAMakeAtANonDefaultReadLimit(t *testing.T) {
	const limit = 1 << 15
	m := newFakeMakerAt(t, limit)
	o := testOptions(m)
	o.MaxReadBytes = limit
	r := client(t, newBox(t, o))
	if _, err := mk(t, r, `{}`); err != nil {
		t.Fatalf("make at read limit %d: %v", limit, err)
	}
	got := descriptionOf(t, r, "read")

	// The place's offering, dialed as the box dials it, at the same limit.
	tr, err := m.dial(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	inner, err := connect.Connect(bounded(t), tr, connect.ConnectOptions{Name: "box", Version: "test", MaxReadBytes: limit, Sets: askHarness})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { inner.Close() })
	want := descriptionOf(t, inner, "read")

	const at = "Only the first 32 KiB of a file"
	if !strings.Contains(want, at) {
		t.Fatalf("the place's read description does not name the limit %q: %q", at, want)
	}
	if got != want {
		t.Errorf("the box's read description is not the place's:\n got %q\nwant %q", got, want)
	}
}

func TestAListingThatDiffersAbandonsThePlace(t *testing.T) {
	m := newFakeMaker(t)
	o := testOptions(m)
	o.Sets = []toolset.Builder{oneTool}
	srv := newBox(t, o)
	r := client(t, srv)
	if _, err := mk(t, r, `{}`); err == nil {
		t.Fatal("make over a place serving other sets succeeded")
	}
	made, returned, abandoned := m.recorded()
	if len(made) != 1 || len(abandoned) != 1 || abandoned[0] != made[0] || len(returned) != 0 {
		t.Errorf("made %v, returned %v, abandoned %v; want the place made and abandoned", made, returned, abandoned)
	}
	if _, err := r.Call(bounded(t), call("only", `{}`)); err == nil || !strings.Contains(err.Error(), "no place") {
		t.Errorf("a relayed call after a failed make gave %v; want no place", err)
	}
}
