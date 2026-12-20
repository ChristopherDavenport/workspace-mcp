package box

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	workspace "github.com/ChristopherDavenport/agentworkspace"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/check"
	"github.com/ChristopherDavenport/workspace-mcp/handshake"
	"github.com/ChristopherDavenport/workspace-mcp/language"
	"github.com/ChristopherDavenport/workspace-mcp/offer"
	"github.com/ChristopherDavenport/workspace-mcp/toolset"
)

// Allow is what a session's make may choose beyond the server's request.
type Allow struct {
	// RW lets a make choose mode rw, which the maker may refuse.
	RW bool
	// Persistent lets a make choose a persistent place.
	Persistent bool
}

// Options are a box server's: the maker that makes the places, what a
// session's make asks of it, and how the place's offering is started and
// reached.
type Options struct {
	// Name and Version are the server's implementation, and the client's
	// implementation to the place's offering.
	Name, Version string
	// Maker makes, returns, abandons and sweeps the places.
	Maker workspace.Maker
	// ExecArgv is the command line that runs argv in the made place id
	// (checkout.DockerMaker.ExecArgv with Interactive set, in the command).
	ExecArgv func(ctx context.Context, id string, argv []string) ([]string, error)
	// Persistent finds location's running persistent place
	// (DockerMaker.Persistent). nil when the maker keeps none.
	Persistent func(ctx context.Context, location string) (workspace.Made, bool, error)
	// Request is the request every make starts from: the location, the
	// image, the limits, the network. A make chooses only the mode and
	// persistence, which Allow permits.
	Request workspace.MakeRequest
	// Allow is what a session's make may choose.
	Allow Allow
	// Offer is the argv that runs the place's offering in the made place.
	Offer func(workspace.Made) []string
	// Sets are the sets the place's offering serves, the same builders.
	Sets []toolset.Builder
	// MaxReadBytes is the read limit asked of the place's offering, and the
	// ceiling of the sessions' own reads. Zero is the default.
	MaxReadBytes int64
	// Dial opens the transport to the place's offering from the full argv
	// that ExecArgv gave. nil runs it as a command over its standard input
	// and output. A test gives an in-process one.
	Dial func(ctx context.Context, argv []string) (sdk.Transport, error)
	// Units are the MCP servers the box offers apart from its place, listed
	// and started before a place is made as after it, and ending with the
	// session that started them. Their statements are served as resources and
	// their declaration's digest is said in the offering. nil offers no
	// servers, and the server methods are not registered. NewServer lists
	// them once. The caller closes Units, before Server.Close or beside it, not
	// after: a session's close waits for its requests, a unit's start among
	// them, and a start whose docker command does not answer returns only when
	// Units' Close cancels it. For the same reason a session does not end when
	// its client hangs up while such a start is in flight, so a caller that
	// sees the hang-up closes Units then. The box itself closes only the
	// processes a session started, at the session's end.
	Units Units
	// Checks are the named checks the model may run, from the server's own
	// config (never read from the place). They are offered only when Maker is
	// also a workspace.PlanRunner and a workspace.TreeNamer.
	Checks map[string]Check
	// KeptRuns is how many runs' output the maker keeps, which a check's result
	// says and check_output's expiry follows. Zero reads it from the maker's
	// KeptRuns method; it is required, by one or the other, when checks are
	// offered.
	KeptRuns int
	// ClipBytes is how much of the end of a command's output a check's result
	// carries. Zero is 4 KiB.
	ClipBytes int
	// OnError is told the full text of a maker error a result does not show
	// (it may name host paths), under the reference the result gives. nil drops
	// it.
	OnError func(ref string, err error)
	// Language says which language servers the box offers: the set
	// workspace-mcp/language is relayed from the place, whose own program runs the
	// servers inside the place and holds the start policy (its AllowStart). The
	// ecosystems, as language.Resolve gives them, and the cap on servers running
	// at once (0 is the library's). With none, the set is not relayed. A place
	// whose program does not serve the set does not fail the make: the language
	// tools say they are not available there, and its statement says so.
	//
	// NewServer applies it whole, so that it cannot be half applied: it adds the
	// language set to Sets unless Sets already hold it, and adds --language-servers
	// (and --language-servers-max) to the argv Offer gives unless that argv has the
	// flag already. A harness sets Language and nothing else of it.
	Language Language
	// EcosystemChecks derives checks from the place's projects when it is made: a Go
	// project gets go-test and go-vet with no config. Enabled names the ecosystems (go,
	// rust, typescript, python), or all; none derives nothing. A configured check of the
	// same name replaces a derived one.
	EcosystemChecks EcosystemChecks
	// ProjectFileOff turns off reading the project's own file, workspace.md: with it set
	// no check, services file or body of one is used. By default a place cloned from the
	// person's directory reads it.
	ProjectFileOff bool
	// StateDir is where the box keeps, across its own runs, what it knows of a place: the
	// names of the checks derived when a persistent place was first made, so that a later
	// session can say one is gone. Empty keeps it in memory, for as long as the server lives.
	StateDir string
	// PlaceExists says whether the maker still has a place's directory in StateDir. When
	// set, the box removes from its kept records (box-kept/<id>.json and
	// <id>.peers.json) those of a place that is gone, at its start and at each sweep. nil
	// keeps them until they age out. A place whose record is being written exists.
	PlaceExists func(id string) bool
	// Peers bound the derived places a parent's session holds, when the maker keeps
	// them (workspace.Deriver, PeerPlaces and Bringer): how many at once, and how long
	// one waits to be opened. Without those interfaces the peer tools are not offered
	// and derive says so.
	Peers Peers
	// PlaceArgument adds an optional "place" argument to every relayed tool of a parent's
	// session (read, write, edit, glob, grep, ls, bash, background and the language tools): a
	// handle from derive, so that the call acts in that derived place instead. For a host
	// whose sub-agents share the parent's one connection. It is focus, not isolation: any
	// handle the session derived may be named. Experimental; off by default.
	PlaceArgument bool
	// Services are the services that run beside each place (machine 4): read at each make
	// from the person's file, offered as the set workspace-mcp/service when the maker is a
	// workspace.ServiceRunner. The zero value offers none.
	Services Services
	// EmbeddedIdle is how long an embedded session of the place argument (a derived place a
	// routed call opened) may have no call, task or process before it is released: its place
	// rests, so its secret can be redeemed, and the next routed call opens it again. Zero is
	// five minutes. A routed call's claim opens the place, since the claim comes from the
	// place's own program.
	EmbeddedIdle time.Duration
	// ReturnTimeout bounds the return of a session's place at the session's
	// end. Zero is ten minutes.
	ReturnTimeout time.Duration
}

// Language is what a box offers of language servers.
type Language struct {
	// Servers are the ecosystems whose servers may be started in the place.
	Servers []string
	// Max is the most servers running at once; 0 is the library's default.
	Max int
}

// EcosystemChecks is what a box derives its checks from.
type EcosystemChecks struct {
	// Enabled are the ecosystems, or "all"; none is none.
	Enabled []string
	// Kinds restricts the kinds of check ("test", "vet"); none is every kind.
	Kinds []string
}

// boxKind is the kind a box names its offering by, before a place is made.
const boxKind = "box"

// errClosed is Connect's error once the server is closed.
var errClosed = errors.New("box: the server is closed")

// errClosing is a make's error once the server is closing: a make that starts
// after Close has begun is refused, so Close waits for no new make.
var errClosing = errors.New("the server is closing")

// Server serves MCP sessions, each one a box: a session makes at most one
// place, with the lifecycle tools, the place's relayed tools and the place
// statement. A session's place is returned when the session ends, unless it
// was returned or abandoned before, it is persistent, or a return or abandon
// of it failed: then the session's end does not try again, and the next sweep
// settles the place, from a process that does not hold it (a maker holds its
// place while its process lives, so a long-lived server's own sweep does not;
// the harness asks for one, with the sweep tool, from a later run).
type Server struct {
	o   Options
	rel *relay
	// statements are the units' statements, by name; nil without Units.
	statements map[string]workspace.Place
	// langProv is the provider Options.Language made, closed with the server.
	langProv   *language.Provider
	kept       map[string]keptRecord // what was derived when each place was first made
	lastEngine *check.Engine         // the check engine of the session that made last
	// peerReg holds the redeem secrets and the derived places of every session.
	peerReg *peerRegistry
	// peersFileMu orders the writes of a persistent parent's record of its children.
	peersFileMu sync.Mutex
	// checks are the validated checks; nil when none is offered.
	checks *checks
	// whileOpening, set by a test, runs in an embedded open after the child is read and
	// before it is opened, to change the child's state in that window.
	whileOpening func(handle string)
	// now is the clock of the embedded sessions' idle tracking; nil is time.Now. A test sets it.
	now func() time.Time
	// embedMu guards the parents whose sessions the sweeper looks at, and the sweeper's start.
	embedMu      sync.Mutex
	embedParents map[*session]struct{}
	embedStop    chan struct{}
	embedTick    time.Duration // the sweeper's interval; zero is a quarter of the bound

	mu      sync.Mutex
	connect *ConnectInfo // where the server listens, told by derive; nil when it does not
	closed  bool
	holds   map[string]*session         // the session holding each persistent location
	served  map[*sdk.ServerSession]bool // the sessions served and not yet ended
	ends    sync.WaitGroup              // the sessions' ends and the makes in flight, not yet settled
	errs    []error                     // the errors of settling the sessions' places
}

// NewServer checks o and builds the relay of its sets once. The sets are
// built over a throwaway directory, so a set that fails fails here.
func NewServer(o Options) (*Server, error) {
	switch {
	case o.Maker == nil:
		return nil, errors.New("box: no Maker")
	case o.ExecArgv == nil:
		return nil, errors.New("box: no ExecArgv")
	case o.Offer == nil:
		return nil, errors.New("box: no Offer")
	case o.Sets == nil:
		return nil, errors.New("box: no Sets")
	}
	// How many runs the maker keeps: the caller's number, else the maker's own.
	if k, ok := o.Maker.(interface{ KeptRuns() int }); ok && o.KeptRuns == 0 {
		o.KeptRuns = k.KeptRuns()
	}
	cks, err := newChecks(o.Maker, o.Checks, o.KeptRuns, len(o.EcosystemChecks.Enabled) > 0 || !o.ProjectFileOff)
	if err != nil {
		return nil, err
	}
	rel, err := newRelay(o.Sets, o.MaxReadBytes)
	if err != nil {
		return nil, fmt.Errorf("box: the place's sets: %w", err)
	}
	o.Request.Workdir = normWorkdir(o.Request.Workdir)
	var langProv *language.Provider
	if len(o.Language.Servers) > 0 {
		var lerr error
		if o, rel, langProv, lerr = applyLanguage(o, rel); lerr != nil {
			return nil, lerr
		}
	}
	if o.StateDir != "" {
		(&Server{o: o}).pruneKept()
	}
	s := &Server{o: o, rel: rel, langProv: langProv, checks: cks, peerReg: newPeerRegistry(), holds: map[string]*session{}, served: map[*sdk.ServerSession]bool{}}
	if o.Units != nil {
		if s.statements, err = unitStatements(o.Units); err != nil {
			return nil, err
		}
	}
	return s, nil
}

// Connect serves one session over t, on an offering of its own: the
// lifecycle tools, fetch, the relayed tools and the place statement, as the
// session's place stands. The session's place is settled when the session
// ends. Server.Close waits for that.
func (s *Server) Connect(ctx context.Context, t sdk.Transport) (*sdk.ServerSession, error) {
	sess, srv, err := s.offering()
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		srv.Close()
		return nil, errClosed
	}
	s.ends.Add(1)
	s.mu.Unlock()
	ss, err := srv.Connect(ctx, t, nil)
	if err != nil {
		srv.Close()
		s.ends.Done()
		return nil, err
	}
	if !s.serve(ss, sess, srv) {
		return nil, errClosed
	}
	return ss, nil
}

// offering is a new session and the offering that serves it: the lifecycle
// tools, fetch, the relayed tools and the place statement, as the session's
// place stands.
func (s *Server) offering() (*session, *offer.Server, error) { return s.offeringFor(false) }

// offeringFor is offering; child says the connection is one a redeem secret opens a derived
// place for, which is known before its tools are listed, so that it gets the plain schemas, with
// no place argument, as an embedded session does.
func (s *Server) offeringFor(child bool) (*session, *offer.Server, error) {
	placeArg := s.o.PlaceArgument && !child
	sess, err := s.newSessionFor(placeArg)
	if err != nil {
		return nil, nil, err
	}
	// With the place argument on, the box's own tools that can act in a derived place take it
	// (check, check_status, check_output, return), and the service tools say they cannot.
	routeOn := func(b toolset.Builder, kind routeKind, only ...string) toolset.Builder {
		if !placeArg {
			return b
		}
		return sess.routeSet(b, kind, only...)
	}
	first := []toolset.Builder{routeOn(sess.lifecycle(), kindReturn, toolReturn), sess.peerPlaceSet(), sess.sweepSet(), sess.fetchSet()}
	if s.checks != nil {
		first = append(first, routeOn(sess.checkSet(), kindEngine))
	}
	if _, ok := newPeerMaker(s.o.Maker); ok {
		first = append(first, sess.peerSet())
	}
	if _, ok := s.serviceRunner(); ok {
		first = append(first, routeOn(sess.serviceSet(), kindService))
	}
	sets := append(first, s.rel.builders(sess.l)...)
	o := offer.ServeOptions{
		Name: s.o.Name, Version: s.o.Version, Processes: true,
		// Before a make the view has no workspace, and a client refuses an
		// offering that names none, so the box names itself: its kind and the
		// location its places are made over.
		Descriptor:   workspace.Descriptor{Kind: boxKind, Root: s.o.Request.Location},
		Statement:    sess.statement,
		MaxReadBytes: s.o.MaxReadBytes,
	}
	// The view offers no servers, so a box without units registers no server
	// method.
	var ws workspace.Workspace = sess.v
	if s.o.Units != nil {
		ws = unitsView{view: sess.v, units: s.o.Units}
		o.ServersDigest = s.o.Units.Digest()
		o.ServerStatements = s.statements
	}
	srv, err := offer.NewServer(o, toolset.Env{Workspace: ws}, sets...)
	if err != nil {
		return nil, nil, err
	}
	return sess, srv, nil
}

// serve takes the connected session ss, whose end was counted in s.ends
// already: it is served until it ends, and then its place is settled, and the
// count is released. It says false when Close began meanwhile (the session is
// closed and the count released; nothing was made).
func (s *Server) serve(ss *sdk.ServerSession, sess *session, srv *offer.Server) bool {
	s.mu.Lock()
	if s.closed {
		// Close began while the session connected, so Close did not see it.
		s.mu.Unlock()
		_ = ss.Close()
		srv.Close()
		s.ends.Done()
		return false
	}
	s.served[ss] = true
	s.mu.Unlock()
	go func() {
		defer s.ends.Done()
		_ = ss.Wait()
		s.mu.Lock()
		delete(s.served, ss)
		s.mu.Unlock()
		endErr := sess.end()
		s.record(errors.Join(endErr, srv.Close()))
	}()
	return true
}

// Close refuses further sessions and makes, closes the sessions it serves,
// and waits for the sessions' ends and the makes in flight to be settled: a
// session's place that is neither returned, abandoned nor persistent is
// returned then, unless a return or abandon of it failed, when it is left for
// the next sweep, which settles it only from a process that does not hold the
// place (a long-lived server's own sweep does not; a later run's does). It
// returns the errors of those settlements, and so names each place left. A
// client need not be closed first.
func (s *Server) Close() error {
	s.embedMu.Lock()
	if s.embedStop != nil {
		close(s.embedStop)
		s.embedStop = nil
	}
	s.embedMu.Unlock()
	s.mu.Lock()
	s.closed = true
	open := make([]*sdk.ServerSession, 0, len(s.served))
	for ss := range s.served {
		open = append(open, ss)
	}
	s.mu.Unlock()
	for _, ss := range open {
		// A session that already ended reports its own errors through its end,
		// so a close that fails here is not an error of the server.
		_ = ss.Close()
	}
	s.ends.Wait()
	var perr error
	if s.langProv != nil {
		perr = s.langProv.Close()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return errors.Join(append(slices.Clone(s.errs), perr)...)
}

// applyLanguage makes Options.Language whole: the language set is among the sets the
// box relays, and the argv of the place's program says which servers it runs. The
// provider it makes (nil when the harness's sets held the set already) only lets the
// relay know the set's definitions; the place's program runs the servers.
func applyLanguage(o Options, rel *relay) (Options, *relay, *language.Provider, error) {
	var prov *language.Provider
	if !slices.ContainsFunc(rel.sets, func(s handshake.SetID) bool { return s.ID == language.ID }) {
		var err error
		if prov, err = language.New(language.Options{Enabled: o.Language.Servers, MaxRunning: o.Language.Max}); err != nil {
			return o, rel, nil, fmt.Errorf("box: Language: %w", err)
		}
		sets := append(slices.Clone(o.Sets), prov.Builder())
		nrel, err := newRelay(sets, o.MaxReadBytes)
		if err != nil {
			prov.Close()
			return o, rel, nil, fmt.Errorf("box: the place's sets: %w", err)
		}
		o.Sets, rel = sets, nrel
	}
	offer, lang := o.Offer, o.Language
	// The flags go in right after the serve word, where they are the program's own and
	// not words of a command it runs: an argv with none cannot take them.
	if !slices.Contains(offer(workspace.Made{}), "serve") {
		if prov != nil {
			prov.Close()
		}
		return o, rel, nil, errors.New("box: Options.Language is set, but the argv Options.Offer gives has no serve word to put --language-servers after")
	}
	o.Offer = func(m workspace.Made) []string {
		argv := offer(m)
		at := slices.Index(argv, "serve")
		if at < 0 {
			return slices.Clone(argv)
		}
		var add []string
		if !hasFlag(argv, "language-servers") {
			add = append(add, "--language-servers", strings.Join(lang.Servers, ","))
		}
		if lang.Max > 0 && !hasFlag(argv, "language-servers-max") {
			add = append(add, "--language-servers-max", strconv.Itoa(lang.Max))
		}
		out := make([]string, 0, len(argv)+len(add))
		out = append(out, argv[:at+1]...)
		out = append(out, add...)
		return append(out, argv[at+1:]...)
	}
	return o, rel, prov, nil
}

// hasFlag says whether argv has the flag name exactly, as --name, --name=value, -name or
// -name=value: not a longer flag that starts with it (--name-max is not --name).
func hasFlag(argv []string, name string) bool {
	return slices.ContainsFunc(argv, func(a string) bool {
		for _, dash := range []string{"--", "-"} {
			if a == dash+name || strings.HasPrefix(a, dash+name+"=") {
				return true
			}
		}
		return false
	})
}

// beginMake counts a make in flight, so that Close waits for it. A make that
// starts after Close has begun is refused. The check and the count are under
// the lock Close sets closed under, so the count is never added during Close's
// wait.
func (s *Server) beginMake() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return errClosing
	}
	s.ends.Add(1)
	return nil
}

// record keeps err, a settlement's error, for Close to return.
func (s *Server) record(err error) {
	if err == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.errs = append(s.errs, err)
}

// returnTimeout is the bound of a session's return at its end.
func (s *Server) returnTimeout() time.Duration {
	if s.o.ReturnTimeout > 0 {
		return s.o.ReturnTimeout
	}
	return defaultReturnTimeout
}

// defaultReturnTimeout is the return bound when Options.ReturnTimeout is zero.
const defaultReturnTimeout = 10 * time.Minute

// hold takes the hold of a persistent location for sess. Another session's
// hold refuses it, so one location has one holder in the server.
func (s *Server) hold(location string, sess *session) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if other := s.holds[location]; other != nil && other != sess {
		return fmt.Errorf("the persistent place at %s is held by another session", location)
	}
	s.holds[location] = sess
	return nil
}

// unhold releases sess's hold of location, if it has one.
func (s *Server) unhold(location string, sess *session) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.holds[location] == sess {
		delete(s.holds, location)
	}
}

// dialCommand runs argv as a command: the place's offering, served over its
// standard input and output.
func dialCommand(_ context.Context, argv []string) (sdk.Transport, error) {
	if len(argv) == 0 {
		return nil, errors.New("box: no command line for the place's offering")
	}
	return &sdk.CommandTransport{Command: exec.Command(argv[0], argv[1:]...)}, nil
}

const defaultEmbeddedIdle = 5 * time.Minute

// embeddedIdle is the bound of an embedded session's idle release.
func (s *Server) embeddedIdle() time.Duration {
	if s.o.EmbeddedIdle > 0 {
		return s.o.EmbeddedIdle
	}
	return defaultEmbeddedIdle
}

// clock is the time of the idle tracking.
func (s *Server) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// watchEmbedded puts a parent in the sweeper's list, and starts the one sweeper of the server
// when there is none: it serves a stdio-only server as a listening one, and ends with Close.
func (s *Server) watchEmbedded(p *session) {
	s.embedMu.Lock()
	defer s.embedMu.Unlock()
	if s.embedParents == nil {
		s.embedParents = map[*session]struct{}{}
	}
	s.embedParents[p] = struct{}{}
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if s.embedStop != nil || closed {
		return
	}
	stop := make(chan struct{})
	s.embedStop = stop
	tick := s.embedTick
	if tick <= 0 {
		tick = max(s.embeddedIdle()/4, time.Second)
	}
	go func() {
		t := time.NewTicker(tick)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				s.sweepEmbedded()
			}
		}
	}()
}

// unwatchEmbedded takes a parent out of the sweeper's list.
func (s *Server) unwatchEmbedded(p *session) {
	s.embedMu.Lock()
	delete(s.embedParents, p)
	s.embedMu.Unlock()
}

// sweepEmbedded releases the idle embedded sessions of every parent.
func (s *Server) sweepEmbedded() {
	s.embedMu.Lock()
	ps := make([]*session, 0, len(s.embedParents))
	for p := range s.embedParents {
		ps = append(ps, p)
	}
	s.embedMu.Unlock()
	for _, p := range ps {
		p.sweepEmbedded()
	}
}
