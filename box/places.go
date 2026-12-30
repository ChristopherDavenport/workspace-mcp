package box

// A session has one place and gets it by one of three calls: make (the server's location), derive
// (a snapshot of a place a session holds) or reopen (a place nobody holds). No place belongs to
// another session or place, and the server keeps no list of them. What works on a place by its id
// (the set workspace-mcp/places) is for the harness: an id is a name, not a secret, so a model is
// not offered these tools.
//
// Server.holds says which session has which place. A session holds its place's id from the moment
// it has it until its return or abandon succeeded, or its end settled the place. reopen, drop,
// bring and land claim the id before the maker is called, since the maker's Drop and Rest do not
// ask who holds a place. The same map holds the persistent locations: an id is 12 lowercase hex
// digits, which these tools check, a location is an absolute path, and the placeholder a derive
// holds until the maker names its place is neither, so the three never collide.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/ChristopherDavenport/agenttool"
	workspace "github.com/ChristopherDavenport/agentworkspace"

	"github.com/ChristopherDavenport/workspace-mcp/check"
	"github.com/ChristopherDavenport/workspace-mcp/toolset"
)

const (
	toolDerive  = "derive"
	toolReopen  = "reopen"
	toolBring   = "bring"
	toolLand    = "land"
	toolDrop    = "drop"
	toolDerived = "derived"
)

// defaultMaxDerived is Options.MaxDerived when it is zero.
const defaultMaxDerived = 4

// derivedNote begins the note a maker puts first on a derived place (checkout's Derive), which
// names the place it came from. No answer of this package carries it.
const derivedNote = "derived from place "

// heldNote is what the statement of a derived place, and its return, say of its work.
const heldNote = "this place's return holds its work: nothing lands in the person's repository until it is brought or landed"

// release gives up what the session holds for its place: the persistent location and the id.
func (s *session) release() {
	s.mu.Lock()
	id := s.m.ID
	s.mu.Unlock()
	s.srv.unhold(s, s.srv.o.Request.Location, id)
}

func heldError(id string) error {
	return withReason(ReasonInUse, fmt.Errorf("a session holds the place %s", id))
}

// checkID refuses what is not a place id, so that nothing else is ever held under one.
func checkID(id string) error {
	if !placeIDRE.MatchString(id) {
		return errors.New("a place id is 12 lowercase hex digits")
	}
	return nil
}

// begin starts a make, derive or reopen: the server counts it, so that Close waits for it, and
// the session's one place is taken. done ends the count.
func (s *session) begin() (done func(), err error) {
	if err := s.srv.beginMake(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	busy := s.making
	s.making = true
	s.mu.Unlock()
	if busy {
		s.srv.ends.Done()
		return nil, errMadeAlready
	}
	return s.srv.ends.Done, nil
}

// giveUp ends a failed make, derive or reopen. The place id, when there is one, is undone (nil
// undo lets go of it) and the holds are released, and the session may try again, unless the undo
// failed: then a place is left behind, and the session gets no other.
func (s *session) giveUp(ctx context.Context, id string, undo func(context.Context, string) error, cause error, partial json.RawMessage) (agenttool.Result, error) {
	var err error
	if undo != nil && id != "" {
		uctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.srv.returnTimeout())
		err = undo(uctx, id)
		cancel()
	}
	s.srv.unhold(s, s.srv.o.Request.Location, id)
	if err != nil {
		// Close reports the place left behind, whether or not the call's answer reaches anyone.
		s.srv.record(fmt.Errorf("the place %s was left behind: %w", id, err))
		return failed(fmt.Errorf("%w; the place %s could not be undone, so it is left behind and this session makes no other place: %w", cause, id, err), partial)
	}
	s.mu.Lock()
	s.making = false
	s.mu.Unlock()
	return failed(cause, partial)
}

// arrival is a place a session has got, and what differs between the calls that got it.
type arrival struct {
	made     workspace.Made
	found    bool // the place was there before: what was recorded of it is read
	rests    bool // it rests at the session's end: a derived or reopened place
	persist  bool
	mode     workspace.MakeMode
	svcNotes []string
	undo     func(context.Context, string) error // what a failure does with the place; nil lets go of it
}

// arrive gives the session the place it got, whose id it holds: it starts the place's offering,
// connects and checks its tools, settles the place at once if the session ended meanwhile,
// reads its checks and project file, and answers the place, found and its statement.
func (s *session) arrive(ctx context.Context, a arrival) (agenttool.Result, error) {
	made := a.made
	made.Workdir = normWorkdir(made.Workdir)
	if a.rests {
		made.Notes = slices.DeleteFunc(slices.Clone(made.Notes), func(n string) bool { return strings.HasPrefix(n, derivedNote) })
	}
	remote, err := s.start(ctx, made)
	if err != nil {
		return s.giveUp(ctx, made.ID, a.undo, err, nil)
	}
	s.mu.Lock()
	s.svcNotes = a.svcNotes
	s.made, s.m, s.persist, s.rests, s.remote = true, made, a.persist, a.rests, remote
	late := s.closing
	s.mu.Unlock()
	if late {
		// The session ended while its place was got: nothing else will end it.
		s.endMu.Lock()
		err := s.settle(made, a.persist)
		s.endMu.Unlock()
		s.srv.record(err)
		return failed(errors.New("the session ended while its place was made, so the place was settled"), nil)
	}
	configured := s.engineNames()
	if !a.found {
		// A place just made has no record: one left under its id is not its own.
		s.srv.forgetChecks(made.ID)
	}
	ds := s.deriveChecks(ctx, made, a.found)
	s.projectFile(ctx, made, a.found, a.mode, ds, configured)
	s.srv.noteEngine(s.engine)
	// The place is made and attached, so the answer is success. A statement that cannot be read
	// now is not cached: the place resource reads it again.
	st, err := s.statement(ctx)
	if err != nil {
		return done(map[string]any{"made": made, "found": a.found}, nil)
	}
	return done(map[string]any{"made": made, "found": a.found, "place": st}, nil)
}

// need is the maker's optional interface T, or the refusal that names what it cannot do.
func need[T any](m workspace.Maker, what string) (T, error) {
	v, ok := m.(T)
	if !ok {
		return v, withReason(ReasonNotServed, fmt.Errorf("this server's maker does not support %s", what))
	}
	return v, nil
}

// derive gets the session a new place from a snapshot of the place from, in the group g names
// and in no other: its source's is not its own.
func (s *session) derive(ctx context.Context, from string, g groupArgs) (agenttool.Result, error) {
	maker := s.srv.o.Maker
	d, err := need[workspace.Deriver](maker, "deriving a place")
	if err != nil {
		return failed(err, nil)
	}
	pp, err := need[workspace.PeerPlaces](maker, "resting and dropping a derived place")
	if err == nil {
		err = checkID(from)
	}
	var group *workspace.PlaceGroup
	if err == nil {
		group, err = g.request(s.srv.o.Allow)
	}
	if err != nil {
		return failed(err, nil)
	}
	done, err := s.begin()
	if err != nil {
		return failed(err, nil)
	}
	defer done()
	drop := func(ctx context.Context, id string) error {
		_, err := pp.Drop(ctx, id)
		if err == nil {
			s.srv.forgetChecks(id)
		}
		return err
	}
	if !s.srv.inSession(from) {
		return s.giveUp(ctx, "", drop, withReason(ReasonNotDerivable, fmt.Errorf("no session holds the place %s, so nothing is derived from it", from)), nil)
	}
	// A slot is held before the maker is asked, so that two derives at once do not pass the cap.
	slot := fmt.Sprintf("derive %p", s)
	if err := s.srv.hold(slot, s, true); err != nil {
		return s.giveUp(ctx, "", drop, err, nil)
	}
	// The source's record (its derived checks and project file, as read from the person's
	// tree) is the derived place's too; with none, the derived place has none either. It is
	// taken before the maker is asked: a source that ends meanwhile forgets it.
	rec, kept := s.srv.keptChecks(from)
	made, err := d.Derive(ctx, from, workspace.DeriveRequest{Group: group})
	if err != nil {
		s.srv.unhold(s, slot)
		return s.giveUp(ctx, "", drop, deriveError(err), nil)
	}
	if err := s.srv.rekey(slot, made.ID, s); err != nil {
		return s.giveUp(ctx, made.ID, drop, err, nil)
	}
	if kept {
		s.srv.storeKept(made.ID, rec)
	}
	return s.arrive(ctx, arrival{made: made, found: true, rests: true, undo: drop})
}

// deriveError is a derive's error in the harness's terms.
func deriveError(err error) error {
	if text, ok := check.ServiceSentences(err, nil, false); ok {
		if strings.Contains(text, "too many services are held by this box") {
			text += "; no place was derived"
		}
		return &safeError{text, err}
	}
	switch {
	case errors.Is(err, workspace.ErrTooManyPlaces):
		return withReason(ReasonCap, errors.New("the maker holds as many places as it may: end one, and derive again"))
	case errors.Is(err, workspace.ErrWider):
		return withReason(ReasonNotDerivable, errors.New("the derived place may not be wider than its source"))
	case errors.Is(err, workspace.ErrNotDerivable):
		return withReason(ReasonNotDerivable, errors.New("the place cannot be derived from (it is in mode rw, not running, or made before pins were kept)"))
	case errors.Is(err, workspace.ErrPlaceGone):
		return withReason(ReasonGone, errors.New("the place is over"))
	}
	return err
}

// reopen gets the session the place id, which nobody holds.
func (s *session) reopen(ctx context.Context, id string) (agenttool.Result, error) {
	pp, err := need[workspace.PeerPlaces](s.srv.o.Maker, "reopening a place")
	if err == nil {
		err = checkID(id)
	}
	if err != nil {
		return failed(err, nil)
	}
	done, err := s.begin()
	if err != nil {
		return failed(err, nil)
	}
	defer done()
	if err := s.srv.hold(id, s, true); err != nil {
		return s.giveUp(ctx, "", pp.Rest, err, nil)
	}
	made, err := pp.Reopen(ctx, id)
	if err != nil {
		s.srv.unhold(s, id)
		return s.giveUp(ctx, "", pp.Rest, reopenError(err), nil)
	}
	return s.arrive(ctx, arrival{made: made, found: true, rests: true, undo: pp.Rest})
}

func reopenError(err error) error {
	switch {
	case errors.Is(err, workspace.ErrPlaceGone):
		return withReason(ReasonGone, fmt.Errorf("the place is over: %w", err))
	case errors.Is(err, workspace.ErrNotResting):
		return withReason(ReasonInUse, fmt.Errorf("the place cannot be opened: %w", err))
	}
	if text, ok := check.ServiceSentences(err, nil, false); ok {
		return &safeError{"the place could not be opened again: " + text, err}
	}
	return fmt.Errorf("the place could not be opened again: %w", err)
}

// claimed runs f on the place id, which no session holds, holding it meanwhile. Close waits for it.
func (s *session) claimed(id string, f func() (agenttool.Result, error)) (agenttool.Result, error) {
	if err := checkID(id); err != nil {
		return failed(err, nil)
	}
	if err := s.srv.beginMake(); err != nil {
		return failed(err, nil)
	}
	defer s.srv.ends.Done()
	if err := s.srv.hold(id, s, false); err != nil {
		return failed(err, nil)
	}
	defer s.srv.unhold(s, id)
	return f()
}

// gone is err as the harness is told it, when the maker says the place is over.
func gone(err error) error {
	if errors.Is(err, workspace.ErrPlaceGone) {
		return withReason(ReasonGone, err)
	}
	return err
}

// bring writes the held work of from into the session's place, under the name as.
func (s *session) bring(ctx context.Context, from, as string) (agenttool.Result, error) {
	b, err := need[workspace.BringerAs](s.srv.o.Maker, "bringing held work")
	if err != nil {
		return failed(err, nil)
	}
	m, err := s.livePlace()
	if err != nil {
		return failed(err, nil)
	}
	return s.claimed(from, func() (agenttool.Result, error) {
		brought, err := b.BringAs(ctx, m.ID, from, as)
		if err != nil {
			return failed(gone(err), nil)
		}
		s.srv.forgetChecks(from)
		return done(brought, nil)
	})
}

// land lands the held work of the place id in the person's repository.
func (s *session) land(ctx context.Context, id string) (agenttool.Result, error) {
	l, err := need[workspace.HeldLander](s.srv.o.Maker, "landing held work")
	if err != nil {
		return failed(err, nil)
	}
	return s.claimed(id, func() (agenttool.Result, error) {
		ret, err := l.LandHeld(ctx, id)
		if err != nil {
			return failed(gone(err), partialOf(ret))
		}
		s.srv.forgetChecks(id)
		return done(ret, nil)
	})
}

// drop ends the place id, which nobody holds, with its work.
func (s *session) drop(ctx context.Context, id string) (agenttool.Result, error) {
	pp, err := need[workspace.PeerPlaces](s.srv.o.Maker, "dropping a place")
	if err != nil {
		return failed(err, nil)
	}
	return s.claimed(id, func() (agenttool.Result, error) {
		d, err := pp.Drop(ctx, id)
		if err != nil {
			return failed(gone(err), nil)
		}
		s.srv.forgetChecks(id)
		return done(d, nil)
	})
}

// derived lists the places derived from the place of, as the maker has them.
func (s *session) derived(ctx context.Context, of string) (agenttool.Result, error) {
	pp, err := need[workspace.PeerPlaces](s.srv.o.Maker, "listing derived places")
	if err == nil {
		err = checkID(of)
	}
	if err != nil {
		return failed(err, nil)
	}
	list, err := pp.Derived(ctx, of)
	if err != nil {
		return failed(gone(err), nil)
	}
	if list == nil {
		list = []workspace.DerivedChild{}
	}
	return done(map[string]any{"derived": list}, nil)
}

type deriveArgs struct {
	From   string `json:"from" desc:"The id of a place a session of this server holds"`
	Group  string `json:"group,omitempty" desc:"Put the new place in this group, as make's group does. A place derived from a member is in no group without it"`
	Member string `json:"member,omitempty" desc:"With group: the new place's own name in it"`
	Stamp  string `json:"stamp,omitempty" desc:"Set by the harness; leave it out"`
}

type placeArgs struct {
	Place string `json:"place" desc:"The place's id"`
	Stamp string `json:"stamp,omitempty" desc:"Set by the harness; leave it out"`
}

type bringArgs struct {
	From  string `json:"from" desc:"The id of a returned place, whose work is held"`
	As    string `json:"as" desc:"The name its branches arrive under, refs/heads/brought/<as>/<branch>: lowercase letters, digits and hyphens, at most 32"`
	Stamp string `json:"stamp,omitempty" desc:"Set by the harness; leave it out"`
}

type derivedArgs struct {
	Of    string `json:"of" desc:"The id of the place they were derived from"`
	Stamp string `json:"stamp,omitempty" desc:"Set by the harness; leave it out"`
}

// placesSet is the session's places set, for the harness.
func (s *session) placesSet() toolset.Builder {
	// claim is what a call names: the tool, and the place it takes the id of.
	claim := func(name, id string) agenttool.Facts {
		if !placeIDRE.MatchString(id) {
			id = "none"
		}
		return agenttool.Facts{Calls: []agenttool.FactCall{subject("place:" + id), subject("places:" + name)}}
	}
	return func(toolset.Env) (toolset.Set, error) {
		return toolset.Set{
			ID:       PlacesSetID,
			Version:  PlacesSetVersion,
			Harness:  true,
			ReadOnly: []string{toolDerived},
			Tools: []agenttool.Tool{
				tool(toolDerive,
					"Make the session's place a new one from a snapshot of a running place, held by another session: a copy, never wider than its source, whose work reaches another place only when it is brought, or the person's repository when it is landed. Answers as make does. A session has one place.",
					func(ctx context.Context, a deriveArgs) (agenttool.Result, error) {
						return s.derive(ctx, a.From, groupArgs{a.Group, a.Member})
					},
					func(a deriveArgs) agenttool.Facts {
						f := claim(toolDerive, a.From)
						f.Calls = append(f.Calls, groupArgs{a.Group, a.Member}.facts()...)
						return f
					}),
				tool(toolReopen,
					"Make the session's place one that exists and that no session holds: a derived place at rest. Answers as make does. A session has one place.",
					func(ctx context.Context, a placeArgs) (agenttool.Result, error) { return s.reopen(ctx, a.Place) },
					func(a placeArgs) agenttool.Facts { return claim(toolReopen, a.Place) }),
				tool(toolBring,
					"Bring the held work of a returned place into this session's place, as branches brought/<as>/<branch> in its repositories, and end that place. Merging them is yours, with git. It answers the repositories, their refs and oids.",
					func(ctx context.Context, a bringArgs) (agenttool.Result, error) { return s.bring(ctx, a.From, a.As) },
					func(a bringArgs) agenttool.Facts { return claim(toolBring, a.From) }),
				tool(toolLand,
					"Land a returned place's held work in the person's repository now, on branches, and end the place. No session may hold it.",
					func(ctx context.Context, a placeArgs) (agenttool.Result, error) { return s.land(ctx, a.Place) },
					func(a placeArgs) agenttool.Facts { return claim(toolLand, a.Place) }),
				tool(toolDrop,
					"End a place that no session holds, with its work. It answers what was ended.",
					func(ctx context.Context, a placeArgs) (agenttool.Result, error) { return s.drop(ctx, a.Place) },
					func(a placeArgs) agenttool.Facts { return claim(toolDrop, a.Place) }),
				tool(toolDerived,
					"List the places derived from a place: each one's id, state and, for a held one, the heads it holds.",
					func(ctx context.Context, a derivedArgs) (agenttool.Result, error) { return s.derived(ctx, a.Of) },
					func(a derivedArgs) agenttool.Facts { return claim(toolDerived, a.Of) }),
				s.sweepTool(),
			},
		}, nil
	}
}
