package connect

// The executor's processes: a process that lives longer than one call,
// with pipes to it, started in the executor's workspace for the session
// at the other end of its pipe, so that an MCP stdio server the user
// configured runs where the tools act and not on the session's machine.
//
// The methods and their semantics are agentworkspace's mcpworkspace
// (the agentworkspace/process.* methods, package wire): custom JSON-RPC
// methods, not tools, since a tool would be offered to the model of any
// harness connected to the server, and this is arbitrary execution.
// The executor answers them for its workspace on each session's server
// (mcpworkspace.Processes, serve.go); the session (Remote.Start, and
// Remote.Exec for the harness's own git commands) is the only caller, and
// what it starts is what the user's configuration,
// flags and /mcp add name; the executor holds no list of its own and
// reads no config. What is here is the connection: the offering
// that says the executor starts processes, and the redial, under which
// a process lives on the connection it was started over alone.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"sync"
	"time"

	workspace "github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/mcpworkspace"
)

// Start starts cmd in the executor's workspace and returns at once:
// workspace.Starter's Start, over the connection (mcpworkspace.Start).
// The process's standard input and output are requests to the
// executor, a write at a time and a read at a time; its standard error,
// when cmd.Stream is set, is read in the background and written to
// cmd.Stream as it arrives. It ends with Close, the end of ctx,
// cmd.Timeout, the connection's close or the executor's. It is started
// over the current connection, a new one if that was lost, and lives on
// that one alone: when it is lost, the executor ends the process with
// its session, and the process's reads, writes and wait fail with
// errProcessLost. It is not started again.
//
// An executor that does not answer the process methods (no start in
// its offering: an older server, or a workspace there that
// cannot start a process) is refused with an error that is
// errors.ErrUnsupported; nothing is started anywhere else.
func (r *Remote) Start(ctx context.Context, cmd workspace.Command) (workspace.Process, error) {
	switch {
	case len(cmd.Args) == 0:
		return nil, errors.New("executor: no command")
	case cmd.Stdin != nil:
		return nil, errors.New("executor: Start takes no Command.Stdin; write to Process.Stdin")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cn, err := r.conn(ctx)
	if err != nil {
		return nil, unsent(err)
	}
	if cn.start == nil {
		return nil, fmt.Errorf("executor (%s %s) cannot start a process: the server offers no processes; start it with processes enabled, or update it if it is older: %w", cn.server.Name, cn.server.Version, errors.ErrUnsupported)
	}
	p, err := mcpworkspace.Start(ctx, mcpworkspace.Conn{
		Session: cn.c.Session(),
		Bounds:  *cn.start,
		Done:    cn.procs,
		Lost:    errProcessLost,
		Err:     cn.lostErr,
	}, cmd)
	if err != nil {
		// The start's own error, as the start request gave it: not the
		// loss mapping (lostErr), since a process that never started
		// did not end with the connection, and a timeout here is no
		// reason to probe it.
		return nil, fmt.Errorf("executor: %w", err)
	}
	return p, nil
}

// execGrace is how long an Exec's requests about its process go on after
// its context ends: the cancel and the wait the executor owes it. An
// executor that never answers them ends them then, so a hung executor
// cannot hold the caller forever.
const execGrace = 5 * time.Second

// execOutputLimit is the most output an Exec without a Stream keeps,
// standard output and standard error together. Past it the command runs
// on and its output is read and dropped, and the Exec returns what it
// kept with the status beside agentworkspace.ErrCutShort, as Local's
// Exec does for output a command's children hold open.
const execOutputLimit = 16 << 20

// errExecUnanswered is an Exec's process request's when the executor did
// not answer it within execGrace of the Exec's context ending.
var errExecUnanswered = errors.New("the executor did not answer the command's wait within a few seconds of the caller's context ending; the caller stops waiting for it")

// Exec runs cmd to completion in the executor's workspace, as the
// workspace's own Exec runs it (mcpworkspace.Exec over the process
// methods), with the bounds the start capability announces, as Start
// has. It is what the harness's own commands run through: git snapshots
// and diffs, the status line's git and checkout following, and the
// person's `!` command line (RunUserCommand), so that they read the
// repository and run where the tools act, not this machine's. With a
// Stream the output goes to it as it arrives, uncapped, as the person's
// line gives it; without one it is held in memory up to
// execOutputLimit. The requests about the process end execGrace after
// ctx ends, so an executor that never answers them does not hold the
// Exec. An executor that does not answer the process methods is refused
// as unsupported, as Start refuses, and nothing is run anywhere else.
func (r *Remote) Exec(ctx context.Context, cmd workspace.Command) (*workspace.Output, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cn, err := r.conn(ctx)
	if err != nil {
		return nil, err
	}
	if cn.start == nil {
		return nil, fmt.Errorf("executor (%s %s) cannot run a command: the server offers no processes; start it with processes enabled, or update it if it is older: %w", cn.server.Name, cn.server.Version, errors.ErrUnsupported)
	}
	done, end := execDone(ctx, cn)
	defer end()
	out, err := execRun(ctx, mcpworkspace.Conn{
		Session: cn.c.Session(),
		Bounds:  *cn.start,
		Done:    done,
		Lost:    errProcessLost,
		Err:     cn.lostErr,
	}, cmd)
	if err != nil {
		return out, fmt.Errorf("executor: %w", err)
	}
	return out, nil
}

// execDone is the context an Exec's process requests end on: cn.procs,
// and execGrace after ctx ends. The returned func ends the timer and
// releases the context once the Exec has returned.
func execDone(ctx context.Context, cn *conn) (context.Context, func()) {
	done, cancel := context.WithCancelCause(cn.procs)
	var mu sync.Mutex
	var timer *time.Timer
	ended := false
	stop := context.AfterFunc(ctx, func() {
		mu.Lock()
		defer mu.Unlock()
		if !ended {
			timer = time.AfterFunc(execGrace, func() { cancel(errExecUnanswered) })
		}
	})
	return done, func() {
		stop()
		mu.Lock()
		defer mu.Unlock()
		ended = true
		if timer != nil {
			timer.Stop()
		}
		cancel(nil)
	}
}

// execOutput is the sink of an Exec's two outputs: the Stream when the
// caller gave one, which takes both as they arrive; otherwise what each
// keeps in memory, the two sharing execOutputLimit, past which what
// comes is read and dropped. A Stream write that fails ends the command,
// as mcpworkspace.Exec's does, and its error is what Exec returns.
type execOutput struct {
	mu     sync.Mutex
	stream io.Writer
	left   int
	cut    bool
	err    error
	stop   context.CancelFunc
	done   bool            // the Exec has returned: nothing is kept or written
	held   [2]bytes.Buffer // standard output, standard error
}

// part is one of an execOutput's outputs: 0 is standard output, 1
// standard error. A write always reports all of it written, so the
// process is not held on a full pipe.
type part struct {
	o *execOutput
	i int
}

func (p part) Write(b []byte) (int, error) {
	o := p.o
	o.mu.Lock()
	defer o.mu.Unlock()
	switch {
	case o.err != nil, o.done:
	case o.stream != nil:
		if _, err := o.stream.Write(b); err != nil {
			o.err = err
			o.stop()
		}
	default:
		k := min(len(b), o.left)
		if k < len(b) {
			o.cut = true
		}
		o.held[p.i].Write(b[:k])
		o.left -= k
	}
	return len(b), nil
}

// execRun runs cmd to completion over c, as mcpworkspace.Exec runs it
// (the same start, pipes, cancel and status), with two differences that
// bound it. Its output is an execOutput, so that without a Stream it is
// held up to execOutputLimit. And nothing it waits for is waited for
// past c.Done: a process's close is bounded by its own request timeout,
// not by Done, so the close runs aside and Done ends the wait for it.
// The end of ctx is a cancel of the command (the ladder, then a close),
// as Start makes it; the status and the kinds of failure are Exec's.
func execRun(ctx context.Context, c mcpworkspace.Conn, cmd workspace.Command) (*workspace.Output, error) {
	if cmd.Terminal != nil {
		return nil, fmt.Errorf("mcpworkspace: exec %s: Exec gives standard output and standard error apart; a terminal is Start's: %w", cmd.Args[0], errors.ErrUnsupported)
	}
	// Ends the command when a Stream write fails, as well as with ctx.
	runCtx, stop := context.WithCancel(ctx)
	defer stop()
	o := &execOutput{stream: cmd.Stream, left: execOutputLimit, stop: stop}
	started, err := mcpworkspace.Start(runCtx, c, workspace.Command{
		Args:    cmd.Args,
		Dir:     cmd.Dir,
		Env:     cmd.Env,
		Timeout: cmd.Timeout,
		Stream:  part{o, 1},
	})
	if err != nil {
		return nil, err
	}
	go func() {
		if len(cmd.Stdin) > 0 {
			started.Stdin().Write(cmd.Stdin)
		}
		started.Stdin().Close()
	}()
	copied := make(chan struct{})
	go func() {
		defer close(copied)
		io.Copy(part{o, 0}, started.Stdout())
	}()
	// The wait runs aside: the process's wait does not give up its request
	// when c.Done ends, so Done is what ends it here, with its cause.
	type ended struct {
		status int
		err    error
	}
	res := make(chan ended, 1)
	go func() {
		status, err := started.Wait()
		res <- ended{status, err}
	}()
	var status int
	var werr error
	select {
	case e := <-res:
		status, werr = e.status, e.err
	case <-c.Done.Done():
		status, werr = -1, context.Cause(c.Done)
	}
	// The output is read on past the exit for outputDelay, while something
	// the command left holds it open, and no longer than c.Done allows.
	cut := false
	t := time.NewTimer(outputDelay)
	select {
	case <-copied:
	case <-t.C:
		cut = true
	case <-c.Done.Done():
		cut = true
	}
	t.Stop()
	// The close ends a read still waiting, and writes the standard error
	// no read took to its sink. Its end is waited for only up to c.Done.
	closed := make(chan struct{})
	go func() {
		started.Close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-c.Done.Done():
	}
	select {
	case <-copied:
	case <-c.Done.Done():
	}
	// Once Exec returns, no write reaches its Stream or its buffers.
	o.mu.Lock()
	o.done = true
	out := &workspace.Output{ExitCode: status}
	if o.stream == nil {
		out.Stdout = bytes.Clone(o.held[0].Bytes())
		out.Stderr = bytes.Clone(o.held[1].Bytes())
	}
	limited, serr := o.cut, o.err
	o.mu.Unlock()
	switch {
	case serr != nil:
		return nil, serr
	case errors.Is(context.Cause(c.Done), errExecUnanswered):
		out.ExitCode, out.Interrupted = -1, true
		return out, errExecUnanswered
	case errors.Is(werr, context.DeadlineExceeded):
		out.ExitCode, out.TimedOut = -1, true
		return out, nil
	case errors.Is(werr, context.Canceled) && ctx.Err() != nil:
		out.ExitCode, out.Interrupted = -1, true
		return out, ctx.Err()
	case errors.Is(werr, context.Canceled):
		out.ExitCode, out.Interrupted = -1, true
		return out, fmt.Errorf("exec %s: the server ended it: %w", cmd.Args[0], fs.ErrClosed)
	case werr != nil:
		return nil, werr
	case cut || limited:
		return out, fmt.Errorf("exec %s: %w", cmd.Args[0], workspace.ErrCutShort)
	}
	return out, nil
}

// outputDelay is how long Exec reads the output on after the command has
// exited, while something it left holds it open: agentworkspace's Local
// and mcpworkspace's Exec both read it on for two seconds.
const outputDelay = 2 * time.Second

// Connect opens a stream to port on the executor's workspace's
// loopback (agentworkspace's Connector; mcpworkspace's
// process.connect), over the current connection, a new one if that was
// lost; the stream lives on that connection alone, as a started
// process does. An executor without the process methods refuses it as
// unsupported.
func (r *Remote) Connect(ctx context.Context, port int) (workspace.PortConn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cn, err := r.conn(ctx)
	if err != nil {
		return nil, err
	}
	if cn.start == nil {
		return nil, fmt.Errorf("executor (%s %s) cannot connect to a port: the server offers no processes; start it with processes enabled, or update it if it is older: %w", cn.server.Name, cn.server.Version, errors.ErrUnsupported)
	}
	c, err := mcpworkspace.Connect(ctx, mcpworkspace.Conn{
		Session: cn.c.Session(),
		Bounds:  *cn.start,
		Done:    cn.procs,
		Lost:    errProcessLost,
		Err:     cn.lostErr,
	}, port)
	if err != nil {
		return nil, fmt.Errorf("executor: %w", err)
	}
	return c, nil
}

// Servers lists the MCP servers the executor's workspace offers
// (mcpworkspace.ListServers): a box host's units, answered by the box
// host in front of the executor, or the servers its own workspace
// offers. An executor whose offering says it offers none, and that no
// box host is in front of, is not asked: it offers none.
func (r *Remote) Servers(ctx context.Context) ([]workspace.Server, error) {
	cn, err := r.conn(ctx)
	if err != nil {
		return nil, err
	}
	if !cn.servers {
		return nil, nil
	}
	list, err := mcpworkspace.ListServers(ctx, mcpworkspace.Conn{Session: cn.c.Session()})
	if err != nil {
		return nil, fmt.Errorf("executor: %w", err)
	}
	return list, nil
}

// StartServer starts the server called name that the executor's
// workspace offers, as Start starts a command: over the current
// connection, living on it alone, and refused by an executor that
// cannot start a process.
func (r *Remote) StartServer(ctx context.Context, name string, stderr io.Writer) (workspace.Process, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cn, err := r.conn(ctx)
	if err != nil {
		return nil, unsent(err)
	}
	if cn.start == nil {
		return nil, fmt.Errorf("executor (%s %s) cannot start a process: the server offers no processes; start it with processes enabled, or update it if it is older: %w", cn.server.Name, cn.server.Version, errors.ErrUnsupported)
	}
	p, err := mcpworkspace.StartServer(ctx, mcpworkspace.Conn{
		Session: cn.c.Session(),
		Bounds:  *cn.start,
		Done:    cn.procs,
		Lost:    errProcessLost,
		Err:     cn.lostErr,
	}, name, stderr)
	if err != nil {
		return nil, fmt.Errorf("executor: %w", err)
	}
	return p, nil
}
