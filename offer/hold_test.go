package offer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agenttool"
	"github.com/ChristopherDavenport/agenttool/mcpclient"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/handshake"
	"github.com/ChristopherDavenport/workspace-mcp/toolset"
)

// These tests reach the server over pipes a test can cut, with mcpclient as a
// harness uses it, and read the server's holds to know when it has seen what
// was done. The bounds are tested against a clock the test moves.

// testClock is the time, moved ahead by what the test says.
type testClock struct{ ahead atomic.Int64 }

func (c *testClock) now() time.Time          { return time.Now().Add(time.Duration(c.ahead.Load())) }
func (c *testClock) advance(d time.Duration) { c.ahead.Add(int64(d)) }

// clocked is a server of holds bounded by o, read against a clock of the
// test's. pass moves the clock and has the server look at its holds.
func clocked(t *testing.T, o HoldOptions) (srv *Server, dir string, pass func(time.Duration)) {
	t.Helper()
	clock := &testClock{}
	o.now = clock.now
	srv, dir = holdServer(t, &o)
	return srv, dir, func(d time.Duration) {
		clock.advance(d)
		srv.expireHolds()
	}
}

// ask asks for the hold id.
func ask(id string) handshake.Asked {
	return handshake.Asked{Hold: &handshake.AskedHold{ID: id}}
}

// by asks for the hold id as the client does on its first connection.
func by(id, client string) handshake.Asked {
	return handshake.Asked{Hold: &handshake.AskedHold{ID: id, Client: client}}
}

// again asks for the hold id as a client that joins it again.
func again(id, client string) handshake.Asked {
	return handshake.Asked{Hold: &handshake.AskedHold{ID: id, Client: client, Again: true}}
}

// reason is the reason of a refusal about a hold, "" for another error.
func reason(err error) string {
	var j *jsonrpc.Error
	var r handshake.Refusal
	if !errors.As(err, &j) || json.Unmarshal(j.Data, &r) != nil {
		return ""
	}
	return r.Reason
}

// holdServer is a server of the standard tools and sets that offers holds
// bounded by o (nil for none), and the directory it serves.
func holdServer(t *testing.T, o *HoldOptions, sets ...toolset.Builder) (*Server, string) {
	t.Helper()
	env := toolEnv(t)
	srv, err := NewServer(ServeOptions{Name: "workspace-mcp", Version: "test", Holds: o}, env,
		append([]toolset.Builder{toolset.Standard()}, sets...)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := srv.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	return srv, env.Workspace.Descriptor().Root
}

// link is the server's end of a connection. Stalled, it takes no more writes,
// as a dead link whose buffer is full, until it is closed. Deaf, it brings
// nothing more of the client's.
type link struct {
	net.Conn
	deaf    atomic.Bool
	stalled atomic.Bool
	once    sync.Once
	closed  chan struct{}
}

func (l *link) Read(b []byte) (int, error) {
	for {
		n, err := l.Conn.Read(b)
		if err != nil || !l.deaf.Load() {
			return n, err
		}
	}
}

func (l *link) Write(b []byte) (int, error) {
	if l.stalled.Load() {
		<-l.closed
		return 0, io.ErrClosedPipe
	}
	return l.Conn.Write(b)
}

func (l *link) Close() error {
	l.once.Do(func() { close(l.closed) })
	return l.Conn.Close()
}

// heldClient is one connection to a server.
type heldClient struct {
	t      *testing.T
	srv    *Server
	c      *mcpclient.Remote
	off    handshake.Offering
	ss     *sdk.ServerSession
	link   *link
	client net.Conn
}

// dialAsking connects to srv asking asked, as a client that takes tasks or not.
func dialAsking(t *testing.T, srv *Server, asked handshake.Asked, tasks bool) (*heldClient, error) {
	t.Helper()
	server, client := net.Pipe()
	l := &link{Conn: server, closed: make(chan struct{})}
	t.Cleanup(func() { l.Close(); client.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), runWait)
	defer cancel()
	ss, err := srv.Connect(context.Background(), &sdk.IOTransport{Reader: l, Writer: l}, nil)
	if err != nil {
		return nil, err
	}
	opts := []mcpclient.Option{
		mcpclient.WithElicitation(),
		mcpclient.WithClientOptions(sdk.ClientOptions{Capabilities: &sdk.ClientCapabilities{Experimental: handshake.WithAsked(nil, asked)}}),
		mcpclient.WithNotificationGrace(0),
		mcpclient.WithClientSetup(func(c *sdk.Client) error {
			return sdk.AddSendingCustomMethod[*holdEndParams, *holdEnded](c, handshake.HoldEndMethod)
		}),
	}
	if tasks {
		opts = append(opts, mcpclient.WithTasks())
	}
	c, err := mcpclient.Connect(ctx, &sdk.IOTransport{Reader: client, Writer: client}, opts...)
	if err != nil {
		return nil, err
	}
	// Before the pipes' own cleanup, which was registered first and runs last.
	t.Cleanup(func() { l.Close(); client.Close(); c.Close() })
	off, err := handshake.OfferingFrom(c.Session().InitializeResult().Capabilities.Experimental)
	if err != nil {
		return nil, err
	}
	return &heldClient{t: t, srv: srv, c: c, off: off, ss: ss, link: l, client: client}, nil
}

// dial connects, asking for the hold id ("" for none), taking tasks.
func dial(t *testing.T, srv *Server, id string) *heldClient {
	t.Helper()
	var asked handshake.Asked
	if id != "" {
		asked = ask(id)
	}
	c, err := dialAsking(t, srv, asked, true)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// dialFound is dial for a hold, which is to be found or new as found says.
func dialFound(t *testing.T, srv *Server, id string, found bool) *heldClient {
	t.Helper()
	c := dial(t, srv, id)
	if c.off.Hold == nil || c.off.Hold.ID != id || c.off.Hold.Found != found {
		t.Fatalf("joining %q: the offering's hold is %+v, want found %v", id, c.off.Hold, found)
	}
	return c
}

// drop cuts the connection, with no word from the client, and waits until the
// server has seen it.
func (c *heldClient) drop() {
	c.t.Helper()
	c.link.Close()
	c.client.Close()
	done := make(chan struct{})
	go func() { c.ss.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(runWait):
		c.t.Fatal("the server's session did not end")
	}
	eventually(c.t, "the server lets the connection go", func() bool {
		c.srv.mu.Lock()
		defer c.srv.mu.Unlock()
		if _, ok := c.srv.sessions[c.ss]; ok {
			return false
		}
		for _, h := range c.srv.holds {
			if h.att != nil && h.att.ss == c.ss {
				return false
			}
		}
		return true
	})
	c.c.Close()
}

func (c *heldClient) tool(name string) agenttool.Tool {
	c.t.Helper()
	for _, tl := range c.c.Tools() {
		if tl.Name() == name {
			return tl
		}
	}
	c.t.Fatalf("no tool %q", name)
	return nil
}

// call calls a tool as a harness that takes tasks.
func (c *heldClient) call(name string, args any) (agenttool.Result, error) {
	c.t.Helper()
	return c.prepared(name, args)()
}

// prepared is a call ready to be made: what can fail the test is done here, so
// that the call itself may run on another goroutine.
func (c *heldClient) prepared(name string, args any) func() (agenttool.Result, error) {
	c.t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		c.t.Fatal(err)
	}
	tool := c.tool(name)
	return func() (agenttool.Result, error) {
		ctx, cancel := context.WithTimeout(context.Background(), runWait)
		defer cancel()
		ctx = agenttool.ContextWithTasks(ctx, &agenttool.LocalTasks{})
		return tool.Execute(ctx, agenttool.Call{ID: "call", Args: raw})
	}
}

// foreground starts a foreground command that writes its process id to fg.pid
// in dir and sleeps, and returns the id and where the call's error comes.
func (c *heldClient) foreground(dir string) (int, <-chan error) {
	c.t.Helper()
	call := c.prepared("bash", map[string]string{"command": "echo $$ > fg.pid; exec sleep 60"})
	called := make(chan error, 1)
	go func() {
		_, err := call()
		called <- err
	}()
	return pidWritten(c.t, filepath.Join(dir, "fg.pid")), called
}

// start is a command started in the background that comes back as a task. It
// writes its process id to the file name.pid, and ends when name.go is there.
func (c *heldClient) start(dir, name string) (agenttool.Task, int) {
	c.t.Helper()
	command := fmt.Sprintf("echo $$ > %[1]s.pid; while [ ! -e %[1]s.go ]; do sleep 0.05; done; echo %[1]s-ended", name)
	res, err := c.call("background", map[string]string{"action": "start", "command": command})
	if err != nil {
		c.t.Fatal(err)
	}
	if res.Task == nil {
		c.t.Fatalf("no task: %q", res.Output.Text)
	}
	return res.Task, pidWritten(c.t, filepath.Join(dir, name+".pid"))
}

// resume finds the task again, as a harness does on resume.
func (c *heldClient) resume(task agenttool.Task) (agenttool.Task, error) {
	c.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), runWait)
	defer cancel()
	return agenttool.ResumeTaskOf(ctx, c.tool("background"), agenttool.Background{
		Phase: agenttool.BackgroundStarted, Kind: agenttool.BackgroundKindTask, ID: task.ID(), Ref: agenttool.TaskRefOf(task),
	})
}

// found is resume of a task that is to be there, under its own id.
func (c *heldClient) found(task agenttool.Task) agenttool.Task {
	c.t.Helper()
	got, err := c.resume(task)
	if err != nil {
		c.t.Fatalf("the task %s was not found: %v", task.ID(), err)
	}
	if got.ID() != task.ID() {
		c.t.Fatalf("found under %s, not its own id %s", got.ID(), task.ID())
	}
	return got
}

// lost is resume of a task that is not to be there.
func (c *heldClient) lost(task agenttool.Task) {
	c.t.Helper()
	if _, err := c.resume(task); !errors.Is(err, agenttool.ErrTaskLost) {
		c.t.Fatalf("the task %s: %v, want it lost", task.ID(), err)
	}
}

// end ends the hold id.
func (c *heldClient) end(id string) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), runWait)
	defer cancel()
	res, err := sdk.CallCustomMethod[*holdEndParams, *holdEnded](ctx, c.c.Session(), handshake.HoldEndMethod, &holdEndParams{Hold: id})
	if err != nil {
		return false, err
	}
	return res.Ended, nil
}

// ends waits for a task's end and returns its state.
func ends(t *testing.T, task agenttool.Task) agenttool.TaskState {
	t.Helper()
	select {
	case <-task.Done():
	case <-time.After(runWait):
		t.Fatal("the task did not end")
	}
	st, err := task.State(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// completed is ends of a task whose result is to hold want.
func completed(t *testing.T, task agenttool.Task, want string) {
	t.Helper()
	st := ends(t, task)
	if st.Status != agenttool.TaskCompleted || st.Result == nil || !strings.Contains(st.Result.Output.Text, want) {
		t.Fatalf("the task ended %s (%v) %+v, want completed with %q", st.Status, st.Err, st.Result, want)
	}
}

func eventually(t *testing.T, what string, is func() bool) {
	t.Helper()
	deadline := time.Now().Add(runWait)
	for !is() {
		if time.Now().After(deadline) {
			t.Fatalf("not within %v: %s", runWait, what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func touch(t *testing.T, dir, name string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), nil, 0o644); err != nil {
		t.Fatal(err)
	}
}

func alive(pid int) bool { return syscall.Kill(pid, 0) == nil }

func heldBy(srv *Server, id string) *hold {
	srv.mu.Lock()
	defer srv.mu.Unlock()
	return srv.holds[id]
}

// taskEnded waits until the task of the hold id has ended in the server.
func taskEnded(t *testing.T, srv *Server, id string, task agenttool.Task) {
	t.Helper()
	held := heldBy(srv, id).task(task.ID())
	if held == nil {
		t.Fatalf("the hold %q has no task %s", id, task.ID())
	}
	ends(t, held)
}

var longHolds = HoldOptions{Idle: time.Hour, Working: 2 * time.Hour}

// A background command runs on when the connection that started it is cut. A
// later connection with the same hold finds its task running, under its own
// id, and gets its result.
func TestAHeldCommandRunsOnAndItsTaskIsFoundAgain(t *testing.T) {
	t.Parallel()
	srv, dir := holdServer(t, &longHolds)
	a := dialFound(t, srv, "h", false)
	if h := a.off.Hold; h.IdleMs != time.Hour.Milliseconds() || h.WorkingMs != (2*time.Hour).Milliseconds() {
		t.Errorf("the offering's bounds: %+v", h)
	}
	task, pid := a.start(dir, "one")
	a.drop()
	// What the client that lost its connection makes of its handle: the task
	// may go on at its owner.
	if st := ends(t, task); !errors.Is(st.Err, agenttool.ErrTaskDetached) || st.Status.Terminal() {
		t.Errorf("the old handle: %s, %v; want detached", st.Status, st.Err)
	}
	if !alive(pid) {
		t.Fatal("the command ended with the connection")
	}

	b := dialFound(t, srv, "h", true)
	again := b.found(task)
	if st, err := again.State(context.Background()); err != nil || st.Status != agenttool.TaskWorking {
		t.Fatalf("found %+v %v, want working", st.Status, err)
	}
	// And again by the connection after that one.
	b.drop()
	if !alive(pid) {
		t.Fatal("the command ended with the second connection")
	}
	c := dialFound(t, srv, "h", true)
	again = c.found(task)
	touch(t, dir, "one.go")
	completed(t, again, "one-ended")
}

// A command that ends while nobody is connected has its result kept.
func TestAHeldCommandEndingWhileNobodyIsConnected(t *testing.T) {
	t.Parallel()
	srv, dir := holdServer(t, &longHolds)
	a := dial(t, srv, "h")
	task, pid := a.start(dir, "one")
	a.drop()
	touch(t, dir, "one.go")
	taskEnded(t, srv, "h", task)
	if !processEnded(pid) {
		t.Error("the command still runs")
	}
	completed(t, dialFound(t, srv, "h", true).found(task), "one-ended")
}

// A foreground command is ended as its connection drops, so that nothing runs
// unseen, and the hold and its background work stay.
func TestAForegroundCommandEndsWithItsConnectionAndTheHoldStays(t *testing.T) {
	t.Parallel()
	srv, dir := holdServer(t, &longHolds)
	a := dial(t, srv, "h")
	task, bg := a.start(dir, "one")
	fg, called := a.foreground(dir)
	a.drop()
	if !processEnded(fg) {
		t.Error("the foreground command runs on")
	}
	select {
	case err := <-called:
		if err == nil {
			t.Error("the cut call succeeded")
		}
	case <-time.After(runWait):
		t.Error("the cut call did not return")
	}
	if !alive(bg) {
		t.Error("the background command ended with the connection")
	}
	dialFound(t, srv, "h", true).found(task)
}

// With no hold asked, or none offered, a connection's end ends what its
// session started, as before holds, and a later session finds no task.
func TestWithoutAHoldAConnectionsEndEndsItsWork(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		holds *HoldOptions
		asks  string
	}{
		{"offered, none asked", &longHolds, ""},
		{"asked, none offered", nil, "h"},
		{"neither", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv, dir := holdServer(t, tc.holds)
			a := dial(t, srv, tc.asks)
			if a.off.Hold != nil {
				t.Errorf("the offering says a hold: %+v", a.off.Hold)
			}
			task, pid := a.start(dir, "one")
			a.drop()
			if !processEnded(pid) {
				t.Error("the command outlasted its connection")
			}
			b := dial(t, srv, tc.asks)
			b.lost(task)
			if tc.holds == nil {
				if _, err := b.end("h"); err == nil || !strings.Contains(strings.ToLower(err.Error()), "method") {
					t.Errorf("ending a hold of a server that offers none: %v", err)
				}
			}
		})
	}
}

// A client ends a hold, its own or another's, and with it the work.
func TestAClientEndsAHold(t *testing.T) {
	t.Parallel()
	t.Run("its own", func(t *testing.T) {
		t.Parallel()
		srv, dir := holdServer(t, &longHolds)
		a := dial(t, srv, "h")
		task, pid := a.start(dir, "one")
		fg, called := a.foreground(dir)
		if ended, err := a.end("h"); err != nil || !ended {
			t.Fatalf("end: %v %v", ended, err)
		}
		// Ended before the answer, not some time after.
		if alive(pid) || alive(fg) {
			t.Errorf("still running: background %v, foreground %v", alive(pid), alive(fg))
		}
		select {
		case <-called:
		case <-time.After(runWait):
			t.Error("the foreground call did not return")
		}
		if _, err := a.call("ls", map[string]string{}); err == nil || !strings.Contains(err.Error(), errHoldEnded.Error()) {
			t.Errorf("a call after the end: %v", err)
		}
		if ended, err := a.end("h"); err != nil || ended {
			t.Errorf("ending it again: %v %v", ended, err)
		}
		a.drop()
		dialFound(t, srv, "h", false).lost(task)
	})
	t.Run("another connection's", func(t *testing.T) {
		t.Parallel()
		srv, dir := holdServer(t, &longHolds)
		a := dial(t, srv, "h")
		_, pid := a.start(dir, "one")
		b := dial(t, srv, "")
		if ended, err := b.end("h"); err != nil || !ended {
			t.Fatalf("end: %v %v", ended, err)
		}
		if alive(pid) {
			t.Error("the command runs on")
		}
		closed := make(chan struct{})
		go func() { a.ss.Wait(); close(closed) }()
		select {
		case <-closed:
		case <-time.After(runWait):
			t.Error("the session whose hold was ended is not closed")
		}
		if ended, err := b.end("nothing"); err != nil || ended {
			t.Errorf("ending a hold there is none of: %v %v", ended, err)
		}
	})
}

// ls is a call that says whether the connection still has its hold.
func (c *heldClient) ls() error {
	c.t.Helper()
	_, err := c.call("ls", map[string]string{})
	return err
}

// A hold with no connection and nothing to keep is kept for Idle.
func TestAnIdleHoldEndsAfterIdle(t *testing.T) {
	t.Parallel()
	srv, _, pass := clocked(t, longHolds)
	a := dial(t, srv, "h")
	pass(100 * time.Hour)
	if heldBy(srv, "h") == nil {
		t.Fatal("a hold with a connection ended")
	}
	a.drop()
	pass(59 * time.Minute)
	if heldBy(srv, "h") == nil {
		t.Fatal("ended before Idle")
	}
	pass(2 * time.Minute)
	if heldBy(srv, "h") != nil {
		t.Fatal("kept after Idle")
	}
	dialFound(t, srv, "h", false)
}

// A build that ends in the night, with nobody connected, is there in the
// morning: its result is kept for Working from its end. Once a connection has
// had the hold since, it is kept for Idle after that one leaves.
func TestABuildThatEndsInTheNightIsThereInTheMorning(t *testing.T) {
	t.Parallel()
	srv, dir, pass := clocked(t, HoldOptions{Idle: time.Hour, Working: 24 * time.Hour})
	a := dial(t, srv, "h")
	build, _ := a.start(dir, "build")
	a.drop()
	pass(9 * time.Hour) // still building
	touch(t, dir, "build.go")
	taskEnded(t, srv, "h", build)
	eventually(t, "the process is seen to have ended", func() bool { return len(heldBy(srv, "h").procs.Running()) == 0 })
	pass(0) // the end is seen
	pass(23 * time.Hour)
	if heldBy(srv, "h") == nil || heldBy(srv, "h").task(build.ID()) == nil {
		t.Fatal("forgotten before Working had passed since it ended")
	}
	morning := dialFound(t, srv, "h", true)
	completed(t, morning.found(build), "build-ended")
	morning.drop()
	pass(59 * time.Minute)
	if heldBy(srv, "h") == nil {
		t.Fatal("ended before Idle had passed since a connection that came after it left")
	}
	pass(2 * time.Minute)
	if heldBy(srv, "h") != nil {
		t.Fatal("kept after Idle")
	}
}

// A result nobody comes for is kept for Working from its end, and under
// no bound on running work for the default of Working.
func TestAResultNobodyComesForIsNotKeptForEver(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		working, keeps time.Duration
	}{
		"bounded":  {48 * time.Hour, 48 * time.Hour},
		"no bound": {-1, defaultHoldWorking},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			srv, dir, pass := clocked(t, HoldOptions{Idle: time.Hour, Working: tc.working})
			a := dial(t, srv, "h")
			if want := max(tc.working, 0).Milliseconds(); a.off.Hold.WorkingMs != want {
				t.Errorf("working is said as %d ms, want %d", a.off.Hold.WorkingMs, want)
			}
			task, pid := a.start(dir, "one")
			a.drop()
			if tc.working < 0 {
				pass(1000 * time.Hour)
				if heldBy(srv, "h") == nil || !alive(pid) {
					t.Fatal("ended while work ran, with no bound")
				}
			}
			touch(t, dir, "one.go")
			taskEnded(t, srv, "h", task)
			eventually(t, "the process is seen to have ended", func() bool { return len(heldBy(srv, "h").procs.Running()) == 0 })
			pass(0)
			pass(tc.keeps - time.Minute)
			if heldBy(srv, "h") == nil {
				t.Fatal("forgotten early")
			}
			pass(2 * time.Minute)
			if heldBy(srv, "h") != nil {
				t.Fatal("kept after its time")
			}
		})
	}
}

// A result that ended while a connection had the hold is kept for Idle after
// that connection leaves, and no longer, though the hold stays for other work.
func TestAResultAConnectionWasThereForIsForgottenIdleAfterItLeaves(t *testing.T) {
	t.Parallel()
	srv, dir, pass := clocked(t, HoldOptions{Idle: time.Hour, Working: -1})
	a := dial(t, srv, "h")
	done, _ := a.start(dir, "done")
	a.start(dir, "runs")
	touch(t, dir, "done.go")
	completed(t, done, "done-ended")
	taskEnded(t, srv, "h", done)
	pass(0) // the end is seen
	a.drop()
	pass(59 * time.Minute)
	if heldBy(srv, "h").task(done.ID()) == nil {
		t.Fatal("forgotten before Idle")
	}
	pass(2 * time.Minute)
	if h := heldBy(srv, "h"); h == nil || h.task(done.ID()) != nil {
		t.Fatalf("want the hold, without the task: %v", h)
	}
}

// A result is seen only by a connection that sends a request after it ended:
// one that is merely still there, as a sleeping laptop's that nothing has found
// dead, leaves it kept as with nobody there.
func TestAResultIsSeenOnlyByARequestAfterItEnded(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ silent, pings, seen bool }{
		"silent since": {silent: true},
		"pinged since": {pings: true},
		"asked since":  {seen: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			srv, dir, pass := clocked(t, HoldOptions{Idle: time.Hour, Working: 24 * time.Hour})
			// Set, only pings reach the server's holds: the client polls its
			// tasks, which is to look at them.
			var onlyPings atomic.Bool
			srv.AddReceivingMiddleware(func(next sdk.MethodHandler) sdk.MethodHandler {
				return func(ctx context.Context, method string, req sdk.Request) (sdk.Result, error) {
					if onlyPings.Load() && method != "ping" {
						return nil, errors.New("not now")
					}
					return next(ctx, method, req)
				}
			})
			a := dial(t, srv, "h")
			night, _ := a.start(dir, "night")
			a.start(dir, "runs")
			// Nothing more of the client's comes: it is as gone, and the server
			// has not seen its link end.
			a.link.deaf.Store(tc.silent)
			onlyPings.Store(tc.pings)
			touch(t, dir, "night.go")
			taskEnded(t, srv, "h", night)
			pass(9 * time.Hour) // looked at, with the connection still there
			if tc.pings {
				if err := a.c.Session().Ping(context.Background(), nil); err != nil {
					t.Fatal(err)
				}
			}
			if tc.seen {
				if _, err := a.call("ls", map[string]string{}); err != nil {
					t.Fatal(err)
				}
			}
			a.drop()
			pass(2 * time.Hour)
			if kept := heldBy(srv, "h").task(night.ID()) != nil; kept == tc.seen {
				t.Errorf("kept is %v, Idle after the connection left", kept)
			}
		})
	}
}

// A refusal names no hold, whose id may hold a session's.
func TestARefusalNamesNoHold(t *testing.T) {
	t.Parallel()
	srv, _ := holdServer(t, &HoldOptions{})
	const id = "session-1234/a"
	first, err := dialAsking(t, srv, by(id, "first"), true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dialAsking(t, srv, by(id, "second"), true); err != nil {
		t.Fatal(err)
	}
	_, taken := dialAsking(t, srv, again(id, "first"), true)
	_, terms := dialAsking(t, srv, by(id, "third"), false)
	_, lost := first.call("ls", map[string]string{})
	for name, err := range map[string]error{"joined again": taken, "other terms": terms, "a call of the taken session": lost} {
		if err == nil || strings.Contains(err.Error(), id) || strings.Contains(err.Error(), "session-1234") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A connection that stays keeps no result beyond Working from its end: one
// that ended with nobody there, which the connection came for, and one it saw
// end.
func TestAConnectionThatStaysKeepsNoResultForEver(t *testing.T) {
	t.Parallel()
	srv, dir, pass := clocked(t, HoldOptions{Idle: time.Hour, Working: 24 * time.Hour})
	a := dial(t, srv, "h")
	night, _ := a.start(dir, "night")
	a.drop()
	touch(t, dir, "night.go")
	taskEnded(t, srv, "h", night)
	pass(0)
	b := dialFound(t, srv, "h", true)
	day, _ := b.start(dir, "day")
	touch(t, dir, "day.go")
	completed(t, day, "day-ended")
	taskEnded(t, srv, "h", day)
	pass(0) // the end is seen
	pass(23 * time.Hour)
	for _, task := range []agenttool.Task{night, day} {
		if heldBy(srv, "h").task(task.ID()) == nil {
			t.Fatal("forgotten under the connection before Working")
		}
	}
	pass(2 * time.Hour)
	for _, task := range []agenttool.Task{night, day} {
		if heldBy(srv, "h").task(task.ID()) != nil {
			t.Error("kept after Working by a connection that stays")
		}
	}
}

// A background process with no task, which a client that takes none starts,
// that ends after the connection left ended with nobody there.
func TestAProcessThatEndsWithNobodyThereKeepsTheHoldForWorking(t *testing.T) {
	t.Parallel()
	srv, dir, pass := clocked(t, HoldOptions{Idle: time.Hour, Working: 24 * time.Hour})
	a, err := dialAsking(t, srv, ask("h"), false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.call("background", map[string]string{"action": "start", "command": "echo $$ > one.pid; while [ ! -e one.go ]; do sleep 0.05; done"}); err != nil {
		t.Fatal(err)
	}
	pidWritten(t, filepath.Join(dir, "one.pid"))
	a.drop()
	pass(9 * time.Hour)
	touch(t, dir, "one.go")
	eventually(t, "the process is seen to have ended", func() bool { return len(heldBy(srv, "h").procs.Running()) == 0 })
	pass(0)
	pass(23 * time.Hour)
	if heldBy(srv, "h") == nil {
		t.Fatal("ended before Working had passed since the process ended")
	}
	pass(2 * time.Hour)
	if heldBy(srv, "h") != nil {
		t.Fatal("kept after its time")
	}
}

// Work left running is ended once Working has passed since the last connection
// left.
func TestWorkLeftRunningEndsAfterWorking(t *testing.T) {
	t.Parallel()
	srv, dir, pass := clocked(t, longHolds)
	a := dial(t, srv, "h")
	task, pid := a.start(dir, "one")
	a.drop()
	pass(119 * time.Minute)
	if heldBy(srv, "h") == nil || !alive(pid) || !srv.HoldsRunning() {
		t.Fatal("ended before Working")
	}
	pass(2 * time.Minute)
	if heldBy(srv, "h") != nil {
		t.Fatal("kept after Working")
	}
	if !processEnded(pid) {
		t.Error("the command runs on")
	}
	if srv.HoldsRunning() {
		t.Error("work is said to run")
	}
	dialFound(t, srv, "h", false).lost(task)
}

// The server ends holds by itself.
func TestTheServerEndsAHoldOnceItsTimeHasPassed(t *testing.T) {
	t.Parallel()
	srv, dir := holdServer(t, &HoldOptions{Idle: 20 * time.Millisecond, Working: 200 * time.Millisecond})
	a := dial(t, srv, "h")
	_, pid := a.start(dir, "one")
	a.drop()
	eventually(t, "the hold ends", func() bool { return heldBy(srv, "h") == nil })
	if !processEnded(pid) {
		t.Error("the command runs on")
	}
	dial(t, srv, "idle").drop()
	eventually(t, "the idle hold ends", func() bool { return heldBy(srv, "idle") == nil })
}

// Beyond Max a new hold takes the place of the one left longest ago that has no
// connection and no running work, and is refused when there is none.
func TestNoMoreHoldsThanMax(t *testing.T) {
	t.Parallel()
	srv, dir := holdServer(t, &HoldOptions{Max: 3})
	working := dial(t, srv, "working")
	_, pid := working.start(dir, "one")
	working.drop()
	dial(t, srv, "older").drop()
	dial(t, srv, "newer").drop()
	there := func(want ...string) {
		t.Helper()
		srv.mu.Lock()
		got := slices.Sorted(maps.Keys(srv.holds))
		srv.mu.Unlock()
		if !slices.Equal(got, want) {
			t.Fatalf("the holds are %v, want %v", got, want)
		}
	}
	dialFound(t, srv, "x", false)
	there("newer", "working", "x")
	dialFound(t, srv, "y", false)
	there("working", "x", "y")
	if _, err := dialAsking(t, srv, ask("z"), true); reason(err) != handshake.HoldCap {
		t.Fatalf("with every hold connected or working: %v, want %s", err, handshake.HoldCap)
	}
	there("working", "x", "y")
	if !alive(pid) {
		t.Fatal("the work of a hold was ended for another")
	}
	// One there is is joined as before, and no hold asked is not counted.
	dialFound(t, srv, "x", true)
	dial(t, srv, "")
	if ended, err := dial(t, srv, "").end("working"); err != nil || !ended {
		t.Fatalf("ending working: %v %v", ended, err)
	}
	dialFound(t, srv, "z", false)
}

func TestHoldBounds(t *testing.T) {
	d := HoldOptions{Idle: defaultHoldIdle, Working: defaultHoldWorking, Max: defaultMaxHolds}
	with := func(idle, working time.Duration) HoldOptions {
		return HoldOptions{Idle: idle, Working: working, Max: defaultMaxHolds}
	}
	for _, tc := range []struct {
		in, want HoldOptions
		bad      bool
	}{
		{in: HoldOptions{}, want: d},
		{in: HoldOptions{Idle: 48 * time.Hour}, want: with(48*time.Hour, 48*time.Hour)},
		{in: HoldOptions{Working: -1}, want: with(defaultHoldIdle, 0)},
		{in: HoldOptions{Idle: time.Minute, Working: time.Minute}, want: with(time.Minute, time.Minute)},
		{in: HoldOptions{Max: 3}, want: HoldOptions{Idle: defaultHoldIdle, Working: defaultHoldWorking, Max: 3}},
		{in: HoldOptions{Idle: -1}, bad: true},
		{in: HoldOptions{Idle: time.Hour, Working: time.Minute}, bad: true},
		{in: HoldOptions{Max: -1}, bad: true},
	} {
		got, err := tc.in.bounds()
		if (err != nil) != tc.bad {
			t.Errorf("%+v: %v, want refused %v", tc.in, err, tc.bad)
		} else if !tc.bad && (got.Idle != tc.want.Idle || got.Working != tc.want.Working || got.Max != tc.want.Max) {
			t.Errorf("%+v: %v %v %d, want %+v", tc.in, got.Idle, got.Working, got.Max, tc.want)
		}
		if tc.bad {
			if _, err := NewServer(ServeOptions{Name: "t", Version: "1", Holds: &tc.in}, toolEnv(t), toolset.Standard()); err == nil {
				t.Errorf("%+v: NewServer took them", tc.in)
			}
		}
	}
}

// A client that joins again is refused once another has joined the hold, and
// the one that has it is left alone: two programs that both join again end with
// one that has it and one that was told.
func TestAClientThatJoinsAgainAfterAnotherIsToldItWasTaken(t *testing.T) {
	t.Parallel()
	srv, dir := holdServer(t, &longHolds)
	first, err := dialAsking(t, srv, by("h", "first"), true)
	if err != nil {
		t.Fatal(err)
	}
	task, pid := first.start(dir, "one")
	// A program that takes the session up from its record does not join again.
	second, err := dialAsking(t, srv, by("h", "second"), true)
	if err != nil {
		t.Fatal(err)
	}
	first.drop()
	if _, err := dialAsking(t, srv, again("h", "first"), true); reason(err) != handshake.HoldTaken {
		t.Fatalf("the first joins again: %v, want %s", err, handshake.HoldTaken)
	}
	if err := second.ls(); err != nil {
		t.Fatalf("the refused join took the hold after all: %v", err)
	}
	// The one that has it joins again, after its own connection is lost, and
	// again after that.
	second.drop()
	third, err := dialAsking(t, srv, again("h", "second"), true)
	if err != nil {
		t.Fatal(err)
	}
	third.drop()
	fourth, err := dialAsking(t, srv, again("h", "second"), true)
	if err != nil {
		t.Fatal(err)
	}
	fourth.found(task)
	if !alive(pid) {
		t.Fatal("the command ended")
	}
	if _, err := dialAsking(t, srv, again("h", ""), true); reason(err) != handshake.HoldTaken {
		t.Errorf("a client that does not say who it is joins again: %v, want %s", err, handshake.HoldTaken)
	}
}

// A hold that ran out and was made again by another is not an earlier client's
// to join again.
func TestAHoldMadeAgainIsNotTakenBackByAnEarlierClient(t *testing.T) {
	t.Parallel()
	srv, _, pass := clocked(t, longHolds)
	a, err := dialAsking(t, srv, by("h", "a"), true)
	if err != nil {
		t.Fatal(err)
	}
	a.drop()
	pass(2 * time.Hour)
	b, err := dialAsking(t, srv, by("h", "b"), true)
	if err != nil || b.off.Hold.Found {
		t.Fatalf("the hold made again: %v", err)
	}
	if _, err := dialAsking(t, srv, again("h", "a"), true); reason(err) != handshake.HoldTaken {
		t.Fatalf("the earlier client: %v, want %s", err, handshake.HoldTaken)
	}
	if err := b.ls(); err != nil {
		t.Fatal(err)
	}
	// With no hold there, one is made and said to be new.
	c, err := dialAsking(t, srv, again("other", "a"), true)
	if err != nil || c.off.Hold.Found {
		t.Fatalf("joining again a hold that is not there: %v", err)
	}
}

// A connection takes a hold over from one still open, which is closed, its
// calls ended, and the background work left.
func TestASecondConnectionTakesAHoldOver(t *testing.T) {
	t.Parallel()
	srv, dir := holdServer(t, &longHolds)
	a := dial(t, srv, "h")
	task, pid := a.start(dir, "one")
	fg, called := a.foreground(dir)

	b := dialFound(t, srv, "h", true)
	if !processEnded(fg) {
		t.Error("the old connection's foreground command runs on")
	}
	select {
	case err := <-called:
		if err == nil {
			t.Error("the old connection's call succeeded")
		}
	case <-time.After(runWait):
		t.Error("the old connection's call did not return")
	}
	closed := make(chan struct{})
	go func() { a.ss.Wait(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(runWait):
		t.Fatal("the old session is not closed")
	}
	if _, err := a.call("ls", map[string]string{}); err == nil {
		t.Error("the old connection still calls")
	}
	if !alive(pid) {
		t.Fatal("the background command ended")
	}
	again := b.found(task)
	touch(t, dir, "one.go")
	completed(t, again, "one-ended")
}

// A link that takes no more writes, a dead one not yet noticed, does not keep
// a new connection from the hold, and the old one's foreground command, whose
// output is stuck in it, is ended all the same.
func TestAHoldIsTakenFromAStalledLink(t *testing.T) {
	t.Parallel()
	srv, dir := holdServer(t, &longHolds)
	a := dial(t, srv, "h")
	task, _ := a.start(dir, "one")
	tool := a.tool("bash")
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), runWait)
		defer cancel()
		_, _ = tool.Execute(ctx, agenttool.Call{ID: "fg", Args: json.RawMessage(`{"command":"echo $$ > fg.pid; while :; do echo tick; sleep 0.02; done"}`),
			OnUpdate: func(agenttool.Result) {}})
	}()
	fg := pidWritten(t, filepath.Join(dir, "fg.pid"))
	a.link.stalled.Store(true)

	start := time.Now()
	b := dialFound(t, srv, "h", true)
	if took := time.Since(start); took >= holdWait {
		t.Errorf("the new session waited %v for the old one", took)
	}
	if !processEnded(fg) {
		t.Error("the old connection's foreground command runs on")
	}
	b.found(task)
	a.link.Close()
}

// A session that asks for other harness sets than the hold was made for, or
// that differs in taking tasks, is refused, and the hold and the connection
// that has it are left as they were. The refusal says none of the hold's
// settings.
func TestAHoldIsNotGivenToASessionThatAsksOtherTerms(t *testing.T) {
	t.Parallel()
	srv, dir := holdServer(t, &longHolds, setOf("acme/harness", true, plain("secretive")))
	made := ask("h")
	made.Sets = []string{"acme/harness"}
	a, err := dialAsking(t, srv, made, true)
	if err != nil {
		t.Fatal(err)
	}
	task, pid := a.start(dir, "one")
	with := func(asked handshake.Asked, sets ...string) handshake.Asked {
		asked.Sets = sets
		return asked
	}
	for _, tc := range []struct {
		name  string
		asked handshake.Asked
		tasks bool
		want  string
	}{
		{"no tasks", made, false, handshake.HoldTerms},
		{"no harness set", ask("h"), true, handshake.HoldTerms},
		{"an id that is none", ask("a\nb"), true, handshake.HoldID},
		{"no id", ask(""), true, handshake.HoldID},
		{"an id too long", ask(strings.Repeat("x", handshake.MaxHoldID+1)), true, handshake.HoldID},
		{"a client too long", with(by("h", strings.Repeat("x", handshake.MaxHoldID+1))), true, handshake.HoldID},
	} {
		_, err := dialAsking(t, srv, tc.asked, tc.tasks)
		if reason(err) != tc.want {
			t.Errorf("%s: %v, want %s", tc.name, err, tc.want)
		}
		if err != nil && strings.Contains(err.Error(), "acme") {
			t.Errorf("%s: the refusal names the hold's set: %v", tc.name, err)
		}
	}
	if !alive(pid) {
		t.Fatal("a refused session ended the work")
	}
	if err := a.ls(); err != nil {
		t.Errorf("the connection that has the hold: %v", err)
	}
	a.found(task)
}

// The read limit is the hold's: a session that asks for another gets it, and
// its offering says so.
func TestAJoiningSessionReadsUpToTheHoldsLimit(t *testing.T) {
	t.Parallel()
	srv, _ := holdServer(t, &longHolds)
	made := ask("h")
	made.MaxReadBytes = 100
	a, err := dialAsking(t, srv, made, true)
	if err != nil {
		t.Fatal(err)
	}
	b := dialFound(t, srv, "h", true)
	if a.off.MaxReadBytes != 100 || b.off.MaxReadBytes != 100 {
		t.Errorf("read limits said: %d then %d, want the hold's 100", a.off.MaxReadBytes, b.off.MaxReadBytes)
	}
}

// Connections that ask for one hold at once leave one hold, which one of them
// has.
func TestManyConnectionsAtOnceLeaveOneWithTheHold(t *testing.T) {
	t.Parallel()
	srv, _ := holdServer(t, &longHolds)
	const n = 8
	clients := make([]*heldClient, n)
	var wg sync.WaitGroup
	for i := range clients {
		wg.Go(func() {
			// One taken over before it was answered fails, which is fine.
			clients[i], _ = dialAsking(t, srv, ask("h"), true)
		})
	}
	wg.Wait()
	has := 0
	for _, c := range clients {
		if c == nil {
			continue
		}
		if _, err := c.call("ls", map[string]string{}); err == nil {
			has++
		}
	}
	if has != 1 {
		t.Errorf("%d connections have the hold, want one", has)
	}
	srv.mu.Lock()
	defer srv.mu.Unlock()
	if len(srv.holds) != 1 {
		t.Errorf("%d holds", len(srv.holds))
	}
}

// A hold the server does not have is new: a task of another hold, or of one
// that was ended, is not found in it, and looking for it ends nothing.
func TestAHoldTheServerDoesNotHaveIsNew(t *testing.T) {
	t.Parallel()
	srv, dir := holdServer(t, &longHolds)
	a := dial(t, srv, "a")
	task, pid := a.start(dir, "one")
	b := dialFound(t, srv, "b", false)
	// The ref goes with the question, and names a process that runs: it is not
	// one to end, since the program that started it still does.
	if agenttool.TaskRefOf(task) == nil {
		t.Fatal("the task has no ref")
	}
	b.lost(task)
	if !alive(pid) {
		t.Fatal("looking for a task ended another hold's process")
	}
	dial(t, srv, "").lost(task)
}

// Close ends every hold, those with a connection and those without, and leaves
// no process.
func TestCloseEndsEveryHold(t *testing.T) {
	t.Parallel()
	srv, dir := holdServer(t, &longHolds)
	gone := dial(t, srv, "gone")
	_, one := gone.start(dir, "one")
	gone.drop()
	here := dial(t, srv, "here")
	_, two := here.start(dir, "two")
	fg, _ := here.foreground(dir)
	if err := srv.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
	for name, pid := range map[string]int{"of the hold left": one, "of the hold connected": two, "in the foreground": fg} {
		if !processEnded(pid) {
			t.Errorf("the command %s runs on", name)
		}
	}
	if _, err := dialAsking(t, srv, ask("h"), true); err == nil {
		t.Error("a closed server took a session")
	}
}

// asking is a tool whose task asks a question and says the answer.
func asking(cancelled chan<- struct{}) toolset.Builder {
	return setOf(acmeSet, false, agenttool.NewFunc("ask", "Asks.", json.RawMessage(`{"type":"object"}`),
		func(ctx context.Context, _ agenttool.Call) (agenttool.Result, error) {
			return agenttool.RunAsTask(ctx, agenttool.Text("asking"), func(ctx context.Context) (agenttool.Result, error) {
				ask, ok := agenttool.ElicitorFrom(ctx)
				if !ok {
					return agenttool.Result{}, errors.New("nobody to ask")
				}
				a, err := ask(ctx, agenttool.Elicitation{Message: "go on?"})
				if err != nil {
					if cancelled != nil {
						cancelled <- struct{}{}
					}
					return agenttool.Result{}, err
				}
				return agenttool.Text("answered " + string(a.Action)), nil
			})
		}))
}

// A question a task waits on when its connection drops is still asked: a later
// connection reads it and answers it, and an end of the hold ends the wait.
func TestAQuestionATaskWaitsOnOutlastsTheConnection(t *testing.T) {
	t.Parallel()
	cancelled := make(chan struct{}, 1)
	srv, _ := holdServer(t, &longHolds, asking(cancelled))
	// ask starts the question and waits until the task waits on it.
	ask := func(c *heldClient) agenttool.Task {
		res, err := c.call("ask", map[string]string{})
		if err != nil || res.Task == nil {
			t.Fatalf("ask: %+v %v", res, err)
		}
		return res.Task
	}
	waits := func(task agenttool.Task) string {
		var key string
		eventually(t, "the task asks", func() bool {
			st, err := task.State(context.Background())
			if err != nil || st.Status != agenttool.TaskInputRequired {
				return false
			}
			for k, q := range st.Questions {
				if q.Message == "go on?" {
					key = k
				}
			}
			return key != ""
		})
		return key
	}
	a := dial(t, srv, "h")
	task := ask(a)
	waits(task)
	a.drop()

	b := dialFound(t, srv, "h", true)
	// The ask tool has no resumer of its own in mcpclient's terms: any tool of
	// the server reads a task of it.
	again := b.found(task)
	key := waits(again)
	ans, ok := again.(agenttool.TaskAnswerer)
	if !ok {
		t.Fatal("the task takes no answer")
	}
	if err := ans.Answer(context.Background(), key, agenttool.Answer{Action: agenttool.ActionDecline}); err != nil {
		t.Fatal(err)
	}
	completed(t, again, "answered decline")

	waits(ask(b))
	b.drop()
	c := dialFound(t, srv, "h", true)
	if ended, err := c.end("h"); err != nil || !ended {
		t.Fatalf("end: %v %v", ended, err)
	}
	select {
	case <-cancelled:
	default:
		t.Error("the question is still waited on after the hold ended")
	}
}

// A client that takes no tasks has its background processes held too: they
// keep the hold as work does, and the next connection lists them.
func TestAHoldKeepsTheProcessesOfAClientThatTakesNoTasks(t *testing.T) {
	t.Parallel()
	srv, dir, pass := clocked(t, HoldOptions{Idle: time.Hour, Working: -1})
	noTasks := func() *heldClient {
		c, err := dialAsking(t, srv, ask("h"), false)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	background := func(c *heldClient, args map[string]any) string {
		raw, err := json.Marshal(args)
		if err != nil {
			t.Fatal(err)
		}
		res, err := c.tool("background").Execute(context.Background(), agenttool.Call{ID: "call", Args: raw})
		if err != nil {
			t.Fatal(err)
		}
		return res.Output.Text
	}
	a := noTasks()
	background(a, map[string]any{"action": "start", "command": "echo $$ > one.pid; exec sleep 60"})
	pid := pidWritten(t, filepath.Join(dir, "one.pid"))
	a.drop()
	pass(1000 * time.Hour)
	if heldBy(srv, "h") == nil || !alive(pid) {
		t.Fatal("a hold with a running process ended as idle")
	}
	b := noTasks()
	if !b.off.Hold.Found {
		t.Fatal("not found")
	}
	if got := background(b, map[string]any{"action": "list"}); !strings.Contains(got, "[1] running") {
		t.Errorf("list: %q", got)
	}
	background(b, map[string]any{"action": "stop", "id": 1})
	if !processEnded(pid) {
		t.Error("stop did not end it")
	}
}
