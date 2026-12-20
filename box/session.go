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
	"sync/atomic"

	"github.com/ChristopherDavenport/agenttool"
	workspace "github.com/ChristopherDavenport/agentworkspace"

	"github.com/ChristopherDavenport/workspace-mcp/check"
	"github.com/ChristopherDavenport/workspace-mcp/connect"
	"github.com/ChristopherDavenport/workspace-mcp/handshake"
	"github.com/ChristopherDavenport/workspace-mcp/internal/bind"
	"github.com/ChristopherDavenport/workspace-mcp/language"
)

// errEnded is the error of a call on a place that was returned or abandoned.
var errEnded = errors.New("this session's place is ended: it was returned or abandoned")

// errEnding is the error of an end, return or abandon that comes after the
// session has ended: its place was settled by the session's end.
var errEnding = errors.New("the session is ending; its place is settled by the session's end")

// errMadeAlready is the error of a second make in a session.
var errMadeAlready = errors.New("this session's place is made already")

// session is one MCP session's box: its lazy relayed tools (l), its view of
// the place's files and processes (v), and the two of them as one place
// (pl). Its place is made by its make call and ended by return, abandon or
// the session's end.
type session struct {
	srv    *Server
	l      *lazy
	v      *view
	pl     *place
	engine *check.Engine // the session's checks; nil when none is offered

	// endMu serialises the ends of the place: return, abandon, and the
	// session's settlement (end, and a make that settles its own place). Only
	// one maker Return or Abandon of the place runs at once. It is taken before
	// mu, never after.
	endMu sync.Mutex

	mu      sync.Mutex
	making  bool             // a make began and has not failed: a session makes one place
	closing bool             // the session has ended
	made    bool             // the session's place is made
	ended   bool             // the place was returned or abandoned
	endName string           // "return" or "abandon": the end that last failed on the live place
	endErr  error            // that end's error; set with endName, and left for the next sweep
	m       workspace.Made   // the place, once made
	persist bool             // the place is persistent
	remote  *connect.Remote  // the place's offering, while it is attached
	stmt    *workspace.Place // the place statement, once read

	languageMissing bool // the place's program serves no language tools, though they are configured

	peers         *book                   // the handles of the derived places this session's place has
	missingChecks []string                // derived checks the place had when first made and has no more
	ecoNotes      []string                // what deriving the ecosystem checks left out or could not read
	projNotes     []string                // what reading the project's workspace.md files left out, or why they are not in force
	projText      []workspace.ProjectText // the project's own text that the statement shows
	preProject    bool                    // the person's root workspace.md was read from disk before the make, for its services
	preHash       string                  // that file's hash, "" when there was none
	preFile       string                  // the services file it names
	svcNotes      []string                // what reading the services file honoured or overrode
	adopted       int                     // the derived places this session adopted when it took its place over
	renamed       []string                // the adopted handles that were renumbered
	orphans       int                     // the derived places dropped when this session took its place over
	keptRefused   bool                    // the record is of a version this server does not read: it is left as it is
	keptKids      []keptKid               // children the record names that this process could not rebuild; never dropped
	issued        map[string]string       // every child place id this session was issued, with its handle: used to clean what a maker says, never pruned
	child         *child                  // the derived place this session opened, when it did
	goneErr       error                   // why every tool is refused: the place is over (dropped, or its parent ended)
	connPlace     bool                    // the connection was opened for a derived place (Conn.Redeem): make, drop and sweep are refused

	table map[string]*embedded // the embedded sessions of the derived places this one was told to act in (place_argument), by handle; under mu

	tasks atomic.Int64 // the tasks this session's own tools run (return, fetch, check, service_restart) that have not ended
}

// asTask is agenttool.RunAsTaskFunc, counting the work while it runs, so that
// Active can say the session still has some.
func (s *session) asTask(ctx context.Context, fn agenttool.TaskFunc, immediate func(agenttool.Task) agenttool.Result) (agenttool.Result, error) {
	return agenttool.RunAsTaskFunc(ctx, func(tctx context.Context) (agenttool.Result, error) {
		defer s.hold()()
		return fn(tctx)
	}, immediate)
}

// hold counts one piece of work of the session until the returned func is called.
func (s *session) hold() func() {
	s.tasks.Add(1)
	var once sync.Once
	return func() { once.Do(func() { s.tasks.Add(-1) }) }
}

// active is how much work the session still has running: the tasks its own
// tools run, the tasks the place's offering runs for it (connect.Remote.Active)
// and the processes started through its view that have not ended. An HTTP
// handler keeps a session that has some.
func (s *session) active() int {
	n := int(s.tasks.Load()) + int(s.v.procs.Load())
	s.mu.Lock()
	r := s.remote
	s.mu.Unlock()
	if r != nil {
		n += r.Active()
	}
	// The derived places this session acts in through the place argument count for
	// it: a task running there keeps this session from idling.
	for _, es := range s.embeddedSessions() {
		n += es.active()
	}
	return n
}

// newSession is a session with no place.
func (s *Server) newSession() (*session, error) { return s.newSessionFor(s.o.PlaceArgument) }

// newSessionFor is a session with no place; placeArg says its relayed tools take the
// place argument (a session that is embedded in a parent's never does).
func (s *Server) newSessionFor(placeArg bool) (*session, error) {
	l := s.rel.lazyWith(placeArg)
	v := newView()
	sess := &session{srv: s, l: l, v: v, pl: newPlace(l, v)}
	if placeArg {
		l.router = sess
	}
	if s.checks != nil {
		var err error
		if sess.engine, err = sess.newEngine(); err != nil {
			return nil, err
		}
	}
	l.guard = sess.guardWrite
	l.unavailable = sess.unavailableTool
	return sess, nil
}

// makePlace is the make tool: the server's request with the mode and
// persistence the call chose, which the server must allow. It makes the
// place, starts the place's offering in it, connects and checks its tools,
// and answers the place, found (true when the place is the location's running
// persistent place, not one this make made) and its statement. A failure after
// the place is made abandons it, except a found persistent place, which is only
// let go.
func (s *session) makePlace(ctx context.Context, a makeArgs) (agenttool.Result, error) {
	if s.connPlace {
		return failed(errConnPlace, nil)
	}
	if err := s.srv.beginMake(); err != nil {
		return failed(err, nil)
	}
	defer s.srv.ends.Done()
	o := s.srv.o
	mode := a.Mode
	if mode == "" {
		mode = workspace.ModeClone
	}
	switch {
	case mode == workspace.ModeRW && !o.Allow.RW:
		return failed(errors.New("mode rw is not allowed: this server's Options.Allow.RW is off"), nil)
	case a.Persistent && !o.Allow.Persistent:
		return failed(errors.New("persistent is not allowed: this server's Options.Allow.Persistent is off"), nil)
	}
	s.mu.Lock()
	busy := s.making
	s.making = true
	s.mu.Unlock()
	if busy {
		return failed(errMadeAlready, nil)
	}
	req := o.Request
	req.Mode, req.Persistent = mode, a.Persistent
	loc := req.Location
	svcNotes := []string(nil)
	var (
		made  workspace.Made
		found bool // the place is the location's running persistent place
		held  bool // this session took the location's hold
	)
	// refuse ends the make as a failure. The hold is released first, whatever
	// the abandon does. A place it made is abandoned (a found one is only let
	// go), within the return bound; unless that fails: then the session makes
	// no other place, since one is left behind.
	refuse := func(cause error, partial json.RawMessage, placed bool) (agenttool.Result, error) {
		if held {
			s.srv.unhold(loc, s)
		}
		if placed && !found {
			actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.srv.returnTimeout())
			_, err := o.Maker.Abandon(actx, made.ID)
			cancel()
			if err != nil {
				// Close reports the place left behind, whether or not the call's
				// answer reaches anyone.
				s.srv.record(fmt.Errorf("the place %s was left behind: %w", made.ID, err))
				return failed(fmt.Errorf("%w; the place %s could not be abandoned, so this session makes no other place: %w", cause, made.ID, err), partial)
			}
		}
		s.mu.Lock()
		s.making = false
		s.mu.Unlock()
		return failed(cause, partial)
	}
	if a.Persistent && o.Persistent != nil {
		p, ok, err := o.Persistent(ctx, loc)
		if err != nil {
			return refuse(err, nil, false)
		}
		if ok {
			made, found = p, true
		}
	}
	if a.Persistent {
		if err := s.srv.hold(loc, s); err != nil {
			return refuse(err, nil, false)
		}
		held = true
	}
	if !found {
		var err error
		if req.Services, svcNotes, err = s.readServices(ctx, mode); err != nil {
			return refuse(err, nil, false)
		}
		made, err = o.Maker.Make(ctx, req)
		if err != nil {
			if len(req.Services) > 0 {
				// The maker's words about services may name images, containers and host paths.
				err = s.serviceMakeError(err)
			}
			// A place Make left behind beside its error is abandoned too.
			return refuse(err, partialOf(made), made.ID != "")
		}
	}
	made.Workdir = normWorkdir(made.Workdir)
	remote, err := s.start(ctx, made)
	if err != nil {
		return refuse(err, nil, true)
	}
	s.mu.Lock()
	s.svcNotes = svcNotes
	s.made, s.m, s.persist, s.remote = true, made, a.Persistent, remote
	late := s.closing
	s.mu.Unlock()
	if late {
		// The session ended while its place was made: nothing else will end
		// it, so it is settled here.
		s.endMu.Lock()
		err := s.settle(made, a.Persistent)
		s.endMu.Unlock()
		s.srv.record(err)
		return failed(errors.New("the session ended while its place was made, so the place was settled"), nil)
	}
	if found {
		s.reclaimOrphans(ctx, made)
	}
	configured := s.engineNames()
	ds := s.deriveChecks(ctx, made, found)
	s.projectFile(ctx, made, found, mode, ds, configured)
	s.srv.noteEngine(s.engine)
	// The place is made and attached, so the answer is success. A statement
	// that cannot be read now is not cached: the place resource reads it again.
	st, err := s.statement(ctx)
	if err != nil {
		return done(map[string]any{"made": made, "found": found}, nil)
	}
	return done(map[string]any{"made": made, "found": found, "place": st}, nil)
}

// start runs the place's offering in the made place, connects to it, checks
// that it serves the relay's sets and tools, and attaches it to the session.
func (s *session) start(ctx context.Context, m workspace.Made) (*connect.Remote, error) {
	o := s.srv.o
	argv, err := o.ExecArgv(ctx, m.ID, o.Offer(m))
	if err != nil {
		return nil, fmt.Errorf("box: the place's offering command: %w", err)
	}
	dial := o.Dial
	if dial == nil {
		dial = dialCommand
	}
	t, err := dial(ctx, argv)
	if err != nil {
		return nil, fmt.Errorf("box: the place's offering: %w", err)
	}
	r, err := connect.Connect(context.WithoutCancel(ctx), t, connect.ConnectOptions{
		Name: o.Name, Version: o.Version, MaxReadBytes: o.MaxReadBytes,
		// The place's program is asked for the harness sets the relay holds, so that
		// what it serves is what sameListing compares.
		Sets: harnessIDs(s.srv.rel.sets),
	})
	if err != nil {
		return nil, fmt.Errorf("box: the place's offering: %w", err)
	}
	missing, err := sameListing(s.srv.rel, r, len(s.srv.o.Language.Servers) > 0)
	if err != nil {
		r.Close()
		return nil, err
	}
	s.mu.Lock()
	s.languageMissing = missing
	s.mu.Unlock()
	if err := s.pl.attach(r); err != nil {
		r.Close()
		return nil, err
	}
	return r, nil
}

// sameListing says whether the place's offering x serves the sets and tools
// the relay relays: the same sets in order, and the same tools in order, each
// with the same definition and claims. It names the first difference.
//
// With tolerant set (language servers are configured), a place whose program
// serves no language set at all (an older program) is not an error: the
// listing is compared without that set, and missing says the language tools
// cannot be served from this place. A language set that is there must be the
// same as the relay's.
func sameListing(rel *relay, x *connect.Remote, tolerant bool) (missing bool, err error) {
	wantSets, wantTools := rel.sets, rel.tools
	sets := x.Sets()
	if tolerant && !slices.ContainsFunc(sets, func(s handshake.SetID) bool { return s.ID == language.ID }) &&
		slices.ContainsFunc(wantSets, func(s handshake.SetID) bool { return s.ID == language.ID }) {
		missing = true
		wantSets = slices.DeleteFunc(slices.Clone(wantSets), func(s handshake.SetID) bool { return s.ID == language.ID })
		wantTools = slices.DeleteFunc(slices.Clone(wantTools), func(t bind.Tool) bool { return t.Set == language.ID })
	}
	if !slices.Equal(sets, wantSets) {
		return false, fmt.Errorf("the place's offering serves the sets %v, not the %v this server relays", sets, wantSets)
	}
	got, err := x.Tools(context.Background())
	if err != nil {
		return false, err
	}
	if len(got) != len(wantTools) {
		return false, fmt.Errorf("the place's offering lists %d tools, not the %d this server relays", len(got), len(wantTools))
	}
	for i := range got {
		g, w := got[i], wantTools[i]
		if g.Name() != w.Name() {
			return false, fmt.Errorf("the place's offering lists the tool %q where this server relays %q", g.Name(), w.Name())
		}
		a, errA := readOf(g)
		b, errB := readOf(w)
		if errA != nil || errB != nil || !reflect.DeepEqual(a, b) {
			return false, fmt.Errorf("the place's offering's tool %q is not the one this server relays (its definition or claims differ)", g.Name())
		}
	}
	return missing, nil
}

// readOf is a tool as its JSON reads, with object keys in no order, so that
// the same definition written in another order is the same. Resumes is left
// out on purpose: the box serves its relayed tools as not resuming, whatever
// the place's offering says, because its connection to that offering lasts
// only this session, and a resumed session reaches a new one (a new place, or
// a new offering process in a persistent place) that cannot find the tasks.
// Within the session, lazy.ResumeTask still reaches the place.
func readOf(t connect.Tool) (any, error) {
	b, err := json.Marshal(t)
	if err != nil {
		return nil, err
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	delete(m, "Resumes")
	return m, nil
}

// maxPlaceNotes is the most notes taken from the place's own program for the
// statement.
const maxPlaceNotes = 16

// statement is the place statement the offering serves: nil before the place
// is made, so the read says it is not made yet; the made part with what the
// place's offering observed, once made; and an error once the place is ended.
// It is read once, then kept.
func (s *session) statement(ctx context.Context) (*workspace.Place, error) {
	s.mu.Lock()
	switch {
	case !s.made:
		s.mu.Unlock()
		return nil, nil
	case s.ended:
		s.mu.Unlock()
		return nil, errEnded
	case s.stmt != nil:
		st := s.stmt
		s.mu.Unlock()
		return st, nil
	}
	m, r := s.m, s.remote
	s.mu.Unlock()
	if r == nil {
		return nil, errNoPlace
	}
	observed, err := r.Place(ctx)
	if err != nil {
		return nil, err
	}
	st := m.Place.Made()
	leftOut := 0
	if observed != nil {
		// What the place's own program says of itself is the place's own word. Its notes
		// are made in its own statement (serve gives them as its made part), and the
		// merge leaves out a made item of the other: so the box would drop them. They
		// are kept as declared (a note is made or declared), which is what they are
		// here, the place's program's own configuration; the box's made members still
		// come from the maker alone.
		o := *observed
		o.Notes = slices.Clone(observed.Notes)
		if len(o.Notes) > maxPlaceNotes {
			// A program that serves more notes than a statement should carry has the
			// rest left out, and the box says so in its own word.
			leftOut = len(o.Notes) - maxPlaceNotes
			o.Notes = o.Notes[:maxPlaceNotes]
		}
		for i := range o.Notes {
			if o.Notes[i].Source == workspace.SourceMade {
				o.Notes[i].Source = workspace.SourceDeclared
			}
		}
		st = workspace.MergePlace(m.Place, o)
	}
	if leftOut > 0 {
		st.Notes = append(slices.Clone(st.Notes), workspace.Note{Source: workspace.SourceMade, Text: fmt.Sprintf("the place's program served %d more notes than the %d a statement carries; they were left out", leftOut, maxPlaceNotes)})
	}
	st.Services = slices.Clone(m.Place.Services)
	st.ProjectText = append(slices.Clone(st.ProjectText), s.projectTexts()...)
	st.Notes = append(st.Notes, s.checkNotes()...)
	st.Notes = append(st.Notes, s.serviceNotes()...)
	st.Notes = append(st.Notes, s.peerNotes()...)
	s.mu.Lock()
	for _, n := range s.ecoNotes {
		st.Notes = append(st.Notes, workspace.Note{Source: workspace.SourceMade, Text: n})
	}
	for _, n := range s.projNotes {
		st.Notes = append(st.Notes, workspace.Note{Source: workspace.SourceMade, Text: n})
	}
	s.mu.Unlock()
	s.mu.Lock()
	missing := s.languageMissing
	s.mu.Unlock()
	if refused := s.srv.rel.refused; len(refused) > 0 && s.child == nil {
		st.Notes = append(st.Notes, workspace.Note{Source: workspace.SourceMade, Text: fmt.Sprintf("the place's program serves tools named as the box's own (%s); they are not relayed", strings.Join(refused, ", "))})
	}
	if missing {
		st.Notes = append(st.Notes, workspace.Note{Source: workspace.SourceMade, Text: "language servers are configured but not offered: this place's program is older than the box and does not serve the language tools"})
	} else if len(s.srv.o.Language.Servers) > 0 {
		st.Notes = append(st.Notes, workspace.Note{Source: workspace.SourceMade, Text: "language servers: a relayed tool's claim comes from the program inside the place, so a start refused there is enforced only by the container"})
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stmt == nil {
		s.stmt = &st
	}
	return s.stmt, nil
}

// livePlace is the session's place when it is made and not ended, else the
// error that says why not.
func (s *session) livePlace() (workspace.Made, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case s.goneErr != nil:
		return workspace.Made{}, s.goneErr
	case !s.made:
		return workspace.Made{}, errNoPlace
	case s.ended:
		return workspace.Made{}, errEnded
	}
	return s.m, nil
}

// madePlace is the session's place when it is made, ended or not.
func (s *session) madePlace() (workspace.Made, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.goneErr != nil {
		return workspace.Made{}, s.goneErr
	}
	if !s.made {
		return workspace.Made{}, errNoPlace
	}
	return s.m, nil
}

// detach takes the place's offering away from the session's tools and returns
// it, for the caller to close.
func (s *session) detach() *connect.Remote {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.remote
	s.remote = nil
	s.pl.detach()
	return r
}

// endWith ends the session's live place: its offering is detached and closed,
// then end (the maker's Return or Abandon) runs on it. It holds endMu across
// that, and checks the place again under it, so a second end waits for the
// first and answers the ended error. A success marks the place ended and
// releases the session's hold. A failure leaves it live, so a call during the
// session can try it again, but the session's end does not: it records the
// failed end (name and error) and leaves the place to the next sweep (see
// settle). Once the session has ended, a return or abandon that gets the lock
// is refused: end settled the place, and a persistent place's hold is gone.
// The maker's call is bounded by the return timeout, so a hung maker cannot
// hold the end forever.
func (s *session) endWith(ctx context.Context, name string, end func(context.Context, string) (workspace.Returned, error)) (agenttool.Result, error) {
	s.endMu.Lock()
	defer s.endMu.Unlock()
	s.mu.Lock()
	closing := s.closing
	s.mu.Unlock()
	if closing {
		return failed(errEnding, nil)
	}
	m, err := s.livePlace()
	if err != nil {
		return failed(err, nil)
	}
	if r := s.detach(); r != nil {
		r.Close()
	}
	// The call is not cut by the caller's cancel (the client's disconnect ends
	// the session's requests), only by the return timeout.
	actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.srv.returnTimeout())
	res, err := end(actx, m.ID)
	cancel()
	if s.child != nil {
		s.childFinished(name, err)
		err = s.peerErr(err)
	}
	var ends []DerivedEnd
	if err == nil && s.child == nil {
		kind := "returned"
		if name == toolAbandon {
			kind = "abandoned"
		}
		ends = s.parentEnded(kind, res)
	}
	if err == nil {
		// A success clears the failed end of an earlier call: the place is ended,
		// so the session's end has nothing left to settle.
		s.mu.Lock()
		s.ended = true
		s.endName, s.endErr = "", nil
		s.mu.Unlock()
		s.srv.forgetChecks(m.ID)
		s.srv.unhold(s.srv.o.Request.Location, s)
	} else {
		s.mu.Lock()
		s.endName, s.endErr = name, err
		s.mu.Unlock()
	}
	out, oerr := s.shapeEnd(name, res, err, ends)
	return s.cleanEnd(out, oerr)
}

// cleanEnd is the result of an end with the place ids of the session's derived
// places taken out, in its text and in the partial result beside an error.
func (s *session) cleanEnd(res agenttool.Result, err error) (agenttool.Result, error) {
	res, err = s.cleanResult(res, err)
	if f, ok := res.Details.(failure); ok && f.Partial != nil {
		f.Partial = json.RawMessage(s.clean(string(f.Partial)))
		res.Details = f
	}
	if res.Task != nil {
		res.Task = s.cleanTask(res.Task)
	}
	return res, err
}

// end is the session's end: the place is settled unless it was returned or
// abandoned, or an end of it failed: then it is not tried again, and the place
// is left to the next sweep (see settle). It holds endMu, so it waits for an
// end in flight. closing is set under the same lock that reads the place, so a
// make that finishes after this either is seen here or settles its own place
// (see makePlace). The hold is released whatever the place's state, which is
// safe: unhold only takes the hold this session holds.
func (s *session) end() error {
	// The embedded places rest first, as the end of a peer's own connection rests its place.
	s.endEmbedded()
	s.endMu.Lock()
	defer s.endMu.Unlock()
	s.mu.Lock()
	s.closing = true
	live := s.made && !s.ended
	m, persist := s.m, s.persist
	s.mu.Unlock()
	s.srv.unhold(s.srv.o.Request.Location, s)
	if !live {
		return nil
	}
	return s.settle(m, persist)
}

// settle ends the place m, which is neither returned nor abandoned: its
// offering is detached and closed, and the hold is released. Then, when an end
// of the place (return or abandon) failed, the maker is not called again: the
// place is left, and settle returns an error that names it, which Close reports.
// That holds for a persistent place too. Otherwise a persistent place is left
// running, and any other is returned; a return that fails is an error, and the
// place stays as it is. The next sweep settles a left place only from a process
// that does not hold it: a maker holds its place while its process lives, so a
// long-lived server's own sweep does not, and a later run's does. The caller
// holds endMu, and settle does nothing when the place was ended in the
// meantime.
func (s *session) settle(m workspace.Made, persist bool) error {
	s.mu.Lock()
	ended, endName, endErr := s.ended, s.endName, s.endErr
	s.mu.Unlock()
	if ended {
		return nil
	}
	if s.child != nil {
		return s.settleChild(m)
	}
	if r := s.detach(); r != nil {
		r.Close()
	}
	s.srv.unhold(s.srv.o.Request.Location, s)
	if endName != "" {
		return fmt.Errorf("the place %s was left after its %s failed (%w); the next sweep settles it", m.ID, endName, endErr)
	}
	if persist {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), s.srv.returnTimeout())
	defer cancel()
	// A parent that holds derived places whose work would be lost is not ended by a
	// transport that closed: no call said to drop them. The place is left for the sweep as
	// a failed end is, and the handles and states are told to whoever closes the server.
	if left := s.peersLeft(ctx); len(left) > 0 {
		s.srv.leave(s, m, left)
		return fmt.Errorf("the place %s was left, not returned: it holds derived places that would be lost (%s); it is kept for %s and then ended with them dropped, or the next sweep settles it", m.ID, strings.Join(left, ", "), s.srv.o.Peers.leftAge())
	}
	ret, err := s.srv.o.Maker.Return(ctx, m.ID)
	if err != nil {
		return fmt.Errorf("the session's place %s was not returned: %w", m.ID, err)
	}
	s.mu.Lock()
	s.ended = true
	s.mu.Unlock()
	s.srv.forgetChecks(m.ID)
	// The place's derived places end with it.
	s.parentEnded("returned", ret)
	return nil
}

// endLeaving is the end of a parent's session that nobody ended: an idle timer's.
// A throwaway place ends as a hang-up of a stdio client ends it (end): idle means
// no request, no stream, no task and no process, so nothing runs in it, and its
// work is returned to the person as at any end. A persistent place is left: no
// return, no abandon, no derived place told its parent is over; its offering is
// closed and the hold released, so the next make finds it. A child's session is
// ended by end too. It holds endMu, as end does.
func (s *session) endLeaving() error {
	s.mu.Lock()
	persist := s.persist
	s.mu.Unlock()
	if s.child != nil || !persist {
		return s.end()
	}
	s.endEmbedded()
	s.endMu.Lock()
	defer s.endMu.Unlock()
	s.mu.Lock()
	s.closing = true
	s.mu.Unlock()
	s.srv.unhold(s.srv.o.Request.Location, s)
	if r := s.detach(); r != nil {
		r.Close()
	}
	return nil
}

// noteEngine keeps the engine of the session that made last, which a test reads.
func (r *Server) noteEngine(e *check.Engine) {
	r.mu.Lock()
	r.lastEngine = e
	r.mu.Unlock()
}
