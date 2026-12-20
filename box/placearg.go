package box

// The place argument (Options.PlaceArgument), experimental: a parent's session whose
// relayed tools take an optional "place", a handle from derive, so that a host whose
// sub-agents share the parent's one connection can send a call to a derived place.
//
// A routed call runs in an EMBEDDED session: a real session made as a peer's connection
// makes its own, never served on a transport. It opens the child through the same registry
// steps a secret's redeem takes (openDerivedWith, picking by handle: no secret is read or
// kept for this, so none can leak), holds the child as any holder does, and ends as a peer's
// connection ends: the place rests and its secret opens it again. The routed call's guard,
// claims and tasks are that session's own.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ChristopherDavenport/agenttool"

	"github.com/ChristopherDavenport/workspace-mcp/internal/bind"
)

const placeKey = "place"

// placeDescription is the argument's description in every relayed tool's schema.
const placeDescription = "A handle from derive (such as p1): the call acts in that derived place instead of this session's own. Focus, not isolation: any handle this session derived may be named."

// withPlaceProperty is t with the optional place property in a copy of its schema. A schema
// that is not an object with properties is left as it was.
func withPlaceProperty(t bind.Tool) bind.Tool {
	if t.Definition == nil {
		return t
	}
	var schema map[string]json.RawMessage
	if json.Unmarshal(t.Definition.Parameters, &schema) != nil || schema == nil {
		return t
	}
	props := map[string]json.RawMessage{}
	if raw, ok := schema["properties"]; ok {
		if json.Unmarshal(raw, &props) != nil || props == nil {
			return t
		}
	}
	prop, _ := json.Marshal(map[string]string{"type": "string", "description": placeDescription})
	props[placeKey] = prop
	raw, err := json.Marshal(props)
	if err != nil {
		return t
	}
	schema["properties"] = raw
	params, err := json.Marshal(schema)
	if err != nil {
		return t
	}
	d := *t.Definition
	d.Parameters = params
	t.Definition = &d
	return t
}

// mentionsPlace says whether the call has a key that is "place" in any case.
func mentionsPlace(c bind.Call) bool {
	var m map[string]json.RawMessage
	if json.Unmarshal(c.Args, &m) != nil {
		return false
	}
	for k := range m {
		if strings.EqualFold(k, placeKey) {
			return true
		}
	}
	return false
}

// withPlaceSubject is the place's claim with the subject place:<handle> added. A claim that
// names nothing stays a claim (empty and non-nil, as noSubjects is). A claim that names no calls
// at all (nil) means the call itself, one call of the claiming tool with its own arguments; the
// policy would read that from the routed call's arguments, which no longer hold place, so it is
// written out here (args are the call's, with the place argument taken out) and the subject goes
// beside it.
func withPlaceSubject(f agenttool.Facts, handle string, args json.RawMessage) agenttool.Facts {
	if f.Calls == nil {
		f.Calls = []agenttool.FactCall{{Args: args}}
	}
	return append1(f, subject("place:"+oneToken(handle)))
}

// route says where the call goes. routed is false for a call that stays in this
// session's own place: no place argument, the option off, or a child's session (which
// refuses the argument as an unknown field, as it always did). With routed true, err is the
// refusal, or tl is the routed session's executor and c the call with the argument taken out.
//
// done must be called once the routed call is over: until then the embedded session is in use.
func (l *lazy) route(ctx context.Context, c bind.Call) (tl *lazy, handle string, out bind.Call, routed bool, done func(), err error) {
	s := l.router
	if s == nil || s.isChild() {
		return nil, "", c, false, func() {}, nil
	}
	handle, args, has, err := splitPlaceArgs(c.Args)
	if err != nil {
		return nil, "", c, true, func() {}, err
	}
	if !has {
		return nil, "", c, false, func() {}, nil
	}
	out = c
	out.Args = args
	es, done, err := s.embedFor(ctx, handle)
	if err != nil {
		return nil, handle, c, true, func() {}, s.cleanErr(err)
	}
	return es.l, handle, out, true, done, nil
}

// resumeAcross finds a task again where it was started: this session's own place first,
// then each embedded one. A task id of one place may be one of another; the first place
// that finds it again has it.
func (l *lazy) resumeAcross(ctx context.Context, tool string, started agenttool.Background) (agenttool.Task, error) {
	t, err := l.resumeHere(ctx, tool, started)
	if err == nil {
		return t, nil
	}
	for _, es := range l.router.embeddedSessions() {
		if t2, err2 := es.l.resumeHere(ctx, tool, started); err2 == nil {
			// What it reads for the parent's client is cleaned as a routed call's is.
			return l.router.cleanTask(t2), nil
		}
	}
	return nil, err
}

// embedded is one entry of a parent's table: ready is closed once the open is over.
type embedded struct {
	ready chan struct{}
	sess  *session
	err   error
	// inflight is the calls using the session now, last when the latest one began or ended, and
	// ending is closed once an idle release has finished: all under the parent's mu.
	inflight int
	last     time.Time
	ending   chan struct{}
}

// isChild says whether this session was opened for a derived place.
func (s *session) isChild() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.child != nil
}

// embeddedSessions are the opened embedded sessions.
func (s *session) embeddedSessions() []*session {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*session
	for _, e := range s.table {
		select {
		case <-e.ready:
			if e.sess != nil {
				out = append(out, e.sess)
			}
		default:
		}
	}
	return out
}

func errNoPlaceHandle(h string) error {
	return fmt.Errorf("no derived place with the handle %q is open to this session", oneToken(h))
}

// checkHandle refuses a handle that does not name a derived place this session may act in:
// unknown or gone, held or brought, or open through another connection.
func (s *session) checkHandle(handle string) error {
	err, drop := s.handleState(handle)
	if drop {
		s.dropEmbedded(handle)
	}
	return err
}

// handleState reads what checkHandle decides and changes nothing: drop says the table's entry
// for the handle is to go. The open path uses it alone, since the entry it would drop is the one
// still opening, and a drop waits for the open to end.
func (s *session) handleState(handle string) (err error, drop bool) {
	if _, err := s.livePlace(); err != nil {
		return err, false
	}
	b := s.book()
	reg := s.srv.peerReg
	reg.mu.Lock()
	c := b.children[handle]
	var state string
	var holder *session
	if c != nil {
		state, holder = c.state, c.holder
	}
	reg.mu.Unlock()
	switch {
	case c == nil || state == peerGone:
		return errNoPlaceHandle(handle), true
	case state == peerHeld || state == peerBrought:
		return fmt.Errorf("the derived place %q is held or brought: its work is done and nothing acts in it", oneToken(handle)), true
	}
	if holder != nil {
		s.mu.Lock()
		e := s.table[handle]
		own := e != nil && (e.sess == nil || e.sess == holder)
		s.mu.Unlock()
		if !own {
			return fmt.Errorf("the derived place %q is open through another connection", oneToken(handle)), false
		}
	}
	return nil, false
}

// embedFor is the embedded session of the handle, opened on first use (which is when a routed
// call's claim is computed: the claim comes from the place's own program, so it cannot be
// computed without the place). Two first calls open it once. done ends this use of it: a session
// with no use, no task and no process for Options.EmbeddedIdle is released (sweepEmbedded).
func (s *session) embedFor(ctx context.Context, handle string) (*session, func(), error) {
	for {
		if err := s.checkHandle(handle); err != nil {
			return nil, nil, err
		}
		s.mu.Lock()
		if s.closing {
			s.mu.Unlock()
			return nil, nil, errEnding
		}
		e := s.table[handle]
		if e != nil && e.ending != nil {
			// An idle release is in progress: the place is let go first, then opened again.
			ending := e.ending
			s.mu.Unlock()
			select {
			case <-ending:
				continue
			case <-ctx.Done():
				return nil, nil, ctx.Err()
			}
		}
		if e != nil {
			e.inflight++
			s.mu.Unlock()
			select {
			case <-e.ready:
			case <-ctx.Done():
				s.useEnded(e)
				return nil, nil, ctx.Err()
			}
			if e.err != nil {
				s.useEnded(e)
				return nil, nil, e.err
			}
			return e.sess, func() { s.useEnded(e) }, nil
		}
		if s.table == nil {
			s.table = map[string]*embedded{}
		}
		e = &embedded{ready: make(chan struct{}), inflight: 1, last: s.srv.clock()}
		s.table[handle] = e
		s.mu.Unlock()
		s.srv.watchEmbedded(s)
		es, err := s.openEmbedded(ctx, handle)
		s.mu.Lock()
		e.sess, e.err = es, err
		if err != nil {
			e.inflight--
			if s.table[handle] == e {
				delete(s.table, handle)
			}
		}
		s.mu.Unlock()
		close(e.ready)
		if err != nil {
			return nil, nil, err
		}
		return es, func() { s.useEnded(e) }, nil
	}
}

// useEnded is the end of one use of an embedded session.
func (s *session) useEnded(e *embedded) {
	s.mu.Lock()
	e.inflight--
	e.last = s.srv.clock()
	s.mu.Unlock()
}

// sweepEmbedded releases the embedded sessions that have been idle for the server's bound: no
// call in use, and no task or process in the place (the notion of activity an HTTP session's idle
// tracking has). A released session ends as a peer's connection ends: its place rests, its
// secret opens it again, and the table's entry goes; the next routed call opens it again.
func (s *session) sweepEmbedded() {
	now := s.srv.clock()
	idle := s.srv.embeddedIdle()
	s.mu.Lock()
	var due []string
	for h, e := range s.table {
		select {
		case <-e.ready:
		default:
			continue
		}
		if e.sess == nil || e.ending != nil || e.inflight > 0 || now.Sub(e.last) < idle {
			continue
		}
		due = append(due, h)
	}
	s.mu.Unlock()
	for _, h := range due {
		s.mu.Lock()
		e := s.table[h]
		if e == nil || e.sess == nil || e.ending != nil || e.inflight > 0 || now.Sub(e.last) < idle || s.table == nil {
			s.mu.Unlock()
			continue
		}
		es := e.sess
		s.mu.Unlock()
		// A task or process counts as work, apart from the parent's lock: it may take its own.
		if es.active() > 0 {
			s.mu.Lock()
			e.last = now
			s.mu.Unlock()
			continue
		}
		s.mu.Lock()
		if s.table[h] != e || e.ending != nil || e.inflight > 0 {
			s.mu.Unlock()
			continue
		}
		e.ending = make(chan struct{})
		s.mu.Unlock()
		s.srv.record(es.end())
		s.mu.Lock()
		if s.table[h] == e {
			delete(s.table, h)
		}
		s.mu.Unlock()
		close(e.ending)
	}
}

// openEmbedded makes the session and opens the child in it, by handle.
func (s *session) openEmbedded(ctx context.Context, handle string) (*session, error) {
	b := s.book()
	reg := s.srv.peerReg
	reg.mu.Lock()
	want := b.children[handle]
	reg.mu.Unlock()
	if want == nil {
		return nil, errNoPlaceHandle(handle)
	}
	if h := s.srv.whileOpening; h != nil {
		h(handle)
	}
	if err := s.srv.beginMake(); err != nil {
		return nil, err
	}
	defer s.srv.ends.Done()
	es, err := s.srv.newSessionFor(false)
	if err != nil {
		return nil, err
	}
	_, err = es.openDerivedWith(ctx, func(*peerRegistry) *child { return want })
	if err != nil {
		_ = es.end()
		if err.Error() == secretOpens {
			// Whatever the state is now says why.
			if cerr, _ := s.handleState(handle); cerr != nil {
				return nil, cerr
			}
			return nil, fmt.Errorf("the derived place %q could not be opened", oneToken(handle))
		}
		return nil, err
	}
	return es, nil
}

// dropEmbedded takes the handle out of the table, after its place was dropped or its parent
// ended: its session is cut off and ended.
func (s *session) dropEmbedded(handle string) {
	s.mu.Lock()
	e := s.table[handle]
	delete(s.table, handle)
	s.mu.Unlock()
	if e == nil {
		return
	}
	<-e.ready
	if e.sess != nil {
		e.sess.markGone(errors.New("this place is over"))
		s.srv.record(e.sess.end())
	}
}

// dropAllEmbedded drops every handle of the table, as dropEmbedded does, and leaves the table open.
func (s *session) dropAllEmbedded() {
	s.mu.Lock()
	hs := make([]string, 0, len(s.table))
	for h := range s.table {
		hs = append(hs, h)
	}
	s.mu.Unlock()
	for _, h := range hs {
		s.dropEmbedded(h)
	}
}

// endEmbedded ends every embedded session as a peer's connection ends: each place rests.
// The table is closed first, so no call opens another.
func (s *session) endEmbedded() {
	s.srv.unwatchEmbedded(s)
	s.mu.Lock()
	t := s.table
	s.table = nil
	s.closing = true
	s.mu.Unlock()
	for _, e := range t {
		<-e.ready
		if e.sess != nil {
			s.srv.record(e.sess.end())
		}
	}
}

// withPlaceKey is the arguments with the place argument put back.
func withPlaceKey(args json.RawMessage, handle string) json.RawMessage {
	var m map[string]json.RawMessage
	if json.Unmarshal(args, &m) != nil || m == nil {
		return args
	}
	h, _ := json.Marshal(handle)
	m[placeKey] = h
	out, err := json.Marshal(m)
	if err != nil {
		return args
	}
	return out
}

// splitPlaceArgs reads the place argument of a call's arguments: the handle, and the arguments
// with it taken out. has is false when there is none. A key that is "place" in another case, a
// value that is not a non-empty string, are errors.
func splitPlaceArgs(raw json.RawMessage) (handle string, rest json.RawMessage, has bool, err error) {
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil || m == nil {
		return "", raw, false, nil
	}
	for k := range m {
		switch {
		case k == placeKey:
			has = true
		case strings.EqualFold(k, placeKey):
			return "", raw, true, fmt.Errorf("argument %q is %q in another case; write it once, as %q", k, placeKey, placeKey)
		}
	}
	if !has {
		return "", raw, false, nil
	}
	if json.Unmarshal(m[placeKey], &handle) != nil || handle == "" {
		return "", raw, true, errors.New("the argument place is a derived place's handle, as a string")
	}
	delete(m, placeKey)
	rest, merr := json.Marshal(m)
	if merr != nil {
		return "", raw, true, merr
	}
	return handle, rest, true, nil
}

// cleanTask is t as the parent's client reads it: every text its state carries, as it changes
// (progress, the final result, an error, a pending question), has the children's place ids taken
// out. Only the text the BOX adds can name a place id (its own sentences, the maker's errors); the
// place's own program never knows the id of its place, so what a relayed tool's task prints is as
// it was, and TaskOutput's bytes (what the work prints) are forwarded untouched.
//
// The wrapper has exactly the optional interfaces the wrapped task has, which agenttool and the
// connect package type-assert on: TaskAnswerer (Answer) and TaskOutput (Output); TaskResumer is a
// tool's, not a task's. A type has no method only some of its values have, so there is a type for
// each combination, chosen by the same assertions. A task the box already wraps is not wrapped again.
func (s *session) cleanTask(t agenttool.Task) agenttool.Task {
	if t == nil {
		return nil
	}
	switch t.(type) {
	case cleanedTask, cleanedAnswerTask, cleanedOutputTask, cleanedAnswerOutputTask:
		if sameCleaner(t, s) {
			return t
		}
	}
	w := &cleanedBase{Task: t, s: s}
	_, answers := t.(agenttool.TaskAnswerer)
	_, output := t.(agenttool.TaskOutput)
	switch {
	case answers && output:
		return cleanedAnswerOutputTask{w}
	case answers:
		return cleanedAnswerTask{w}
	case output:
		return cleanedOutputTask{w}
	}
	return cleanedTask{w}
}

func sameCleaner(t agenttool.Task, s *session) bool {
	switch x := t.(type) {
	case cleanedTask:
		return x.s == s
	case cleanedAnswerTask:
		return x.s == s
	case cleanedOutputTask:
		return x.s == s
	case cleanedAnswerOutputTask:
		return x.s == s
	}
	return false
}

type cleanedBase struct {
	agenttool.Task
	s *session
}

type (
	cleanedTask             struct{ *cleanedBase }
	cleanedAnswerTask       struct{ *cleanedBase }
	cleanedOutputTask       struct{ *cleanedBase }
	cleanedAnswerOutputTask struct{ *cleanedBase }
)

func (a cleanedAnswerTask) Answer(ctx context.Context, key string, ans agenttool.Answer) error {
	return a.Task.(agenttool.TaskAnswerer).Answer(ctx, key, ans)
}

func (o cleanedOutputTask) Output(ctx context.Context, since int64) ([]byte, int64, error) {
	return o.Task.(agenttool.TaskOutput).Output(ctx, since)
}

func (a cleanedAnswerOutputTask) Answer(ctx context.Context, key string, ans agenttool.Answer) error {
	return a.Task.(agenttool.TaskAnswerer).Answer(ctx, key, ans)
}

func (o cleanedAnswerOutputTask) Output(ctx context.Context, since int64) ([]byte, int64, error) {
	return o.Task.(agenttool.TaskOutput).Output(ctx, since)
}

func (c *cleanedBase) State(ctx context.Context) (agenttool.TaskState, error) {
	st, err := c.Task.State(ctx)
	st.Message = c.s.clean(st.Message)
	if st.Result != nil {
		r, _ := c.s.cleanEnd(*st.Result, nil)
		st.Result = &r
	}
	st.Err = c.s.cleanErr(st.Err)
	if st.Questions != nil {
		qs := make(map[string]agenttool.Elicitation, len(st.Questions))
		for k, q := range st.Questions {
			q.Message = c.s.clean(q.Message)
			q.URL = c.s.clean(q.URL)
			if q.Schema != nil {
				q.Schema = json.RawMessage(c.s.clean(string(q.Schema)))
			}
			qs[k] = q
		}
		st.Questions = qs
	}
	return st, c.s.cleanErr(err)
}
