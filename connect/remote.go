package connect

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ChristopherDavenport/agenttool"
	"github.com/ChristopherDavenport/agenttool/mcpclient"
	workspace "github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/mcpworkspace"
	"github.com/ChristopherDavenport/agentworkspace/mcpworkspace/wire"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/handshake"
	"github.com/ChristopherDavenport/workspace-mcp/internal/bind"
	"github.com/ChristopherDavenport/workspace-mcp/tools"
)

// factsTimeout bounds one reading of a call's facts claim from an
// executor elsewhere. A reading that takes longer fails, and a failed
// reading blocks the call. A var for the tests.
var factsTimeout = 30 * time.Second

// redialTimeout bounds one reconnection to the executor: the start of
// its transport, the initialize and the listing. It is the default of
// ConnectOptions.RedialTimeout. A var for the tests.
var redialTimeout = 30 * time.Second

// probeTimeout bounds the ping that asks, after a request failed with
// an error the executor did not answer with, whether the connection
// still stands. A var for the tests.
var probeTimeout = 5 * time.Second

// KeepAlive is how often a client over HTTP pings the executor, well
// within the server's idle limit, so that the server does not close an
// idle session. It is offer.KeepAlive, which this package cannot import;
// a test holds the two equal.
const KeepAlive = time.Minute

// ConnectOptions name the session to the executor.
type ConnectOptions struct {
	// Name and Version are the client's implementation, the program's.
	Name, Version string
	// KeepAlive, when positive, is how often the client pings the
	// executor. Over HTTP (KeepAlive) that is so the server does not close
	// the session as idle, and a ping that fails closes the connection. Over
	// a command or ssh the SDK pings only where the protocol is older than
	// 2026-07-28, so under that one a Remote without a hold is not pinged,
	// whatever this says.
	//
	// A Remote that asks for a hold (Hold) over a command or ssh does not give
	// this to the SDK. Once it has the hold it pings the connection itself,
	// every KeepAlive, or every 15 seconds when it is zero, calls in flight or
	// not: a ping that gets no answer within a minute, with nothing else heard
	// meanwhile, is a lost connection. So an executor that is alive and silent
	// is noticed within a minute and this, and one that is only slow is not
	// given up on. Over HTTP a silent executor is not noticed this way.
	KeepAlive time.Duration
	// Warn, when set, is told in a line that the connection was lost
	// and made again, or that the executor that answered was refused;
	// and, at the first connection, that its tools read less of a file
	// than MaxReadBytes asks (readLimitWarning).
	Warn func(string)
	// MaxReadBytes is the session's read limit, which the client asks
	// the executor for under handshake.Key on every connection: the
	// executor's tools read up to it, capped at the executor's own
	// ceiling (ServeOptions.MaxReadBytes). Zero asks for
	// tools.DefaultMaxRead.
	MaxReadBytes int64
	// Box, when set, is what the session asks of a box host, beside
	// MaxReadBytes under handshake.Key: the profile and its
	// tightenings. An executor that is not a box host ignores it.
	Box json.RawMessage
	// Sets are the IDs of the harness sets the session asks for, under
	// handshake.Key on every connection (handshake.Asked.Sets): a set marked
	// for the harness, such as the maker offering's, is served to a session
	// only when it is named here. A set the executor does not offer is not
	// an error here; Remote.Serves says what it served.
	//
	// Naming any set, served or not, also takes the executor at its word for
	// the records of the maker's namespace (handshake.MakerRecordNS), beside
	// the result of any of its tools: the partial result and the mode error
	// Maker gives, Reason's code, and what a harness writes into its session of
	// them. So name one only to a server whose word that may be. Without a set
	// no record of the executor's is taken: a relay to a server it does not
	// trust, as box is to the program in its place, names none, and so passes
	// no record of that server's on.
	Sets []string
	// Hold, when set, asks the executor to hold what the session keeps, its
	// tools, their processes and their tasks, under this id, so that it
	// outlasts the connection (handshake.Asked.Hold). The first connection
	// takes the hold over from whoever has it; a Remote that Dial made joins it
	// again after a connection is lost, and its open tasks go on under their
	// ids, unless another has joined since (ErrTaken). A join again that the
	// executor refuses is not tried again: the open tasks end detached, or lost
	// where the refusal says the hold is gone. While the workspace cannot be
	// reached, open tasks wait for RejoinFor. Remote.Hold says whether the
	// executor gave one. Close leaves the hold and End ends it. The id is no
	// secret: whoever may connect to the executor may take or end it.
	Hold string
	// RejoinFor is how long a Remote that has a hold, and has lost its
	// connection, tries to reach the workspace again for its open tasks,
	// counted from when it was last reached. Then they end lost
	// (agenttool.ErrTaskLost), whether or not the workspace still runs their
	// work. It bounds the tasks and not the Remote: nothing dials by itself
	// after, and the next request dials again, as on a Remote with no hold.
	// Zero is as long as the hold keeps running work with nobody connected,
	// and a day for one that keeps it for as long as it runs.
	RejoinFor time.Duration
	// NoTasks has the session take no MCP Tasks, which it does not declare: no
	// call comes back as a task, whatever its context takes, and the executor's
	// background tool offers its own list, output, wait and stop
	// (tools.WithoutTasks). It is for a caller whose harness takes none, or a
	// relay whose own client does not. Over HTTP a session takes none either way.
	NoTasks bool
	// RedialTimeout bounds one reconnection a Remote that Dial made
	// makes: the Dialer's transport, the initialize and the listing. It is
	// also how long the Cancel and Answer of a task of a Remote with a hold
	// wait, for the connection to be joined again and for the answer. Zero
	// is 30 seconds. A Dialer that may have much to do, as SSH's has when
	// it must copy its program again, needs longer.
	RedialTimeout time.Duration
	// QuestionsAsResults makes a question the executor asks in a call (MCP
	// 2026-07-28's multi round-trip request) the model's to answer
	// (mcpclient.WithQuestionsAsResults, which says its limits): the call
	// completes, not as an error, with the questions as its result, and the
	// model's next call of the tool, with the same arguments, answers them in
	// the argument mcpclient.ContinueArgument ("mcp_continue"). No elicitor
	// is asked then; only form questions are offered to the executor. Without
	// it the elicitor in a call's context is asked.
	//
	// It adds mcp_continue to every tool's definition, so a relay leaves it
	// off: the question then passes through to the relay's own client, and the
	// definitions stay the executor's. A tool given the argument is not marked
	// strict here, since a strict schema may not have an optional property;
	// the executor still checks its arguments. A tool with an argument of its
	// own of that name keeps its definition, and its questions are answered
	// cancel. So is the question of a call that runs as a task, which the
	// task's message notes.
	//
	// It works only on a connection of MCP 2026-07-28 or later: a command's,
	// ssh's or an in-memory one. Over streamable HTTP (HTTPTransport) the
	// protocol is older and the executor asks in the middle of the call, so
	// every question is answered cancel, and no elicitor is asked there
	// either. The call's result says what was asked when the question can be
	// tied to the call, which over HTTP is when it is the only tool call in
	// flight on the Remote; otherwise nothing says it was asked.
	//
	// A question waiting when the connection is lost is gone after a redial,
	// which makes a new mcpclient.Remote: the call that answers it returns an
	// error that says the question is no longer waiting.
	QuestionsAsResults bool
	// RefuseQuestions, with QuestionsAsResults, is asked about each form
	// question before the model sees it (mcpclient.RefuseQuestions): true
	// answers the executor decline, and the call's result says the harness
	// refused it. It is for what the harness knows must not be asked, such as
	// a password. Set without QuestionsAsResults it is an error of Connect and
	// Dial.
	RefuseQuestions func(context.Context, agenttool.Elicitation) bool
}

// check is the error of options that contradict each other, told before
// anything is dialed.
func (o ConnectOptions) check() error {
	if o.RefuseQuestions != nil && !o.QuestionsAsResults {
		return errors.New("executor: ConnectOptions.RefuseQuestions is set without QuestionsAsResults")
	}
	return nil
}

// questions is how the session takes the executor's questions: the elicitor
// in a call's context, or the call's result (QuestionsAsResults).
func (o ConnectOptions) questions() mcpclient.Option {
	if !o.QuestionsAsResults {
		return mcpclient.WithElicitation()
	}
	var opts []mcpclient.QuestionOption
	if o.RefuseQuestions != nil {
		opts = append(opts, mcpclient.RefuseQuestions(o.RefuseQuestions))
	}
	return mcpclient.WithQuestionsAsResults(opts...)
}

// Dialer makes a new transport to the executor, for each connection a
// Remote makes: the first, and each one after the last was lost. A
// command's is a new process started as the first was; a URL's is a
// new client of the same endpoint.
//
// A Dialer that finds there is to be no further connection, as when the
// workspace has been given to another, returns an error that is ErrRefused
// (errors.Is). A Remote with a hold then stops: it does not dial again, each
// later request is that refusal, and its open tasks end detached. Another
// error of a Dialer is taken for a workspace not reached, which is tried
// again (ErrUnreachable). A Remote with no hold dials again at its next
// request, whatever the error was.
type Dialer func(ctx context.Context) (sdk.Transport, error)

// Connect dials and connects, which makes a Dialer a transport: one that dials
// only as its client connects, and anew each time it does.
func (d Dialer) Connect(ctx context.Context) (sdk.Connection, error) {
	t, err := d(ctx)
	if err != nil {
		return nil, err
	}
	return t.Connect(ctx)
}

// Remote is the executor NewServer serves, reached over MCP: a server
// in a container or on another host, its tools' facts and replay claims
// read there, their calls run there, and their stamps made and checked
// there.
//
// A Remote made by Dial reconnects when its connection is lost (the
// process that served it exited, its session ended, a ping failed):
// the next request dials again before it is sent, so nothing that was
// never sent is lost. A call that was in flight when the connection
// went returns its error and is not sent again, since it may have run;
// a reading, which has no effect, is read again once on the new
// connection. The new connection must be the same executor: the same
// workspace, sets and tools, each with the same definition and
// claims, as the first, since the model was offered those tools and the
// record names that workspace. One that is not is refused, and every
// request after fails, without dialing again.
type Remote struct {
	dial Dialer // nil: the first connection is the only one
	opts ConnectOptions
	// first is what the first connection said, which every later one
	// must say too.
	first shape
	// instructions are the instructions the first connection's server gave at initialize.
	instructions string

	ctx    context.Context // ended by Close, which stops a redial
	cancel context.CancelFunc
	// bg counts the redials and the closes of lost connections, which
	// Close waits for.
	bg sync.WaitGroup

	mu sync.Mutex
	// tasks are the tasks handed out whose end the Remote has not seen
	// (connTask); Close ends them.
	tasks map[*connTask]struct{}
	// hold is what the latest connection's offering said of the hold, nil
	// without one, and asked what the next connection asks it with, nil when
	// none is asked.
	hold  *handshake.Hold
	asked *handshake.AskedHold
	// leaving says Close leaves the hold, so its tasks are not cancelled.
	leaving bool
	// since is when the connection was found lost, or when the executor last
	// answered a redial that failed, which RejoinFor is counted from; zero
	// while there is a connection.
	since   time.Time
	cur     *conn              // nil before a redial, or after one failed
	server  sdk.Implementation // the latest connection's
	attempt *attempt           // the redial in flight, which every request waits on
	refused error              // set when a redial was refused for good
	closed  bool

	once     sync.Once
	closeErr error
}

// shape is what an executor says of itself that a session holds it to.
type shape struct {
	desc workspace.Descriptor
	// project is the project's identity the executor names beside
	// desc's ref; empty for none.
	project string
	sets    []handshake.SetID
	tools   []Tool
	// maxRead is the read limit the executor gave the session's
	// tools; zero from an executor older than the field.
	maxRead int64
	// box is what a box host in front of it resolved; nil without one.
	box json.RawMessage
	// serversDigest is the digest of the declaration of its servers; empty
	// when it gives none.
	serversDigest string
}

// conn is one connection to the executor and what hangs on it: the
// tools bound to its session, its processes' requests, and whether it
// is lost.
type conn struct {
	r      *Remote // nil until the Remote takes it
	c      *mcpclient.Remote
	server sdk.Implementation
	byName map[string]agenttool.Tool
	start  *wire.Bounds // nil when the executor starts no process
	// servers says the executor's workspace offers MCP servers: its
	// offering says so, or a box host in front of it answers for its
	// units.
	servers bool
	// hold is what the offering says of the session's hold; nil without one.
	hold *handshake.Hold
	// procs is the context of every request about a process that
	// waits on it (a read, a wait), ended before the connection
	// closes, which would otherwise wait for them; its cause says why.
	procs    context.Context
	endProcs context.CancelCauseFunc
	// gone is closed once the connection is lost: its session ended, or it
	// was found not to answer. closing is closed when close is called.
	gone     chan struct{}
	goneOnce sync.Once
	closing  chan struct{}
	// lost says a probe found a connection with no link gone, whose session
	// has still to end.
	lost atomic.Bool
	// link is the connection's, where it has a hold and can be cut: it is
	// then pinged for silence, and cut once it is lost. nil otherwise.
	link *link

	closeOnce sync.Once
	closeErr  error
}

// attempt is one redial, which the requests that wait on it share.
type attempt struct {
	done chan struct{}
	cn   *conn
	err  error
}

var _ Executor = (*Remote)(nil)

// The errors of a Remote whose connection is lost and not made again.
var (
	// ErrUnreachable is in the error of Connect and Dial when the executor
	// could not be reached, and of a request when the connection was lost and
	// dialing again failed; the next request dials again.
	ErrUnreachable = errors.New("executor unreachable")
	// ErrRefused is in the error of a connection, or a request, that was
	// refused, its hold or what was to be served, so that it is not
	// ErrUnreachable's: trying again gets the same answer, and a Remote that is
	// joining its hold again stops at it.
	ErrRefused = errors.New("the executor refused")
	// ErrChanged is every request's once a redial reached an executor
	// that is not the one the session started with.
	ErrChanged = errors.New("the executor changed")
	// errProcessLost is a process's when the connection it was started
	// over is lost: the executor ended it with that session.
	errProcessLost = errors.New("the connection the process was started over was lost, and the process ended with it; it is not started again")
	// errRemoteClosed is a request's after Close.
	errRemoteClosed = errors.New("executor: closed")
	// errNotRejoined is in the error of a request whose redial the executor
	// answered with an error, which is tried again.
	errNotRejoined = errors.New("executor: not joined again")
)

// Connect connects to the executor at the other end of t and checks
// that it is one: that it answers the facts method, and that its
// offering (handshake.Key) is of a version this client reads and
// names every tool it lists, no more, each claiming facts exactly when
// the listed tool does. A server that fails any of these is refused,
// since a session that took its tools anyway would decide their calls
// on what the model wrote, not on what they would touch, which is a
// wider policy than the user's. The caller closes the Remote. A
// connection Connect makes is its only one: once it is lost, every
// request fails. Dial reconnects.
func Connect(ctx context.Context, t sdk.Transport, o ConnectOptions) (*Remote, error) {
	if err := o.check(); err != nil {
		return nil, err
	}
	return connectWith(ctx, nil, t, o)
}

// Dial is Connect over a transport dial makes, and again over a new one
// whenever the connection is lost (see Remote).
func Dial(ctx context.Context, dial Dialer, o ConnectOptions) (*Remote, error) {
	if err := o.check(); err != nil {
		return nil, err
	}
	t, err := dial(ctx)
	if err != nil {
		return nil, unreached(ctx, fmt.Errorf("executor: %w", err))
	}
	return connectWith(ctx, dial, t, o)
}

func connectWith(ctx context.Context, dial Dialer, t sdk.Transport, o ConnectOptions) (*Remote, error) {
	asked := o.askedHold()
	cn, sh, err := connect(ctx, t, o, asked)
	if err != nil {
		return nil, err
	}
	line := readLimitWarning(o.MaxReadBytes, sh.maxRead, cn.server)
	if want := cmp.Or(o.MaxReadBytes, int64(tools.DefaultMaxRead)); cn.hold != nil && cn.hold.Found && sh.maxRead != want {
		// A hold found keeps the limit its tools were built with.
		line = fmt.Sprintf("the session asks to read up to %d bytes of a file, but the hold %q it joined was made with %d, which its tools keep", want, cn.hold.ID, sh.maxRead)
	}
	if line != "" && o.Warn != nil {
		o.Warn(line)
	}
	r := &Remote{dial: dial, opts: o, first: sh, cur: cn, server: cn.server}
	r.joined(asked, cn.hold)
	if init := cn.c.Session().InitializeResult(); init != nil {
		r.instructions = init.Instructions
	}
	cn.r = r
	r.ctx, r.cancel = context.WithCancel(context.Background())
	go r.watchConn(cn)
	return r, nil
}

// joined records the hold a connection was given, which the next one joins
// again. r.mu is held, or r is not yet shared.
func (r *Remote) joined(asked *handshake.AskedHold, hold *handshake.Hold) {
	r.hold, r.asked = hold, asked
	if asked != nil && hold != nil {
		next := *asked
		next.Again = true
		r.asked = &next
	}
}

// connect makes one connection over t and checks it (remoteOf). asked is the
// hold the session asks for, nil for none.
func connect(ctx context.Context, t sdk.Transport, o ConnectOptions, asked *handshake.AskedHold) (*conn, shape, error) {
	var (
		l      *link
		dialed = t
	)
	// A connection that may be given a hold can be cut. Not over HTTP.
	if asked != nil && !overHTTP(t) {
		l = newLink(t)
		dialed = l
		// So that a connection given up on does not wait for its transport.
		defer context.AfterFunc(ctx, l.cut)()
	}
	// Where the link does the pinging the SDK does not: its own gives up on one
	// late answer, and then waits for the calls in flight all the same.
	keepAlive := o.KeepAlive
	if l != nil {
		keepAlive = 0
	}
	opts := []mcpclient.Option{
		mcpclient.WithClaims(),
		o.questions(),
		mcpclient.WithClientInfo(o.Name, o.Version),
		mcpclient.WithClientOptions(sdk.ClientOptions{
			KeepAlive: keepAlive,
			// What the session asks of the executor, the same on every
			// connection. The executor uses no other capability of a
			// client's but the elicitation mcpclient adds (by form and URL,
			// or by form alone with QuestionsAsResults).
			Capabilities: &sdk.ClientCapabilities{Experimental: handshake.WithAsked(nil,
				handshake.Asked{MaxReadBytes: o.MaxReadBytes, Box: o.Box, Sets: o.Sets, Hold: asked})},
		}),
		// The executor says its tool list never changes; a call does
		// not wait for a notification after it.
		mcpclient.WithNotificationGrace(0),
		// The process methods (mcpworkspace's), which only the
		// session sends.
		mcpclient.WithClientSetup(mcpworkspace.RegisterClient),
	}
	if asked != nil {
		opts = append(opts, mcpclient.WithClientSetup(func(c *sdk.Client) error {
			return sdk.AddSendingCustomMethod[*holdEndParams, *holdEnded](c, handshake.HoldEndMethod)
		}))
	}
	// MCP Tasks (agenttool RFC 0002): a call the session takes as a task
	// may come back as one from the executor, and its end is read over
	// tasks/get. Not over HTTP: a server that keeps sessions there, as
	// offer's does, speaks a protocol before 2026-07-28, which has no tasks,
	// and mcpclient would leave the extension out of its initialize.
	// WithTasks merges the extension into the client options above, so
	// it comes after them.
	if !overHTTP(t) && !o.NoTasks {
		opts = append(opts, mcpclient.WithTasks())
	}
	// What serves a harness set is the harness's own server, whose word on its
	// failures is taken. Any other may be anyone's, and gives no record.
	if len(o.Sets) > 0 {
		opts = append(opts, mcpclient.WithRecords(handshake.MakerRecordNS))
	}
	c, err := mcpclient.Connect(ctx, dialed, opts...)
	if st, ok := t.(*sshTransport); ok && err != nil && ctx.Err() == nil {
		// The client asks twice, and tells of the second call alone, which
		// finds the connection closed.
		err = cmp.Or(st.s.lost(), err)
	}
	if err != nil {
		return nil, shape{}, unreached(ctx, fmt.Errorf("executor: %w", refusedAs(err)))
	}
	cn, sh, err := remoteOf(c, o.QuestionsAsResults)
	if err != nil {
		c.Close()
		return nil, shape{}, err
	}
	// A hold is believed only where one was asked for, by its id.
	if h := cn.hold; h != nil && (asked == nil || h.ID != asked.ID) {
		cn.hold = nil
	}
	cn.procs, cn.endProcs = context.WithCancelCause(context.Background())
	cn.gone, cn.closing = make(chan struct{}), make(chan struct{})
	go func() {
		c.Session().Wait()
		cn.drop()
		// Whatever still waits on a process of the session is done.
		cn.endProcs(errProcessLost)
	}()
	// Only a hold makes a lost connection one to give up on and join again.
	if l != nil && cn.hold != nil {
		cn.link = l
		go cn.watchSilence(cmp.Or(o.KeepAlive, silentEvery))
	}
	return cn, sh, nil
}

// overHTTP says t is the streamable HTTP transport (HTTPTransport).
func overHTTP(t sdk.Transport) bool {
	_, ok := t.(*sdk.StreamableClientTransport)
	return ok
}

// errNotExecutor is the start of every refusal of a server that does
// not say what a session needs of an executor.
var errNotExecutor = errors.New("not a workspace-mcp server")

// remoteOf checks what c's server said at initialize and listed, and
// builds the tools in the offering's order. questions says c was made to
// take the server's questions as results, so its tools take mcp_continue.
func remoteOf(c *mcpclient.Remote, questions bool) (*conn, shape, error) {
	server := c.ServerInfo()
	refuse := func(format string, args ...any) error {
		return fmt.Errorf("executor (%s %s): %w: %s", server.Name, server.Version, errNotExecutor, fmt.Sprintf(format, args...))
	}
	init := c.Session().InitializeResult()
	if init == nil || init.Capabilities == nil {
		return nil, shape{}, refuse("it gave no capabilities")
	}
	exp := init.Capabilities.Experimental
	if _, ok := exp[mcpclient.FactsCapability]; !ok {
		return nil, shape{}, refuse("it does not answer %s (no %s capability)", mcpclient.FactsMethod, mcpclient.FactsCapability)
	}
	cp, err := handshake.OfferingFrom(exp)
	switch {
	case errors.Is(err, handshake.ErrOldExecutor):
		return nil, shape{}, fmt.Errorf("executor (%s %s): %w: %w", server.Name, server.Version, errNotExecutor, err)
	case errors.Is(err, handshake.ErrNoOffering):
		return nil, shape{}, refuse("no %s capability", handshake.Key)
	case err != nil:
		return nil, shape{}, refuse("%v", err)
	}
	if cp.Files == nil {
		return nil, shape{}, refuse("it does not serve the files of its workspace (no files in %s), which the session reads its project's files through; update the server where it runs", handshake.Key)
	}
	if cp.Files.URITemplate != wire.FilesURITemplate {
		return nil, shape{}, refuse("it serves its workspace's files under %q; this client reads %q; update the server where it runs", cp.Files.URITemplate, wire.FilesURITemplate)
	}
	if st := cp.Start; st != nil && !st.Valid() {
		return nil, shape{}, refuse("its start capability has a bound that is not positive: %+v", *st)
	}
	if cp.MaxReadBytes < 0 {
		return nil, shape{}, refuse("its read limit is %d bytes", cp.MaxReadBytes)
	}
	if cp.Descriptor.Kind == "" || cp.Descriptor.Root == "" {
		return nil, shape{}, refuse("its offering names no workspace (kind %q, root %q)", cp.Descriptor.Kind, cp.Descriptor.Root)
	}
	ids := map[string]bool{}
	for _, s := range cp.Sets {
		switch {
		case s.ID == "":
			return nil, shape{}, refuse("its offering names a set with no ID")
		case s.Version == "":
			return nil, shape{}, refuse("its offering names the set %q with no version", s.ID)
		case ids[s.ID]:
			return nil, shape{}, refuse("its offering names the set %q twice", s.ID)
		}
		ids[s.ID] = true
	}
	listed := map[string]agenttool.Tool{}
	for _, t := range c.Tools() {
		listed[t.Name()] = t
	}
	cn := &conn{c: c, server: server, byName: map[string]agenttool.Tool{}, start: cp.Start, servers: cp.Servers || len(cp.Box) > 0, hold: cp.Hold}
	sh := shape{
		desc:    workspace.Descriptor{Kind: cp.Descriptor.Kind, Ref: cp.Descriptor.Ref, Host: cp.Descriptor.Host, Instance: cp.Descriptor.Instance, Root: cp.Descriptor.Root},
		project: cp.Project,
		sets:    slices.Clone(cp.Sets),
		maxRead: cp.MaxReadBytes,
		box:     cp.Box,

		serversDigest: cp.ServersDigest,
	}
	for _, ct := range cp.Tools {
		t, ok := listed[ct.Name]
		switch {
		case ct.Name == "":
			return nil, shape{}, refuse("its offering names a tool with no name")
		case cn.byName[ct.Name] != nil:
			return nil, shape{}, refuse("its offering names %q twice", ct.Name)
		case !ok:
			return nil, shape{}, refuse("its offering names %q, which it does not list", ct.Name)
		case !slices.ContainsFunc(cp.Sets, func(s handshake.SetID) bool { return s.ID == ct.Set }):
			return nil, shape{}, refuse("its offering says %q is of the set %q, which it does not name", ct.Name, ct.Set)
		case ct.Facts && !agenttool.IsFactual(t):
			return nil, shape{}, refuse("its offering says %q claims its facts, but the tool is listed without the claim", ct.Name)
		case !ct.Facts && agenttool.IsFactual(t):
			return nil, shape{}, refuse("%q is listed with a facts claim its offering does not name", ct.Name)
		}
		tl := bind.ToolOf(ct.Set, t, ct.ReadOnly)
		// A strict schema may not have an optional property, which
		// mcp_continue is.
		if ct.Strict && !(questions && optionalContinue(tl.Definition.Parameters)) {
			strict := true
			tl.Definition.Strict = &strict
		}
		sh.tools = append(sh.tools, tl)
		cn.byName[ct.Name] = t
	}
	for name := range listed {
		if cn.byName[name] == nil {
			return nil, shape{}, refuse("it lists %q, which its offering does not name", name)
		}
	}
	return cn, sh, nil
}

// optionalContinue says params has the property mcpclient.ContinueArgument
// and does not require it: the one mcpclient added. A server's own strict
// tool requires every property it has.
func optionalContinue(params json.RawMessage) bool {
	var schema struct {
		Properties map[string]json.RawMessage `json:"properties"`
		Required   []string                   `json:"required"`
	}
	if json.Unmarshal(params, &schema) != nil {
		return false
	}
	_, ok := schema.Properties[mcpclient.ContinueArgument]
	return ok && !slices.Contains(schema.Required, mcpclient.ContinueArgument)
}

// differs says how o, a later connection's executor, is not s, the
// first's, and "" when it is the same: the workspace, the sets,
// the declaration of its servers, the read limit when both say one, and the tools in order, each with
// the same definition and claims. The same client asks every
// connection for the same read limit, so the same executor gives the
// same one; an executor older than the read limit gives none, and its
// tools' definitions, read's description among them, say what changed.
func (s shape) differs(o shape) string {
	if s.desc != o.desc {
		return fmt.Sprintf("it acts in %s, not %s", describe(o.desc), describe(s.desc))
	}
	if s.project != o.project {
		return fmt.Sprintf("it names the project %q, not %q", o.project, s.project)
	}
	if !slices.Equal(s.sets, o.sets) {
		return fmt.Sprintf("it serves the sets %v, not %v", setNames(o.sets), setNames(s.sets))
	}
	if s.serversDigest != o.serversDigest {
		return fmt.Sprintf("the declaration of its MCP servers changed (digest %q, not %q)", o.serversDigest, s.serversDigest)
	}
	if s.maxRead != 0 && o.maxRead != 0 && s.maxRead != o.maxRead {
		return fmt.Sprintf("its tools read up to %d bytes of a file, not %d (the server's read ceiling changed)", o.maxRead, s.maxRead)
	}
	names := func(ts []Tool) []string {
		out := make([]string, len(ts))
		for i, t := range ts {
			out[i] = t.Name()
		}
		return out
	}
	if a, b := names(s.tools), names(o.tools); !slices.Equal(a, b) {
		return fmt.Sprintf("it runs the tools %v, not %v", b, a)
	}
	for i := range s.tools {
		a, errA := json.Marshal(s.tools[i])
		b, errB := json.Marshal(o.tools[i])
		if errA != nil || errB != nil || string(a) != string(b) {
			return fmt.Sprintf("its tool %q is not the one the session was offered (its definition or claims differ)", s.tools[i].Name())
		}
	}
	return ""
}

// readLimitWarning is what a session that asked for asked as its read
// limit (zero: tools.DefaultMaxRead) is told of got, the read ceiling the
// executor server gave its tools (zero: an executor older than the
// limit, which says none): that the ceiling is lower than asked, or,
// from an older executor, that the session's read limit does not reach
// it. "" when there is nothing to say.
func readLimitWarning(asked, got int64, server sdk.Implementation) string {
	want, setting := asked, fmt.Sprintf("the session's read limit is %d", asked)
	if want <= 0 {
		want, setting = tools.DefaultMaxRead, fmt.Sprintf("the session's read limit is the default, %d", tools.DefaultMaxRead)
	}
	switch {
	case got == 0 && want != tools.DefaultMaxRead:
		return fmt.Sprintf("%s, but the executor (%s %s) is older than the read limit and does not take one: its tools read up to its own read ceiling; update the server where it runs", setting, server.Name, server.Version)
	case got > 0 && got < want:
		return fmt.Sprintf("%s, but the executor (%s %s) caps it at %d bytes, the server's read ceiling, so its tools read no more of a file than that; to allow more, raise the server's read ceiling to %d bytes", setting, server.Name, server.Version, got, want)
	}
	return ""
}

// describe is a workspace as a line names it.
func describe(d workspace.Descriptor) string {
	where := d.Kind
	if d.Ref != "" {
		where += " " + d.Ref
	}
	return where + " " + d.Root
}

// isLost says whether cn's session has ended or it was found not to answer.
func (cn *conn) isLost() bool {
	if cn.lost.Load() {
		return true
	}
	select {
	case <-cn.gone:
		return true
	default:
		return false
	}
}

// drop marks cn as lost.
func (cn *conn) drop() { cn.goneOnce.Do(func() { close(cn.gone) }) }

// cut gives up on cn's link, which ends the requests in flight on it, and marks
// cn as lost. A connection with no link is only marked.
func (cn *conn) cut() {
	cn.drop()
	cn.endProcs(errProcessLost)
	if cn.link != nil {
		cn.link.cut()
	}
}

// close ends cn's process requests, with cause, and then the
// connection, once.
func (cn *conn) close(cause error) error {
	cn.closeOnce.Do(func() {
		close(cn.closing)
		cn.endProcs(cause)
		cn.closeErr = cn.c.Close()
	})
	return cn.closeErr
}

// unsent is err, why there was no connection to send a call or a command on,
// saying, where the workspace is away, that it was not sent: the same error of
// a request that was sent and is tried again says no such thing.
func unsent(err error) error {
	if !errors.Is(err, ErrUnreachable) && !errors.Is(err, errNotRejoined) {
		return err
	}
	return fmt.Errorf("%w; it was not sent, so it did not run", err)
}

// conn is the connection a request is sent on: the current one, or,
// when it is lost, a new one, dialed before anything is sent. Requests
// that find it lost together wait on one redial. A redial that fails is
// ErrUnreachable for the requests that waited on it, and the next
// request dials again; one that reaches another executor is ErrChanged
// for every request from then on, and one of a hold that the executor
// refuses with a reason is that for every request from then on.
func (r *Remote) conn(ctx context.Context) (*conn, error) {
	r.mu.Lock()
	switch {
	case r.closed:
		r.mu.Unlock()
		return nil, errRemoteClosed
	case r.refused != nil:
		err := r.refused
		r.mu.Unlock()
		return nil, err
	case r.cur != nil && !r.cur.isLost():
		cn := r.cur
		r.mu.Unlock()
		return cn, nil
	case r.dial == nil:
		r.mu.Unlock()
		return nil, fmt.Errorf("executor: the connection was lost; start the session again to resume it: %w", ErrUnreachable)
	}
	a := r.attempt
	if a == nil {
		a = &attempt{done: make(chan struct{})}
		r.attempt = a
		old := r.cur
		r.cur = nil
		r.bg.Add(1)
		go r.redial(a, old)
	}
	r.mu.Unlock()
	select {
	case <-a.done:
		return a.cn, a.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// redial makes a new connection for a, within ConnectOptions.RedialTimeout
// or until Close, while old, the lost one, closes.
func (r *Remote) redial(a *attempt, old *conn) {
	defer r.bg.Done()
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		if old != nil {
			if old.link != nil {
				old.cut()
			}
			old.close(errProcessLost)
		}
	}()
	defer func() { <-closed }()
	r.note()

	timeout := r.opts.RedialTimeout
	if timeout <= 0 {
		timeout = redialTimeout
	}
	ctx, cancel := context.WithTimeout(r.ctx, timeout)
	defer cancel()
	var cn *conn
	r.mu.Lock()
	asked, opts := r.asked, r.opts
	// A hold made anew, after the one there was ran out, is to have the read
	// limit the session's tools had.
	if r.hold != nil && r.first.maxRead != 0 {
		opts.MaxReadBytes = r.first.maxRead
	}
	r.mu.Unlock()
	t, err := r.dial(ctx)
	if err == nil {
		var sh shape
		cn, sh, err = connect(ctx, t, opts, asked)
		switch {
		case errors.Is(err, errNotExecutor):
			err = fmt.Errorf("%w: %w", ErrChanged, err)
		case err == nil:
			if why := r.first.differs(sh); why != "" {
				cn.close(errRemoteClosed)
				cn = nil
				err = fmt.Errorf("%w: %s", ErrChanged, why)
			}
		}
	}

	r.mu.Lock()
	r.attempt = nil
	switch {
	case r.closed:
		if cn != nil {
			cn.close(errRemoteClosed)
		}
		cn, err = nil, errRemoteClosed
	case errors.Is(err, ErrChanged):
		err = finalError{fmt.Errorf("executor: the connection was lost, and the executor that answered is not the one this session started with: %w; start the session again to resume it", err)}
		r.refused = err
	case errors.Is(err, ErrTaken):
		err = finalError{said(ErrTaken.Error(), ErrTaken, ErrRefused, err)}
		r.refused = err
	case asked != nil && (errors.Is(err, ErrRefused) || Reason(err) != "" && Reason(err) != handshake.HoldUnreachable):
		err = finalError{said("the workspace refused to take this program back: "+words(err), ErrRefused, err)}
		r.refused = err
	case answered(err):
		// It was reached, so the time it has not been is counted from here.
		r.since = time.Now()
		err = said(fmt.Sprintf("executor: the connection was lost, and reconnecting failed (%v); the next call will try again", err), errNotRejoined, err)
	case err != nil:
		err = fmt.Errorf("executor: the connection was lost, and reconnecting failed (%v); the next call will try again: %w", err, ErrUnreachable)
	default:
		cn.r = r
		r.cur, r.server = cn, cn.server
		r.joined(asked, cn.hold)
		go r.watchConn(cn)
	}
	r.mu.Unlock()
	r.note()

	// Warned before the requests waiting on the attempt go on, so the
	// warning comes before anything they print.
	var final finalError
	switch {
	case r.opts.Warn == nil:
	case cn != nil:
		line := fmt.Sprintf("executor connection lost; reconnected to %s %s · %s", cn.server.Name, cn.server.Version, describe(r.first.desc))
		if cn.hold != nil && !cn.hold.Found {
			line += " · the hold had ended: what it held is gone"
		}
		r.opts.Warn(line)
	case errors.As(err, &final):
		r.opts.Warn(err.Error())
	}
	a.cn, a.err = cn, err
	close(a.done)
}

// lostUnder says whether err, a request's on cn that the caller's
// context did not end, came of the connection being lost: cn's session
// has ended, or, for an error the executor did not answer with, a ping
// fails. A connection a ping found gone is closed at once, so that the
// requests still waiting on it (a process's reads) end too.
func (r *Remote) lostUnder(cn *conn, err error) bool {
	r.mu.Lock()
	closed := r.closed
	r.mu.Unlock()
	switch {
	case closed:
		// Close ended it; nothing was lost.
		return false
	case cn.isLost():
		return true
	}
	var answered *jsonrpc.Error
	if errors.As(err, &answered) {
		return false
	}
	// A connection with a link is cut only once it is found not to answer for
	// silentWait (watchSilence), or fails a ping at once.
	switch err := cn.ping(probeTimeout); {
	case err == nil, cn.link != nil && errors.Is(err, context.DeadlineExceeded):
		return false
	case cn.link != nil:
		cn.cut()
	default:
		cn.lost.Store(true)
	}
	r.mu.Lock()
	if r.cur == cn && !r.closed {
		r.cur = nil
		r.bg.Add(1)
		go func() {
			defer r.bg.Done()
			r.note()
			cn.close(errProcessLost)
		}()
	}
	r.mu.Unlock()
	return true
}

// note keeps since when the Remote has had no connection.
func (r *Remote) note() {
	r.mu.Lock()
	defer r.mu.Unlock()
	switch {
	case r.cur != nil && !r.cur.isLost():
		r.since = time.Time{}
	case r.since.IsZero():
		r.since = time.Now()
	}
}

// watchConn notes cn's loss, once it is found.
func (r *Remote) watchConn(cn *conn) {
	select {
	case <-cn.gone:
		r.note()
	case <-r.ctx.Done():
	}
}

// unreached is err, a first connection's, marked ErrUnreachable unless the
// executor refused or answered, or the caller gave up.
func unreached(ctx context.Context, err error) error {
	if errors.Is(err, ErrRefused) || errors.Is(err, ErrUnreachable) || answered(err) || errors.Is(ctx.Err(), context.Canceled) {
		return err
	}
	return said(err.Error(), err, ErrUnreachable)
}

// answered says err has an answer of the executor's, which it was therefore
// reached for: a JSON-RPC error that is not one the SDK makes of the connection
// (client closing, server closing, rejected by the transport), nor the server's
// saying that it did not reach what holds the work (handshake.HoldUnreachable).
func answered(err error) bool {
	var j *jsonrpc.Error
	return !errors.Is(err, ErrUnreachable) && errors.As(err, &j) && j.Code != -32003 && j.Code != -32004 && j.Code != -32005
}

// saidError is one sentence for a person or a model to read, with what
// errors.Is and errors.As find in it.
type saidError struct {
	text string
	is   []error
}

func (e *saidError) Error() string   { return e.text }
func (e *saidError) Unwrap() []error { return e.is }

func said(text string, is ...error) error { return &saidError{text, is} }

// words is what the server said in err, or err's text when it is not the
// server's.
func words(err error) string {
	var j *jsonrpc.Error
	if !errors.As(err, &j) {
		return err.Error()
	}
	return strings.TrimPrefix(j.Message, "executor: ")
}

// connErr says whether err is conn's own: the Remote closed, or its
// connection lost and not made again, which already says "executor".
func connErr(err error) bool {
	var final finalError
	return errors.Is(err, errRemoteClosed) || errors.Is(err, ErrUnreachable) || errors.Is(err, errNotRejoined) || errors.Is(err, ErrChanged) || errors.Is(err, ErrTaken) || errors.As(err, &final)
}

// read sends a request that has no effect (a reading of facts or
// replay, a file) on the connection, and, when the connection was lost
// under it, once more on a new one. f returns the request's error only,
// not an answer's.
func (r *Remote) read(ctx context.Context, f func(*conn) error) error {
	for try := 0; ; try++ {
		cn, err := r.conn(ctx)
		if err != nil {
			return err
		}
		err = f(cn)
		if err == nil || try > 0 || ctx.Err() != nil || !r.lostUnder(cn, err) {
			return refusedAs(err)
		}
	}
}

// Server is the name and version the executor gave at initialize, the
// latest connection's.
func (r *Remote) Server() (name, version string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.server.Name, r.server.Version
}

// Instructions is the text the executor gave at initialize as its instructions (a server that
// serves a place statement gives its text), as the first connection read it.
func (r *Remote) Instructions() string { return r.instructions }

// Sets are the tool sets the executor serves, in its order, whether or
// not each built any tool.
func (r *Remote) Sets() []handshake.SetID { return slices.Clone(r.first.sets) }

// Serves says the executor's offering names the set with the ID: a harness set only
// when the session asked for it (ConnectOptions.Sets) and the executor offers it.
func (r *Remote) Serves(id string) bool {
	return slices.ContainsFunc(r.first.sets, func(s handshake.SetID) bool { return s.ID == id })
}

// setNames is each set as "id version", for a line that says what
// changed.
func setNames(sets []handshake.SetID) []string {
	out := make([]string, len(sets))
	for i, s := range sets {
		out[i] = s.ID + " " + s.Version
	}
	return out
}

func (r *Remote) Tools(context.Context) ([]Tool, error) { return slices.Clone(r.first.tools), nil }

func (cn *conn) tool(name string) (agenttool.Tool, error) {
	t, ok := cn.byName[name]
	if !ok {
		return nil, fmt.Errorf("no tool named %q", name)
	}
	return t, nil
}

// has says whether the executor runs a tool of that name.
func (r *Remote) has(name string) bool {
	return slices.ContainsFunc(r.first.tools, func(t Tool) bool { return t.Name() == name })
}

// Facts reads the call's claim in the executor, within factsTimeout.
// An error, the executor's, the connection's or the timeout's, is
// returned, and blocks the call.
func (r *Remote) Facts(ctx context.Context, c Call) (agenttool.Facts, error) {
	if !r.has(c.Tool) {
		return agenttool.Facts{}, fmt.Errorf("no tool named %q", c.Tool)
	}
	ctx, cancel := context.WithTimeout(ctx, factsTimeout)
	defer cancel()
	var ans mcpclient.FactsAnswer
	err := r.read(ctx, func(cn *conn) error {
		t, err := cn.tool(c.Tool)
		if err != nil {
			return err
		}
		if !agenttool.IsFactual(t) {
			ans = mcpclient.FactsAnswer{}
			return nil
		}
		got, err := cn.c.Facts(ctx, mcpclient.FactsCall{Name: c.Tool, Args: c.Args})
		if err != nil {
			return err
		}
		ans = got[0]
		return nil
	})
	if err == nil {
		err = ans.Err
	}
	switch {
	case err == nil:
		return ans.Facts, nil
	case connErr(err):
		return agenttool.Facts{}, err
	}
	return agenttool.Facts{}, fmt.Errorf("executor: %w", err)
}

var _ Batcher = (*Remote)(nil)

// BatchFacts reads the calls' claims in the executor in one request
// (mcpclient's Remote.Facts), within factsTimeout. A call's own error,
// a tool the executor does not have included, is in errs; the
// request's, the connection's or the timeout's, is err, and blocks
// every call of the batch.
func (r *Remote) BatchFacts(ctx context.Context, calls []Call) ([]agenttool.Facts, []error, error) {
	ask := make([]mcpclient.FactsCall, len(calls))
	for i, c := range calls {
		ask[i] = mcpclient.FactsCall{Name: c.Tool, Args: c.Args}
	}
	ctx, cancel := context.WithTimeout(ctx, factsTimeout)
	defer cancel()
	var got []mcpclient.FactsAnswer
	err := r.read(ctx, func(cn *conn) error {
		var err error
		got, err = cn.c.Facts(ctx, ask...)
		return err
	})
	switch {
	case err == nil:
	case connErr(err):
		return nil, nil, err
	default:
		return nil, nil, fmt.Errorf("executor: %w", err)
	}
	facts, errs := make([]agenttool.Facts, len(calls)), make([]error, len(calls))
	for i, a := range got {
		if a.Err != nil {
			errs[i] = fmt.Errorf("executor: %w", a.Err)
			continue
		}
		facts[i] = a.Facts
	}
	return facts, errs, nil
}

// Replay is the executor's replay claim, within factsTimeout; one that
// cannot be read is agenttool.ReplayUnknown.
func (r *Remote) Replay(ctx context.Context, c Call) agenttool.Replay {
	if !r.has(c.Tool) {
		return agenttool.ReplayUnknown
	}
	ctx, cancel := context.WithTimeout(ctx, factsTimeout)
	defer cancel()
	replay := agenttool.ReplayUnknown
	err := r.read(ctx, func(cn *conn) error {
		t, err := cn.tool(c.Tool)
		if err != nil {
			return err
		}
		if _, ok := t.(agenttool.Replayable); !ok {
			return nil
		}
		got, err := cn.c.Facts(ctx, mcpclient.FactsCall{Name: c.Tool, Args: c.Args})
		if err != nil {
			return err
		}
		replay = got[0].Replay
		return nil
	})
	if err != nil {
		return agenttool.ReplayUnknown
	}
	return replay
}

// Call runs the call in the executor. Its progress comes back over the
// connection to the call's OnUpdate, and its questions to the elicitor in
// ctx, both the session's; with ConnectOptions.QuestionsAsResults a
// question is the call's result instead. A call is sent once: when the
// connection is lost while it is in flight, its error says so, and it is
// not sent again, since it may have run.
func (r *Remote) Call(ctx context.Context, c Call) (agenttool.Result, error) {
	if !r.has(c.Tool) {
		return agenttool.Result{}, fmt.Errorf("no tool named %q", c.Tool)
	}
	cn, err := r.conn(ctx)
	if err != nil {
		return agenttool.Result{}, unsent(err)
	}
	t, err := cn.tool(c.Tool)
	if err != nil {
		return agenttool.Result{}, err
	}
	res, err := t.Execute(ctx, c.Call)
	if err != nil {
		// A session whose hold was taken is refused, and its connection closed
		// behind it: the refusal is the answer, not a lost connection.
		if got := refusedAs(err); errors.Is(got, ErrTaken) {
			return res, got
		}
		err = withReason(res.Details, err)
	}
	// A tool's own error comes with its result's details; the
	// connection's comes with none. One flagged IsError with none is not
	// the connection's either: mcpclient's refusal of a call that answers a
	// question, which was not sent; its stop of one the executor kept
	// asking; or the error a task ended with. Those are returned as they
	// are, and the connection is not probed.
	if err != nil && res.Details == nil && !res.IsError && ctx.Err() == nil && r.lostUnder(cn, err) {
		return res, fmt.Errorf("executor: the connection was lost while the call was in flight, so it may or may not have run; it is not sent again, and the next call reconnects: %w", err)
	}
	if err == nil && res.Task != nil {
		res.Task = r.trackAs(cn, c.Tool, res.Task)
	}
	return res, err
}

// FS is the executor's workspace's files, read-only, each request
// within filesTimeout (files.go), over the current connection
// (mcpworkspace.NewFS). It implements fs.StatFS, fs.ReadDirFS,
// fs.ReadFileFS and fs.ReadLinkFS; a name that leaves the workspace is
// workspace.ErrOutside, as the executor's own file system has it.
func (r *Remote) FS() fs.FS { return filesOf(r.readFiles) }

// readFiles is a request for the workspace's files on the connection,
// which has no effect: read again once on a new connection if the
// connection was lost under it.
func (r *Remote) readFiles(ctx context.Context, f func(*sdk.ClientSession) error) error {
	return r.read(ctx, func(cn *conn) error { return f(cn.c.Session()) })
}

// ResumeTask is the task of tool that started names, found again on the
// current connection with tasks/get (TaskResumer). Without a hold
// (ConnectOptions.Hold) the executor keeps a task only while the session that
// started it lasts: a session on another connection finds it lost
// (agenttool.ErrTaskLost), as the in-process background tool finds its process
// lost once the session that started it has ended. The started record's ref goes with the question,
// and the executor ends the process it names, one that a harness left running
// when it was killed with the executor it ran, and says so in the error. A read, so a connection lost under it is
// dialed again once.
func (r *Remote) ResumeTask(ctx context.Context, tool string, started agenttool.Background) (agenttool.Task, error) {
	var task agenttool.Task
	err := r.read(ctx, func(cn *conn) error {
		t, err := cn.tool(tool)
		if err != nil {
			return fmt.Errorf("%w: %w", agenttool.ErrTaskLost, err)
		}
		got, err := agenttool.ResumeTaskOf(ctx, t, started)
		if cn.hold != nil && !r.opts.NoTasks && errors.Is(err, agenttool.ErrTaskLost) {
			return taskGone(err)
		}
		if err != nil {
			return err
		}
		task = r.trackAs(cn, tool, got)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return task, nil
}

var _ TaskResumer = (*Remote)(nil)

// Descriptor is the workspace the executor's offering names.
func (r *Remote) Descriptor() workspace.Descriptor { return r.first.desc }

// Project is the project's identity the executor names beside its
// descriptor's ref (a box's name beside its image's digest); empty when
// the ref is the identity.
func (r *Remote) Project() string { return r.first.project }

// Box is what the box host in front of the executor resolved for the
// session at the first connection, as JSON: {"profile", "units": [an
// envelope per unit]}; nil when no box host is.
func (r *Remote) Box() json.RawMessage { return r.first.box }

// ServersDigest is the digest of the declaration of the MCP servers the
// executor offers (handshake.Offering.ServersDigest); empty when it gives
// none. A redial that finds another digest is refused (ErrChanged).
func (r *Remote) ServersDigest() string { return r.first.serversDigest }

// Close ends the calls in flight and the connection, once, and stops
// a redial; nothing is dialed after it. The tasks still running are
// cancelled and end as cancelled: session closed, as in process, and the
// executor ends the processes it started for the session.
//
// On a Remote that has a hold, Close leaves the hold instead: no task is
// cancelled, each open one ends detached (agenttool.ErrTaskDetached), so that a
// harness keeps its record open and finds it again over another Remote with the
// same hold, and the work goes on. A hold is asked for so that work outlasts the
// program's connection, and Close is what a program calls on its way out, on
// each path that fails among them; ending the work is End, which says so. A hold
// left is ended by the executor in time.
func (r *Remote) Close() error { return r.close(r.holds()) }

// close is Close, leaving the hold or not.
func (r *Remote) close(leaving bool) error {
	r.once.Do(func() {
		r.mu.Lock()
		r.closed, r.leaving = true, leaving
		cn := r.cur
		r.cur = nil
		open := slices.Collect(maps.Keys(r.tasks))
		r.mu.Unlock()
		// The bound of it all on a link that is dead or silent.
		if cn != nil && cn.link != nil {
			defer time.AfterFunc(closeWait, cn.cut).Stop()
		}
		// At once: over a dead link each waits out its timeout.
		var ending sync.WaitGroup
		for _, w := range open {
			ending.Go(w.closeEnd)
		}
		ending.Wait()
		r.cancel()
		if cn != nil {
			r.closeErr = cn.close(errRemoteClosed)
		}
		r.bg.Wait()
	})
	return r.closeErr
}

// lostErr is err, a process request's on cn, with what it means when
// cn is lost (lostUnder).
func (cn *conn) lostErr(err error) error {
	switch cause := context.Cause(cn.procs); {
	case errors.Is(cause, errRemoteClosed):
	case errors.Is(refusedAs(err), ErrTaken):
		return refusedAs(err)
	case errors.Is(cause, errProcessLost) || (cn.r != nil && cn.r.lostUnder(cn, err)):
		return fmt.Errorf("executor: %w: %w", errProcessLost, err)
	}
	return fmt.Errorf("executor: %w", err)
}
