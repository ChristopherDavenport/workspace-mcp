// Package offer serves a workspace's tool sets over MCP: the server side of
// the workspace offering, which connect reads. NewServer serves each
// session its own tools, built over the sets it was given; Handler serves
// the same over streamable HTTP. The client side is connect.
package offer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"

	"github.com/ChristopherDavenport/agenttool"
	"github.com/ChristopherDavenport/agenttool/mcpserver"
	workspace "github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/ecosystem"
	"github.com/ChristopherDavenport/agentworkspace/mcpworkspace"
	"github.com/ChristopherDavenport/agentworkspace/mcpworkspace/wire"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/handshake"
	"github.com/ChristopherDavenport/workspace-mcp/internal/bind"
	"github.com/ChristopherDavenport/workspace-mcp/tools"
	"github.com/ChristopherDavenport/workspace-mcp/toolset"
)

// SetMetaKey is the _meta key of each tool in a server's tool listing,
// under which the tool's set is named as {"id", "version"}. The offering
// names the same set for each tool (handshake.Tool.Set); this is for a
// client that reads a listing alone.
const SetMetaKey = "io.github.christopherdavenport.workspace/set"

// ServeOptions name the server a workspace's tools are served as and the
// workspace it reports.
type ServeOptions struct {
	// Name and Version are the server's implementation, the program's.
	Name, Version string
	// Descriptor is the workspace the tools act in as the session
	// records it. The zero value is the workspace's own.
	Descriptor workspace.Descriptor
	// Project is the project's identity where Descriptor's ref is not
	// it (a box's name beside its image's digest). Empty is the ref.
	Project string
	// Done, once closed, ends every process the server started for
	// its sessions and every request waiting on one, and refuses
	// another start: close it before a session's graceful close
	// (Server.Run's, when its context ends), which waits for the
	// requests in flight. nil is never.
	Done <-chan struct{}
	// MaxReadBytes is the ceiling on a session's read limit, set by
	// whoever runs the server. A session's tools read what it asks, up
	// to this, and a client that asks nothing gets this. Zero is
	// tools.DefaultMaxRead, so that reading more than the default is the
	// server's choice.
	MaxReadBytes int64
	// Processes says the server serves the process methods of a
	// workspace that can start a process (mcpworkspace's), and offers
	// their bounds and the MCP servers its workspace offers. Off by
	// default: a server serves no process method unless the program asks
	// for them, and a client refuses to start one of a server that does
	// not offer them.
	Processes bool
	// ServersDigest is the digest of the declaration of the MCP servers the
	// workspace offers (handshake.ServersDigest), which the offering says
	// when the server offers them. Empty says none.
	ServersDigest string
	// Place is the made part of the place statement: what the harness that
	// built the place knows of it, from what it built the place with. nil is
	// none. It is checked with Validate when the server is built, and a
	// made part that fails is refused. Only a made statement from the party
	// that built the place may relax policy, so the program that hands this
	// in is that party. The server serves the statement as the resource
	// workspace:///place, and its text as the instructions, when it says
	// anything.
	Place *workspace.Place
	// Observe says the server adds the place's own members at start: the
	// ecosystems the workspace's directory declares (a local workspace only)
	// and the toolchains on the place's path, which it finds by running each
	// ecosystem's version command in the workspace (place.Observe). Off by
	// default: a server reads nothing of the place unless the program asks.
	Observe bool
	// Ecosystems are the languages that Observe looks for. nil is
	// agentecosystem.Defaults.
	Ecosystems []ecosystem.Ecosystem
	// Statement, when set, is the place statement read at each read of the
	// resource workspace:///place, for a place made after the server starts
	// (package box's). nil from it means the place is not made yet, and the
	// read fails saying so. It goes with neither Place nor Observe: NewServer
	// refuses either beside it. A session served with it has no instructions
	// from the statement, since they are fixed at initialize.
	Statement func(ctx context.Context) (*workspace.Place, error)
	// ServerStatements are the place statements of MCP servers that run
	// apart from the tools' place (a box's units), by the server's name,
	// each served as the resource handshake.ServerPlaceURI(name) as JSON.
	// Each name is a workspace.ValidServerName and each statement passes
	// Validate, both checked when the server is built. A client believes a
	// statement only as far as it trusts the server.
	ServerStatements map[string]workspace.Place
	// Holds, when set, offers holds with its bounds: a session that asks for
	// one by id (handshake.Asked.Hold) has its tools, their processes and
	// their tasks kept when its connection ends, for a later session that asks
	// for the same id. nil, the default, offers none.
	//
	// A hold's id is no secret: whoever may connect may take and end any hold.
	// So a server that keeps its callers apart, as box's does, or Handler with
	// more than one principal, offers none, or puts the caller into the id
	// itself before this package sees it.
	Holds *HoldOptions
}

// Server is an executor's MCP server, NewServer's: each session it
// serves has an MCP server of its own, whose tools are built for that
// session when it initializes, at the read limit it asked for, and
// closed when it ends, but for those of a hold (ServeOptions.Holds),
// which end with the hold. Every session shares the workspace, the
// tools.Files over it (and so the lock its writes take), the files
// served and, when ServeOptions.Processes is set, the process methods.
type Server struct {
	o       ServeOptions
	sets    []toolset.Builder
	env     toolset.Env // the session's MaxReadBytes is set on a copy
	desc    handshake.Descriptor
	starts  bool                    // the server serves the process methods (ServeOptions.Processes, on a workspace that starts one)
	procs   *mcpworkspace.Processes // nil unless starts
	ceiling int64                   // o.MaxReadBytes, or tools.DefaultMaxRead
	// statement is the place statement the server serves, computed once,
	// when it is built (ServeOptions.Place and Observe).
	statement placeStatement
	// servers are the statements of the servers that run apart from the
	// tools' place (ServeOptions.ServerStatements), by name.
	servers []serverStatement

	// bounds are the holds' (ServeOptions.Holds), with their defaults; holds
	// are those there are, guarded by mu, nil when none is offered.
	bounds HoldOptions
	holds  map[string]*hold

	stop     chan struct{} // closed by Close
	mu       sync.Mutex
	middle   []sdk.Middleware
	sessions map[*sdk.ServerSession]*sessionTools
	closed   bool
	// closing counts the tools of ended sessions and holds being closed, which
	// Close waits for; closeErr is the last error of one, guarded by mu.
	closing  sync.WaitGroup
	closeErr error
}

// addTasks serves MCP Tasks on a session's server with the options given
// (mcpserver.AddTasks); a var for the tests, which record them.
var addTasks = mcpserver.AddTasks

// sessionTools are one session's tools: its own, or those of the hold it has,
// att being its having of it.
type sessionTools struct {
	x       *bind.Local
	maxRead int64
	hold    *hold
	att     *attachment
}

// NewServer serves the tools of sets, built for each session over env as
// bind.Build builds them, as an MCP server: the executor, run where the
// tools are to act. The tools served are the tools themselves, not
// adapters, so their facts claims, their replay claims, the stamp a
// decision's facts put on a call and the check of it when the call runs
// are all made here, in this process, under this process's stamp key.
// Each session's server answers mcpserver's facts method and advertises
// its offering under handshake.Key, which says what MCP cannot carry. It
// says the tool list never changes, so a client does not wait for a
// notification after every call.
//
// A session's tools are built when it initializes, from sets at the
// session's read limit, with env's MaxReadBytes set to it: what the
// client asked under handshake.Key, capped at o.MaxReadBytes, or that
// ceiling when it asked nothing. They are closed when the session ends.
// Two sets may not offer one tool name: a session refuses them, and so
// NewServer does, building the tools once at the ceiling and closing
// them, before any session comes.
//
// With o.Holds, a session that asks for a hold (handshake.Asked.Hold) has
// the hold's tools instead, built when the hold is made. Its connection's end
// ends its calls in flight, and nothing else the tools keep: the hold ends
// when a client ends it (handshake.HoldEndMethod), when no session has had it
// for as long as o.Holds says, or when the Server closes. The processes of the
// process methods stay the session's.
//
// It also serves env's workspace's files, read-only, as resources under
// wire.FilesURITemplate (mcpworkspace.ServeFiles). When o.Processes is
// set and the workspace can start a process (workspace.Starter), it
// serves the process methods (mcpworkspace.Processes) too. Those are
// custom methods, not tools: no tool of the server starts a process the
// session did not ask for, and no other client sees one in the listing.
//
// The caller closes the Server, and env's workspace after it.
func NewServer(o ServeOptions, env toolset.Env, sets ...toolset.Builder) (*Server, error) {
	if env.Workspace == nil {
		return nil, errors.New("executor: no workspace")
	}
	if o.Statement != nil && (o.Place != nil || o.Observe) {
		return nil, errors.New("executor: ServeOptions.Statement goes with neither Place nor Observe")
	}
	if o.MaxReadBytes < 0 {
		return nil, fmt.Errorf("executor: a read limit of %d bytes", o.MaxReadBytes)
	}
	if env.Files == nil {
		// One Files for every session, so that they share the write lock.
		env.Files = tools.NewFiles(env.Workspace)
	}
	s := &Server{o: o, sets: sets, env: env, ceiling: o.MaxReadBytes, sessions: map[*sdk.ServerSession]*sessionTools{}, stop: make(chan struct{})}
	if s.ceiling == 0 {
		s.ceiling = tools.DefaultMaxRead
	}
	if o.Holds != nil {
		bounds, err := o.Holds.bounds()
		if err != nil {
			return nil, err
		}
		s.bounds, s.holds = bounds, map[string]*hold{}
	}
	d := o.Descriptor
	if d == (workspace.Descriptor{}) {
		d = env.Workspace.Descriptor()
	}
	s.desc = handshake.Descriptor{Kind: d.Kind, Ref: d.Ref, Host: d.Host, Instance: d.Instance, Root: d.Root}
	// The place's observation runs in the workspace, so it ends with the
	// server's Done, as the processes do; without Done it runs to its own
	// timeout. The goroutine ends when the statement is built.
	obs, cancelObs := context.WithCancel(context.Background())
	defer cancelObs()
	if o.Done != nil {
		go func() {
			select {
			case <-o.Done:
				cancelObs()
			case <-obs.Done():
			}
		}()
	}
	st, err := statementOf(obs, o, env.Workspace)
	if err != nil {
		return nil, err
	}
	s.statement = st
	if s.servers, err = serverStatements(o.ServerStatements); err != nil {
		return nil, err
	}
	_, starter := env.Workspace.(workspace.Starter)
	s.starts = o.Processes && starter
	x, _, err := s.build(s.ceiling, false, nil)
	if err != nil {
		return nil, err
	}
	if err := x.Close(); err != nil {
		return nil, err
	}
	if s.holds != nil {
		go s.sweepHolds()
	}
	if s.starts {
		s.procs = mcpworkspace.NewProcesses(env.Workspace)
		if o.Done != nil {
			go func(procs *mcpworkspace.Processes) {
				// Ends with the server's Close as well as with Done, so that a server whose Done
				// never closes leaves no goroutine behind.
				select {
				case <-o.Done:
				case <-s.stop:
				}
				procs.Close()
			}(s.procs)
		}
	}
	return s, nil
}

// readLimit is the read limit of a session that asked for asked (ok:
// it asked; an older client does not), under ceiling: what it asked,
// zero being tools.DefaultMaxRead, capped at the ceiling; or the ceiling
// itself when it asked nothing.
func readLimit(ceiling, asked int64, ok bool) int64 {
	if !ok {
		return ceiling
	}
	if asked <= 0 {
		asked = tools.DefaultMaxRead
	}
	return min(asked, ceiling)
}

// build builds the tools at the read limit maxRead, and the offering that
// says them. tasks says the session takes MCP Tasks, which decides what
// the background tool offers (toolset.Env's NoTasks); process are more
// options for it.
func (s *Server) build(maxRead int64, tasks bool, asked []string, process ...tools.ProcessOption) (*bind.Local, handshake.Offering, error) {
	env := s.env
	env.MaxReadBytes = maxRead
	env.Served = true
	env.NoTasks = !tasks
	env.Process = append(slices.Clip(env.Process), process...)
	x, err := bind.Build(env, s.sets...)
	if err != nil {
		return nil, handshake.Offering{}, err
	}
	// A harness set is served, listed and offered only to a session that asked for it by
	// ID: what Sets, Records and Inner give from here on leaves the others out.
	x.Ask(asked...)
	return x, s.offering(x, maxRead), nil
}

// offering says x, tools built at the read limit maxRead.
func (s *Server) offering(x *bind.Local, maxRead int64) handshake.Offering {
	o := handshake.Offering{
		Version: handshake.Version, Descriptor: s.desc, Project: s.o.Project,
		Sets: append([]handshake.SetID{}, x.Sets()...), Tools: []handshake.Tool{},
		Files:        &handshake.Files{URITemplate: wire.FilesURITemplate},
		MaxReadBytes: maxRead,
	}
	// bind.Build refuses two tools of one name, so each record is a tool
	// of its own name.
	inner := x.Inner()
	for i, t := range x.Records() {
		o.Tools = append(o.Tools, handshake.Tool{
			Name: t.Name(), Set: t.Set, ReadOnly: t.ReadOnly,
			Facts: t.Factual, Strict: agenttool.IsStrict(inner[i]),
		})
	}
	if s.starts {
		b := wire.DefaultBounds()
		o.Start = &b
		if _, o.Servers = s.env.Workspace.(workspace.ServerProvider); o.Servers {
			o.ServersDigest = s.o.ServersDigest
		}
	}
	return o
}

// AddReceivingMiddleware wraps the requests of every session connected
// after it, once the session has initialized (its initialize itself is
// not wrapped), outside everything the server answers: a program
// watching or holding the requests, as the tests do.
func (s *Server) AddReceivingMiddleware(mw ...sdk.Middleware) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.middle = append(s.middle, mw...)
}

// Connect serves one session over t, on a server of its own, as
// sdk.Server's Connect does.
func (s *Server) Connect(ctx context.Context, t sdk.Transport, opts *sdk.ServerSessionOptions) (*sdk.ServerSession, error) {
	srv, err := s.session()
	if err != nil {
		return nil, err
	}
	return srv.Connect(ctx, t, opts)
}

// Run serves one session over t until the client hangs up or ctx ends,
// as sdk.Server's Run does: a server on standard input and output.
//
// When ctx ends, Run stops reading t, and the session closes as it does at
// the end of its input: the requests it has in flight are cancelled, so a
// command a tool is running ends with them, and the tools are closed. Run
// then returns nil. It does not wait for those requests to finish, as
// sdk.Server.Run does when it closes the session itself, so a command that
// is running ends when ctx does and not at its own timeout.
func (s *Server) Run(ctx context.Context, t sdk.Transport) error {
	srv, err := s.session()
	if err != nil {
		return err
	}
	t, end := stoppable(ctx, t)
	defer end()
	ss, err := srv.Connect(context.WithoutCancel(ctx), t, nil)
	if err != nil {
		return err
	}
	return ss.Wait()
}

// stoppable is the transport a session runs over, read so that its reads end
// with io.EOF once ctx ends, and the function that ends the watch on ctx
// once the session has.
//
// For an sdk.IOTransport or an sdk.StdioTransport it is a new
// sdk.IOTransport over the same streams and framing, whose reader is a pipe
// that a goroutine copies the stream into and that ctx closes. The SDK's
// connection then learns the protocol version of the session, so it still
// refuses a JSON-RPC batch from 2025-06-18 on. The goroutine is blocked
// only in the stream's own read, which ends at the next input or at the
// stream's end; closing the pipe ends it on that read. Any other transport
// gets stopAt, whose connection hides the protocol version.
func stoppable(ctx context.Context, t sdk.Transport) (sdk.Transport, func()) {
	var (
		in    io.ReadCloser
		out   io.WriteCloser
		limit int
	)
	switch t := t.(type) {
	case *sdk.IOTransport:
		in, out, limit = t.Reader, t.Writer, t.MaxLineLength
	case *sdk.StdioTransport:
		in, out, limit = os.Stdin, nopWriteCloser{os.Stdout}, t.MaxLineLength
	default:
		return stopAt{t: t, done: ctx.Done()}, func() {}
	}
	pr, pw := io.Pipe()
	go func() {
		_, err := io.Copy(pw, in)
		pw.CloseWithError(err)
	}()
	stop := context.AfterFunc(ctx, func() { pw.Close() })
	return &sdk.IOTransport{Reader: streamReader{PipeReader: pr, in: in}, Writer: out, MaxLineLength: limit},
		func() { stop() }
}

// streamReader is the pipe a stoppable session reads. Its Close closes the
// stream it copies, as the SDK's own stream connection closes its reader.
type streamReader struct {
	*io.PipeReader
	in io.Closer
}

func (r streamReader) Close() error {
	return errors.Join(r.PipeReader.Close(), r.in.Close())
}

// nopWriteCloser is a writer whose Close does nothing, so that the
// standard output stays open for the process's end, as the SDK's
// StdioTransport leaves it.
type nopWriteCloser struct{ io.Writer }

func (nopWriteCloser) Close() error { return nil }

// stopAt is the fallback for a transport that is not an IOTransport or a
// StdioTransport: its connections read the end of their input once done is
// closed, and the transport t's otherwise. The connection it wraps hides
// the protocol version from the SDK (the session's state is pushed to the
// connection underneath, not to this wrapper), so the SDK does not refuse a
// JSON-RPC batch from 2025-06-18 on over it.
type stopAt struct {
	t    sdk.Transport
	done <-chan struct{}
}

func (s stopAt) Connect(ctx context.Context) (sdk.Connection, error) {
	c, err := s.t.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &stoppingConn{Connection: c, done: s.done, reads: make(chan read), stop: make(chan struct{})}, nil
}

// read is one read of the connection underneath: its message or its error.
type read struct {
	msg jsonrpc.Message
	err error
}

// stoppingConn is a connection whose reads end, with io.EOF, once done is
// closed. The connection underneath is read by a goroutine of its own,
// since its Read may not return until a message comes; that goroutine
// ends with the connection's Close, or after the read that failed.
type stoppingConn struct {
	sdk.Connection
	done  <-chan struct{}
	reads chan read
	stop  chan struct{}
	start sync.Once
	end   sync.Once
}

func (c *stoppingConn) Read(ctx context.Context) (jsonrpc.Message, error) {
	select {
	case <-c.done:
		return nil, io.EOF
	default:
	}
	c.start.Do(func() { go c.pump(ctx) })
	select {
	case <-c.done:
		return nil, io.EOF
	case r := <-c.reads:
		return r.msg, r.err
	}
}

// pump reads the connection underneath until a read fails, handing each
// read to Read, and stops when the connection is closed.
func (c *stoppingConn) pump(ctx context.Context) {
	for {
		msg, err := c.Connection.Read(ctx)
		select {
		case c.reads <- read{msg: msg, err: err}:
		case <-c.stop:
			return
		}
		if err != nil {
			return
		}
	}
}

func (c *stoppingConn) Close() error {
	c.end.Do(func() { close(c.stop) })
	return c.Connection.Close()
}

// Holds is how many holds there are (ServeOptions.Holds): a program that is
// there only for them ends when there are none.
func (s *Server) Holds() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.holds)
}

// Sessions are the sessions that have initialized and not ended.
func (s *Server) Sessions() []*sdk.ServerSession {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Collect(maps.Keys(s.sessions))
}

// endSession ends ss's processes and the requests waiting on them
// (mcpworkspace.Processes.End).
func (s *Server) endSession(ss *sdk.ServerSession) {
	if s.procs != nil {
		s.procs.End(ss)
	}
}

// Close closes the tools of every session that has not ended, ends every hold
// with its work, waits for those of the sessions and holds that have ended,
// and refuses another session; the sessions themselves are their transports'
// to end. Its error is that of the tools it closed, and the last there was in
// closing those of a session or a hold that had ended: a command that may
// still run, for one. The caller closes the workspace after it.
func (s *Server) Close() error {
	s.mu.Lock()
	if !s.closed {
		close(s.stop)
	}
	s.closed = true
	open := slices.Collect(maps.Values(s.sessions))
	clear(s.sessions)
	held := slices.Collect(maps.Values(s.holds))
	clear(s.holds)
	atts := make([]*attachment, len(held))
	for i, h := range held {
		atts[i] = h.att
	}
	s.mu.Unlock()
	var errs []error
	for _, st := range open {
		if st.hold == nil {
			errs = append(errs, st.x.Close())
		}
	}
	ended := make([]error, len(held))
	var wg sync.WaitGroup
	for i, h := range held {
		wg.Go(func() { ended[i] = h.finish(atts[i], errServerClosed) })
	}
	wg.Wait()
	errs = append(errs, ended...)
	s.closing.Wait()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closeErr = errors.Join(append(errs, s.closeErr)...)
	return s.closeErr
}

var errServerClosed = errors.New("executor: the server is closed")

// session is a new MCP server for one session: the files and the
// process methods, the facts method answering for no tool, and the
// tools added when the session initializes (built). One MCP server
// serves one session: a second refuses.
func (s *Server) session() (*sdk.Server, error) {
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return nil, errServerClosed
	}
	srv := sdk.NewServer(&sdk.Implementation{Name: s.o.Name, Version: s.o.Version}, &sdk.ServerOptions{
		Instructions: s.statement.text,
		Capabilities: &sdk.ServerCapabilities{
			Tools:     &sdk.ToolCapabilities{ListChanged: false},
			Resources: &sdk.ResourceCapabilities{ListChanged: false},
		},
	})
	mcpworkspace.ServeFiles(srv, s.env.Workspace.FS())
	if s.o.Statement != nil {
		addFunc(srv, s.o.Statement)
	} else {
		s.statement.add(srv)
	}
	for _, st := range s.servers {
		st.add(srv)
	}
	if s.procs != nil {
		if err := s.procs.Register(srv); err != nil {
			return nil, err
		}
	}
	// MCP Tasks (agenttool RFC 0002): a call from a client that takes
	// tasks may hand one back, as the background tool does when its
	// process is still running after the call's settle, and the task is
	// read, answered and cancelled over tasks/get, tasks/update and
	// tasks/cancel. The tasks are this session's, as its processes are.
	// What a running task prints can be read too, that of a task a
	// relayed tool hands back read from the place that runs it. A task is
	// kept as long as it runs, and then only for its end to be fetched
	// (mcpserver's default TTL).
	b := &builder{s: s, srv: srv}
	if _, err := addTasks(srv, mcpserver.TasksOptions{KeepOutput: true, FindTask: b.findTask}); err != nil {
		return nil, err
	}
	// The facts method and its capability are the server's from the
	// start, answering for no tool until the session's are added; the
	// request that adds them, its initialize, has its handlers already.
	if err := mcpserver.AddTools(srv); err != nil {
		return nil, err
	}
	if s.holds != nil {
		end := func(_ context.Context, ss *sdk.ServerSession, p *holdEndParams) (*holdEnded, error) {
			return s.endHold(ss, p)
		}
		if err := sdk.AddReceivingCustomMethod(srv, handshake.HoldEndMethod, end); err != nil {
			return nil, err
		}
	}
	srv.AddReceivingMiddleware(b.middleware)
	return srv, nil
}

// findTask is the FindTask of a session's tasks. A session that has a hold
// finds the tasks of it, those that earlier connections started among them,
// under their own ids. Any other it finds nothing of, so an id
// the server does not serve is still not found. When the client gives the ref it
// kept of the task (agenttool.TaskRef), a process left running by a server that
// was killed is ended through the background tool, whose resumer reads the ref,
// and the error says what was done. The ref is a client's input, out of a record
// that others may have written, and no policy is asked about it: what it may end
// is for the workspace to check. Local's EndRef ends only a process that shows,
// by a random mark in its environment, that a workspace started it, whose
// starter has ended, and that this server does not itself run under; any other it
// leaves, and says so.
//
// It is set too for what setting it does to a task a tool hands back, as a relay's
// does (package box): the task is served under its own id, the one the tool's text
// names, and not a fresh one that nothing the model reads names. What mcpserver asks for that holds here:
// the server is one session's (session, ensure), so it has one caller at a time
// (a hold is one session's at a time too), and a task keeps the id it came with. That ids are unique is the relayed program's
// word, and need not be true: a task whose id is served already gets a fresh one.
// What an id may hold is the relay's to check, as package box does.
func (b *builder) findTask(ctx context.Context, id string) (agenttool.Task, error) {
	ref := agenttool.LostTaskRefFrom(ctx)
	b.mu.Lock()
	x, h := b.x, b.hold
	b.mu.Unlock()
	if h != nil {
		if t := h.task(id); t != nil {
			return t, nil
		}
	}
	if len(ref) == 0 || x == nil {
		return nil, nil
	}
	return x.ResumeTask(ctx, tools.ProcessTool, agenttool.Background{
		Phase: agenttool.BackgroundStarted, Kind: agenttool.BackgroundKindTask, ID: id, Ref: ref,
	})
}

// builder builds one session's tools, on its server, when the session
// starts: at its initialize, or, from a client of the protocol without
// one, at its discover, once that has started the session (over the
// stateful HTTP transport, a discover is a probe the SDK answers and
// closes, and the client initializes after it).
type builder struct {
	s   *Server
	srv *sdk.Server

	mu    sync.Mutex
	ss    *sdk.ServerSession // the session built for
	o     handshake.Offering
	err   error
	done  bool
	setOf map[string]handshake.SetID // each tool's set, by the tool's name, for the listing's _meta
	x     *bind.Local                // the session's tools, for the gate
	hold  *hold                      // the hold the session has, nil for none
	att   *attachment                // its having of it
}

// gate refuses a tools/call whose tool is of a harness set the session did not ask
// for, in the words of bind.ErrHidden, which name no set. The key is the tool as its
// set built it (bind.Local.Hidden), never a bare name taken from the request, so a
// tool of another set with that name, were there one, is not refused.
func (b *builder) gate(next sdk.MethodHandler) sdk.MethodHandler {
	return func(ctx context.Context, method string, req sdk.Request) (sdk.Result, error) {
		if method == "tools/call" {
			if p, ok := req.GetParams().(*sdk.CallToolParamsRaw); ok {
				b.mu.Lock()
				x := b.x
				b.mu.Unlock()
				if x != nil && x.Hidden(p.Name) {
					return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: bind.ErrHidden.Error()}
				}
			}
		}
		return next(ctx, method, req)
	}
}

func (b *builder) middleware(next sdk.MethodHandler) sdk.MethodHandler {
	return func(ctx context.Context, method string, req sdk.Request) (sdk.Result, error) {
		ss, ok := req.GetSession().(*sdk.ServerSession)
		if !ok {
			return next(ctx, method, req)
		}
		_, discover := req.(*sdk.ServerRequest[*sdk.DiscoverParams])
		_, initialize := req.(*sdk.ServerRequest[*sdk.InitializeParams])
		var o handshake.Offering
		if !discover && (initialize || ss.InitializeParams() != nil) {
			// Built before the initialize is answered, so that a
			// session whose tools cannot be built does not start.
			var err error
			if o, err = b.ensure(ss, req); err != nil {
				return nil, err
			}
		}
		// A request of a session that has a hold ends when the session loses
		// it, and is refused once it has. The one that ends the hold is not:
		// ending waits for the others.
		if h, att := b.attached(); att != nil && !initialize && method != handshake.HoldEndMethod {
			entered, done, err := att.enter(ctx)
			if err != nil {
				return nil, err
			}
			defer done()
			ctx = entered
			// A ping, which a client sends by itself, and a notification are
			// no look at what has ended.
			if method != "ping" && !strings.HasPrefix(method, "notifications/") {
				b.s.asked(h, att)
			}
		}
		res, err := next(ctx, method, req)
		if err != nil {
			return res, err
		}
		switch r := res.(type) {
		case *sdk.InitializeResult:
			r.Capabilities = withOffering(r.Capabilities, o)
		case *sdk.DiscoverResult:
			if ss.InitializeParams() == nil {
				// The probe: no session, so no tools.
				break
			}
			if o, err = b.ensure(ss, req); err != nil {
				return nil, err
			}
			r.Capabilities = withOffering(r.Capabilities, o)
		}
		return res, nil
	}
}

// attached is the session's hold and its having of it, nil when it has none.
func (b *builder) attached() (*hold, *attachment) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.hold, b.att
}

// listing sets each tool's set in a tools/list result's _meta.
func (b *builder) listing(next sdk.MethodHandler) sdk.MethodHandler {
	return func(ctx context.Context, method string, req sdk.Request) (sdk.Result, error) {
		res, err := next(ctx, method, req)
		if r, ok := res.(*sdk.ListToolsResult); ok && err == nil {
			b.listed(r)
		}
		return res, err
	}
}

// listed sets each tool's set in its _meta under SetMetaKey, on copies
// of the tools, so that the listing names the set a client binds each
// tool under.
func (b *builder) listed(r *sdk.ListToolsResult) {
	b.mu.Lock()
	setOf := b.setOf
	b.mu.Unlock()
	for i, t := range r.Tools {
		set, ok := setOf[t.Name]
		if !ok {
			continue
		}
		c := *t
		c.Meta = maps.Clone(t.Meta)
		if c.Meta == nil {
			c.Meta = sdk.Meta{}
		}
		c.Meta[SetMetaKey] = map[string]any{"id": set.ID, "version": set.Version}
		r.Tools[i] = &c
	}
}

// withOffering is caps with o under handshake.Key, on a copy of its
// experimental map.
func withOffering(caps *sdk.ServerCapabilities, o handshake.Offering) *sdk.ServerCapabilities {
	if caps == nil {
		caps = &sdk.ServerCapabilities{}
	}
	caps.Experimental = handshake.WithOffering(caps.Experimental, o)
	return caps
}

// ensure builds ss's tools, once, at the read limit req's client asked
// for, and adds them to the server; a session's build that failed
// fails each of its requests.
func (b *builder) ensure(ss *sdk.ServerSession, req sdk.Request) (handshake.Offering, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.done {
		if b.ss != ss {
			return handshake.Offering{}, errors.New("executor: this server serves one session")
		}
		return b.o, b.err
	}
	b.done, b.ss = true, ss
	b.o, b.err = b.build(ss, req)
	return b.o, b.err
}

func (b *builder) build(ss *sdk.ServerSession, req sdk.Request) (handshake.Offering, error) {
	s := b.s
	asked, ok, err := askedOf(clientCapabilities(ss, req))
	if err != nil {
		return handshake.Offering{}, err
	}
	maxRead, tasks := readLimit(s.ceiling, asked.MaxReadBytes, ok), takesTasks(ss, req)
	var (
		x   *bind.Local
		o   handshake.Offering
		h   *hold
		att *attachment
	)
	if asked.Hold != nil && s.holds != nil {
		if err := checkAsked(*asked.Hold); err != nil {
			return handshake.Offering{}, err
		}
		var joined handshake.Hold
		if h, att, joined, err = s.join(ss, *asked.Hold, termsOf(tasks, asked.Sets), maxRead); err != nil {
			return handshake.Offering{}, err
		}
		x = h.x
		o = s.offering(x, h.maxRead)
		o.Hold = &joined
	} else if x, o, err = s.build(maxRead, tasks, asked.Sets); err != nil {
		return handshake.Offering{}, err
	}
	// giveUp lets go of what was got for a session that does not start.
	giveUp := func() {
		if h != nil {
			s.leave(h, att)
		} else {
			x.Close()
		}
	}
	served := x.Inner()
	if h != nil {
		served = h.noting(served)
	}
	if err := mcpserver.AddTools(b.srv, served...); err != nil {
		giveUp()
		return handshake.Offering{}, err
	}
	b.setOf = setOfTools(x)
	b.x, b.hold, b.att = x, h, att
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		giveUp()
		return handshake.Offering{}, errServerClosed
	}
	s.sessions[ss] = &sessionTools{x: x, maxRead: o.MaxReadBytes, hold: h, att: att}
	b.srv.AddReceivingMiddleware(s.middle...)
	// Added after the tools, so it wraps the middleware they bring, which
	// sets each listed tool's _meta afresh.
	b.srv.AddReceivingMiddleware(b.listing)
	// The gate wraps everything: a call to a tool of a harness set the session did not ask
	// for is refused before any tool is reached. Such a tool was never added to the server,
	// so the listing cannot show it.
	b.srv.AddReceivingMiddleware(b.gate)
	s.mu.Unlock()
	go func() {
		ss.Wait()
		s.mu.Lock()
		st, ok := s.sessions[ss]
		delete(s.sessions, ss)
		if ok && st.hold == nil {
			s.closing.Add(1)
		}
		s.mu.Unlock()
		switch {
		case !ok:
		case st.hold != nil:
			// The hold keeps the tools; only what was the connection's ends.
			s.leave(st.hold, st.att)
		default:
			s.closeFailed(st.x.Close())
			s.closing.Done()
		}
	}()
	return o, nil
}

// setOfTools is each of x's tools' set, by the tool's name, with the set's
// version as x built it.
func setOfTools(x *bind.Local) map[string]handshake.SetID {
	version := map[string]string{}
	for _, set := range x.Sets() {
		if _, ok := version[set.ID]; !ok {
			version[set.ID] = set.Version
		}
	}
	records := x.Records()
	out := make(map[string]handshake.SetID, len(records))
	for _, t := range records {
		out[t.Name()] = handshake.SetID{ID: t.Set, Version: version[t.Set]}
	}
	return out
}

// clientCapabilities are the capabilities req's client gave: in an
// initialize's parameters, or, from a client of the protocol without
// one, on the request; nil when it gave none.
func clientCapabilities(ss *sdk.ServerSession, req sdk.Request) *sdk.ClientCapabilities {
	switch r := req.(type) {
	case *sdk.ServerRequest[*sdk.InitializeParams]:
		if r.Params != nil {
			return r.Params.Capabilities
		}
		return nil
	case *sdk.ServerRequest[*sdk.DiscoverParams]:
		return r.ClientCapabilities()
	}
	if p := ss.InitializeParams(); p != nil {
		return p.Capabilities
	}
	return nil
}

// tasksProtocol is the first protocol revision that has MCP Tasks,
// mcpserver's.
const tasksProtocol = "2026-07-28"

// takesTasks says the calls of the session req starts may be made tasks, as
// mcpserver decides it for each call: the request is of a revision that has
// tasks and declares the extension. A client of such a revision starts a
// session with server/discover, or with any request that names its revision and
// capabilities, and names them on every request after; what it declares first is
// taken for what it will. An initialize starts a session of an older revision,
// where no call is a task whatever the client declared.
func takesTasks(ss *sdk.ServerSession, req sdk.Request) bool {
	var version string
	switch r := req.(type) {
	case *sdk.ServerRequest[*sdk.InitializeParams]:
		return false
	case *sdk.ServerRequest[*sdk.DiscoverParams]:
		version = r.ProtocolVersion()
	default:
		// The SDK keeps those of the request that started the session.
		if p := ss.InitializeParams(); p != nil {
			version = p.ProtocolVersion
		}
	}
	caps := clientCapabilities(ss, req)
	if caps == nil || version < tasksProtocol {
		return false
	}
	_, ok := caps.Extensions[mcpserver.TasksExtension]
	return ok
}

// askedOf is what caps ask for under handshake.Key (the read limit, the harness sets); ok is
// false when they say nothing under it, as an older client's do. A
// value that is not the ask is refused.
func askedOf(caps *sdk.ClientCapabilities) (asked handshake.Asked, ok bool, err error) {
	if caps == nil {
		return handshake.Asked{}, false, nil
	}
	a, ok, err := handshake.AskedFrom(caps.Experimental)
	if err != nil {
		return handshake.Asked{}, false, fmt.Errorf("the client's capability is refused, %w", err)
	}
	return a, ok, nil
}
