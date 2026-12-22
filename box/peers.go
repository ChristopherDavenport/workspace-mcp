package box

// Machine 2, a peer's place (agentworkspace's docs/proposals/behaviours.md): a
// parent's session derives a place for a peer; the peer's own session opens it with
// a token of the harness's making; its work reaches the parent only when the parent
// brings it.
//
// The parent holds a handle and nothing else of the child: never its place id, and no
// tool takes a handle and returns a file. The harness makes the token and sends derive
// only its SHA-256 (the verifier), kept as the hash that maps to the child; the server
// never holds a token. One server process holds the parent and its children, so a
// token is presented at the server that made the place.
//
// derive and drop are harness tools (the place set, which a harness hides from its
// model beside make and return). bring and derived are the model's (the peer set).

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ChristopherDavenport/agenttool"
	workspace "github.com/ChristopherDavenport/agentworkspace"

	"github.com/ChristopherDavenport/workspace-mcp/check"
	"github.com/ChristopherDavenport/workspace-mcp/toolset"
)

// PeerSetID and PeerSetVersion identify the peer set: bring and derived, offered to
// the model when the maker keeps a peer's places.
const (
	PeerSetID      = "workspace-mcp/peer"
	PeerSetVersion = "1"
)

const (
	toolDerive  = "derive"
	toolDrop    = "drop"
	toolReissue = "reissue"
	toolBring   = "bring"
	toolDerived = "derived"
)

// The defaults of Peers.
const (
	defaultPeersMax      = 4
	defaultOfferedMaxAge = 10 * time.Minute
	// maxEnded bounds the handles of a parent that are over and still told of.
	maxEnded = 32
)

// Peers are the bounds of a parent's derived places.
type Peers struct {
	// Max is how many derived places a parent holds at once (offered, working or
	// resting); zero is 4.
	Max int
	// OfferedMaxAge is how long a derived place waits to be opened before it is
	// dropped; zero is ten minutes.
	OfferedMaxAge time.Duration
	// LeftMaxAge is how long a non-persistent parent place left at its session's close
	// with live peers is kept before the server ends it with its peers dropped; zero is
	// an hour. A persistent place is unaffected: its next session adopts the peers.
	LeftMaxAge time.Duration
	// Now is the clock the bound is read on; nil is time.Now, with a timer that drops
	// an unopened place when it passes. A test gives its own, and nothing drops by itself.
	Now func() time.Time
}

func (p Peers) max() int {
	if p.Max > 0 {
		return p.Max
	}
	return defaultPeersMax
}

func (p Peers) age() time.Duration {
	if p.OfferedMaxAge > 0 {
		return p.OfferedMaxAge
	}
	return defaultOfferedMaxAge
}

func (p Peers) leftAge() time.Duration {
	if p.LeftMaxAge > 0 {
		return p.LeftMaxAge
	}
	return time.Hour
}

func (p Peers) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

// The states a handle is in, as the parent is told.
const (
	peerOffered = "offered"
	peerWorking = "working"
	peerResting = "resting"
	peerHeld    = "held"
	peerBrought = "brought"
	peerGone    = "gone"
	secretOpens = "this token opens nothing"
)

// peerMaker is what a maker needs to keep a peer's places.
type peerMaker struct {
	derive workspace.Deriver
	places workspace.PeerPlaces
	bring  workspace.BringerAs
	namer  workspace.TreeNamer // optional
}

func newPeerMaker(m workspace.Maker) (peerMaker, bool) {
	d, okD := m.(workspace.Deriver)
	p, okP := m.(workspace.PeerPlaces)
	b, okB := m.(workspace.BringerAs)
	if !okD || !okP || !okB {
		return peerMaker{}, false
	}
	n, _ := m.(workspace.TreeNamer)
	return peerMaker{derive: d, places: p, bring: b, namer: n}, true
}

// child is one derived place, as the server knows it. Its place id is never in a
// result the parent's session sees.
type child struct {
	reg    *peerRegistry // the server's: set once
	parent *session      // the session whose place this is derived from; a session that takes the place over adopts it (under reg.mu)
	handle string
	id     string
	made   workspace.Made // as Derive made it: the statement of its first opening
	hash   [sha256.Size]byte

	// The rest is under peerRegistry.mu.
	state     string // offered, working, resting, held, brought or gone
	reason    string // how a gone place ended
	opened    bool   // a session opened it once
	holder    *session
	derivedAt time.Time
	timer     *time.Timer
	hasSecret bool
}

// peerRegistry is the server's: the secrets, by hash, and the children.
type peerRegistry struct {
	left    []*leftPlace // the non-persistent parents left with live peers
	mu      sync.Mutex
	secrets map[[sha256.Size]byte]*child
	all     map[*child]struct{}
}

func newPeerRegistry() *peerRegistry {
	return &peerRegistry{secrets: map[[sha256.Size]byte]*child{}, all: map[*child]struct{}{}}
}

// knowsToken says whether a derived place the server holds has the verifier sum: one
// map read. It says nothing of the place's state; opening it decides that.
func (s *Server) knowsToken(sum [sha256.Size]byte) bool {
	reg := s.peerReg
	reg.mu.Lock()
	defer reg.mu.Unlock()
	c := reg.secrets[sum]
	return c != nil && c.id != ""
}

// forget takes the child's verifier out; the caller holds r.mu.
func (r *peerRegistry) forget(c *child) {
	if c.hasSecret {
		delete(r.secrets, c.hash)
		c.hasSecret = false
	}
	if c.timer != nil {
		c.timer.Stop()
		c.timer = nil
	}
}

// parentOf is the session that holds the child's parent place now.
func (r *peerRegistry) parentOf(c *child) *session {
	r.mu.Lock()
	defer r.mu.Unlock()
	return c.parent
}

// move sets the child's state to to, only from one of from and never out of gone; the
// caller holds r.mu. It says whether it did.
func (r *peerRegistry) move(c *child, to string, from ...string) bool {
	if c.state == peerGone || !slices.Contains(from, c.state) {
		return false
	}
	c.state = to
	return true
}

// transition is move under the lock.
func (r *peerRegistry) transition(c *child, to string, from ...string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.move(c, to, from...)
}

// maxDerives is the most places a parent's session derives in all, ended ones included.
const maxDerives = 256

// book is a parent session's record of its handles.
type book struct {
	// next is the number of the last handle given, by this session or by one before it
	// that held the same persistent place; derived counts this session's derives alone,
	// which is what maxDerives bounds.
	next     int
	derived  int
	children map[string]*child
	order    []string
	ended    []string // the handles of gone children, oldest first
	// unchecked are the children the record names that this session could not check, since
	// the maker could not list the place's derived places: not in children, and written
	// through (snapshot) for a later session.
	unchecked []keptPeer
}

func (s *session) book() *book {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.peers == nil {
		s.peers = &book{children: map[string]*child{}}
	}
	return s.peers
}

// peerErr is an error of a peer's place as the model is told it: the place ids and
// the parent's are not in it.
func (s *session) peerErr(err error) error {
	var pe *workspace.ParentEndedError
	switch {
	case errors.As(err, &pe):
		return fmt.Errorf("the parent place ended (%s), so this place is over", pe.Kind)
	case errors.Is(err, workspace.ErrPlaceGone):
		return errors.New("this place is over")
	}
	return err
}

// clean takes the place ids of the session's children out of text, so that nothing
// a maker said names one.
func (s *session) clean(text string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Every id the session was ever issued, whether its handle is still in the book or
	// not: what a maker says of a place that ended long ago names it too.
	for id, handle := range s.issued {
		text = strings.ReplaceAll(text, id, handle)
	}
	return text
}

// cleanErr is err with the children's place ids taken out of its text.
func (s *session) cleanErr(err error) error {
	if err == nil {
		return nil
	}
	if t := s.clean(err.Error()); t != err.Error() {
		return &cleanedError{msg: t, err: err}
	}
	return err
}

// cleanedError says the cleaned text and unwraps to the error it was made of, so that
// errors.Is and errors.As still find what a caller asks of it; only Error() is cleaned.
type cleanedError struct {
	msg string
	err error
}

func (e *cleanedError) Error() string { return e.msg }
func (e *cleanedError) Unwrap() error { return e.err }

// cleanResult is res with the children's place ids taken out of its text.
func (s *session) cleanResult(res agenttool.Result, err error) (agenttool.Result, error) {
	res.Output.Text = s.clean(res.Output.Text)
	return res, s.cleanErr(err)
}

// --- derive and drop: the harness's ---

// DeriveResult is what derive answers: the harness's. It holds no credential, no
// hash of one and no path: the holder made the token and sent only its hash.
type DeriveResult struct {
	// Handle is short and public: it means something only inside the parent's session.
	Handle string `json:"handle"`
	// Tree names the tree the place was taken from.
	Tree []workspace.RepoTree `json:"tree,omitempty"`
	// OfferedFor is how long the place waits to be opened.
	OfferedFor string `json:"offered_for"`
	// Connect says where a peer's harness connects, when the server listens (SetConnect).
	Connect *ConnectInfo `json:"connect,omitempty"`
}

type deriveArgs struct {
	Verifier string `json:"verifier" desc:"The lowercase hex SHA-256 (64 characters) of a token the harness made for this place and keeps; not the hash of an empty token, and not one another derived place has. The place opens only for a connection that presents that token as its bearer"`
	Stamp    string `json:"stamp,omitempty" desc:"Set by the harness; leave it out"`
}

// The fixed refusals of a verifier: none echoes the request.
const (
	verifierMalformed = "the verifier must be 64 lowercase hex characters"
	verifierEmpty     = "the verifier must not be the hash of an empty token"
	verifierTaken     = "this verifier is already in use by another derived place"
)

// emptyTokenHash is the SHA-256 of the empty string.
var emptyTokenHash = sha256.Sum256(nil)

// parseVerifier reads a verifier: 64 lowercase hex characters, not the empty string's hash.
func parseVerifier(v string) ([sha256.Size]byte, error) {
	var h [sha256.Size]byte
	if len(v) != 2*sha256.Size {
		return h, withReason(ReasonVerifierMalformed, errors.New(verifierMalformed))
	}
	for i := 0; i < len(v); i++ {
		if c := v[i]; !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return h, withReason(ReasonVerifierMalformed, errors.New(verifierMalformed))
		}
	}
	if _, err := hex.Decode(h[:], []byte(v)); err != nil {
		return h, withReason(ReasonVerifierMalformed, errors.New(verifierMalformed))
	}
	if h == emptyTokenHash {
		return h, withReason(ReasonVerifierEmpty, errors.New(verifierEmpty))
	}
	return h, nil
}

type dropArgs struct {
	Handle string `json:"handle" desc:"The derived place's handle, from derive"`
	Stamp  string `json:"stamp,omitempty" desc:"Set by the harness; leave it out"`
}

func (s *session) deriveTool() agenttool.Tool {
	return tool(toolDerive,
		"Derive a place for a peer from this session's place as it stands: a copy that the peer works in, whose work reaches this place only when it is brought. The harness makes a token for the place, keeps it, and sends here only its verifier (the SHA-256 of the token, in lowercase hex); the place opens for a new connection to this server that presents the token as its bearer, and for no other. It answers a handle and the tree the copy was taken from. A derived place derives nothing, and is never wider than this one.",
		func(ctx context.Context, a deriveArgs) (agenttool.Result, error) {
			return s.cleanResult(s.derive(ctx, a.Verifier))
		},
		func(deriveArgs) agenttool.Facts {
			f := s.claim(noArgs{})
			return append1(f, subject("peer:derive"))
		})
}

// reissueArgs are reissue's arguments: the child's handle and the verifier of its new token.
type reissueArgs struct {
	Handle   string `json:"handle" desc:"The derived place's handle, from derive"`
	Verifier string `json:"verifier" desc:"The lowercase hex SHA-256 (64 characters) of the new token the harness made for this place: not the hash of an empty token, and not one another derived place has"`
	Stamp    string `json:"stamp,omitempty" desc:"Set by the harness; leave it out"`
}

// ReissueResult is what reissue answers: the handle and the place's state, nothing else.
type ReissueResult struct {
	Handle string `json:"handle"`
	State  string `json:"state"`
}

// The fixed refusals of reissue (the verifier's are derive's).
const (
	reissueHeld  = "this derived place is held: a session has it open, or its work waits to be brought, so it cannot be reissued"
	reissueKept  = "this derived place is kept by the maker and this process cannot open it, so it cannot be reissued: drop it"
	reissueGone  = "this derived place is over, so it cannot be reissued"
	reissueWrite = "the record of the derived places could not be written, so nothing was changed"
	deriveWrite  = "the record of the derived places could not be written, so no place was derived"
)

func (s *session) reissueTool() agenttool.Tool {
	return tool(toolReissue,
		"Give a derived place of this session a new token, by its handle: the harness made the token, keeps it, and sends here only its verifier (the SHA-256 of the token, in lowercase hex). The old token opens nothing from then on. Allowed while the place is offered or resting; refused while a session holds it and once it is over. It answers the handle and the place's state.",
		func(ctx context.Context, a reissueArgs) (agenttool.Result, error) {
			return s.cleanResult(s.reissue(a.Handle, a.Verifier))
		},
		func(a reissueArgs) agenttool.Facts {
			f := s.claim(noArgs{})
			return append1(f, subject("peer:reissue:"+oneToken(a.Handle)))
		})
}

// reissue replaces the verifier of the child with the handle, among this session's own
// children only. Where the parent's children are recorded the record is written first, with
// the new verifier, and memory changes only if that succeeded; the state check, the write
// and the change are one step under the registry's lock, the lock an open of the place
// takes, so an open that came first makes the reissue refuse and a reissue that came first
// makes the old token open nothing.
func (s *session) reissue(handle, verifier string) (agenttool.Result, error) {
	hash, err := parseVerifier(verifier)
	if err != nil {
		return failed(err, nil)
	}
	r := s.srv
	reg := r.peerReg
	path, persist := r.keptTarget(s)
	if persist {
		// The record's lock comes before the registry's, as persistPeers takes them.
		r.peersFileMu.Lock()
		defer r.peersFileMu.Unlock()
	}
	b := s.book()
	st := s.recordState()
	reg.mu.Lock()
	defer reg.mu.Unlock()
	c, ok := b.children[handle]
	if !ok || c.id == "" {
		return failed(unknownHandle(handle), nil)
	}
	switch {
	case c.state == peerGone:
		return failed(withReason(ReasonGone, errors.New(reissueGone)), nil)
	case c.state == peerBrought:
		return failed(withReason(ReasonBrought, errors.New(reissueGone)), nil)
	case c.state == peerHeld:
		return failed(withReason(ReasonHeld, errors.New(reissueHeld)), nil)
	case c.state == peerKept:
		return failed(withReason(ReasonKept, errors.New(reissueKept)), nil)
	case c.holder != nil || c.state == peerWorking:
		return failed(withReason(ReasonInUse, errors.New(reissueHeld)), nil)
	case c.state != peerOffered && c.state != peerResting:
		return failed(withReason(ReasonHeld, errors.New(reissueHeld)), nil)
	}
	if _, taken := reg.secrets[hash]; taken {
		return failed(withReason(ReasonVerifierTaken, errors.New(verifierTaken)), nil)
	}
	if persist {
		if r.writeRecord(path, r.snapshot(st, c, hash)) != nil {
			return failed(withReason(ReasonRecordWriteFailed, errors.New(reissueWrite)), nil)
		}
	}
	if c.hasSecret {
		delete(reg.secrets, c.hash)
	}
	c.hash, c.hasSecret = hash, true
	reg.secrets[hash] = c
	return done(ReissueResult{Handle: c.handle, State: c.state}, nil)
}

func (s *session) dropTool() agenttool.Tool {
	return tool(toolDrop,
		"Drop a derived place by its handle, in whatever state it is: a working peer is stopped (its next call is refused, saying this place's parent dropped it), a held place's heads are dropped. It answers what was ended.",
		func(ctx context.Context, a dropArgs) (agenttool.Result, error) {
			return s.cleanResult(s.drop(ctx, a.Handle))
		},
		func(a dropArgs) agenttool.Facts {
			f := s.claim(noArgs{})
			return append1(f, subject("peer:drop:"+oneToken(a.Handle)))
		})
}

// append1 adds a subject to a claim: the claim is never empty, before a place is made
// as after, and the call itself says why it cannot run.
func append1(f agenttool.Facts, c agenttool.FactCall) agenttool.Facts {
	f.Calls = append(slices.Clone(f.Calls), c)
	return f
}

// oneToken is a handle as it goes into a subject: letters and digits, at most 16.
func oneToken(h string) string {
	var b strings.Builder
	for _, r := range h {
		if b.Len() >= 16 {
			break
		}
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "none"
	}
	return b.String()
}

// peers is the maker's peer interfaces, or the refusal that says it keeps none.
func (s *session) peerMaker() (peerMaker, error) {
	pm, ok := newPeerMaker(s.srv.o.Maker)
	if !ok {
		return peerMaker{}, withReason(ReasonNotServed, errors.New("this server's maker keeps no peers' places: derive is not available"))
	}
	return pm, nil
}

// derive makes a derived place of the session's place.
func (s *session) derive(ctx context.Context, verifier string) (agenttool.Result, error) {
	hash, err := parseVerifier(verifier)
	if err != nil {
		return failed(err, nil)
	}
	pm, err := s.peerMaker()
	if err != nil {
		return failed(err, nil)
	}
	m, err := s.livePlace()
	if err != nil {
		return failed(err, nil)
	}
	if s.child != nil {
		return failed(withReason(ReasonNotDerivable, errors.New("a derived place derives nothing")), nil)
	}
	reg := s.srv.peerReg
	s.srv.expireOffered(ctx)
	b := s.book()
	// A slot is taken before the maker is asked, so two derives at once do not pass the cap.
	reg.mu.Lock()
	if b.derived >= maxDerives {
		reg.mu.Unlock()
		return failed(withReason(ReasonCap, fmt.Errorf("this session has derived %d places, the most it may in all: end the session and make another", maxDerives)), nil)
	}
	// A place holds a slot until it is over or brought: an offered, a working, a resting
	// and a held one (whose work waits for bring or drop).
	var holding []string
	for _, h := range b.order {
		if c := b.children[h]; c != nil && (c.state == peerOffered || c.state == peerWorking || c.state == peerResting || c.state == peerHeld || c.state == peerKept) {
			holding = append(holding, h+" "+c.state)
		}
	}
	if len(holding) >= s.srv.o.Peers.max() {
		reg.mu.Unlock()
		return failed(withReason(ReasonCap, fmt.Errorf("this place already holds %d derived places, the most it may (%s): bring a held one, or drop one", len(holding), strings.Join(holding, ", "))), nil)
	}
	// The verifier is held at once, with no place id yet (such a child opens for no
	// one), so two derives of one verifier at once cannot both pass.
	if _, taken := reg.secrets[hash]; taken {
		reg.mu.Unlock()
		return failed(withReason(ReasonVerifierTaken, errors.New(verifierTaken)), nil)
	}
	b.next++
	b.derived++
	handle := "p" + strconv.Itoa(b.next)
	c := &child{reg: reg, parent: s, handle: handle, state: peerOffered, derivedAt: s.srv.o.Peers.now(), hash: hash, hasSecret: true}
	reg.secrets[hash] = c
	b.children[handle] = c
	b.order = append(b.order, handle)
	reg.all[c] = struct{}{}
	reg.mu.Unlock()
	giveUp := func() {
		reg.mu.Lock()
		reg.forget(c)
		delete(b.children, handle)
		b.order = slices.DeleteFunc(b.order, func(h string) bool { return h == handle })
		delete(reg.all, c)
		reg.mu.Unlock()
	}

	var tree []workspace.RepoTree
	if pm.namer != nil {
		if t, err := pm.namer.Tree(ctx, m.ID); err == nil {
			tree = t
		}
	}
	made, err := pm.derive.Derive(ctx, m.ID, workspace.DeriveRequest{})
	if err != nil {
		giveUp()
		return failed(s.deriveErr(err), nil)
	}
	s.mu.Lock()
	if s.issued == nil {
		s.issued = map[string]string{}
	}
	s.issued[made.ID] = handle
	s.mu.Unlock()
	reg.mu.Lock()
	c.id, c.made = made.ID, made
	if s.srv.o.Peers.Now == nil {
		c.timer = time.AfterFunc(s.srv.o.Peers.age(), func() { s.srv.expireChild(c) })
	}
	reg.mu.Unlock()
	// The handle is answered only once its number is on disk: a later process would give it
	// again otherwise. next stays raised, so this process does not give it again either.
	if s.srv.persistPeers(s) != nil {
		reg.mu.Lock()
		// Gone, so that an open of it in flight takes nothing.
		c.state, c.reason = peerGone, deriveWrite
		holder := c.holder
		reg.mu.Unlock()
		if holder != nil {
			holder.markGone(errors.New(deriveWrite))
		}
		dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.srv.returnTimeout())
		// A place the maker cannot drop is in no book and no record: the parent's end, or the
		// next find, ends it.
		_, _ = pm.places.Drop(dctx, made.ID)
		cancel()
		giveUp()
		return failed(withReason(ReasonRecordWriteFailed, errors.New(deriveWrite)), nil)
	}
	return done(DeriveResult{Handle: handle, Tree: tree, OfferedFor: s.srv.o.Peers.age().String(), Connect: s.srv.connectInfo()}, nil)
}

// deriveErr is a derive's error in the model's and the harness's terms.
func (s *session) deriveErr(err error) error {
	if text, ok := check.ServiceSentences(err, nil, false); ok {
		if strings.Contains(text, "too many services are held by this box") {
			text += "; the peer was not made"
		}
		return &safeError{text, err}
	}
	switch {
	case errors.Is(err, workspace.ErrDerivedDerives):
		return withReason(ReasonNotDerivable, errors.New("a derived place derives nothing"))
	case errors.Is(err, workspace.ErrTooManyPlaces):
		return withReason(ReasonCap, errors.New("the maker holds as many places as it may: end one, and derive again"))
	case errors.Is(err, workspace.ErrWider):
		return withReason(ReasonNotDerivable, errors.New("the derived place may not be wider than this one"))
	case errors.Is(err, workspace.ErrNotDerivable):
		return withReason(ReasonNotDerivable, errors.New("this place cannot be derived from (it is in mode rw, itself derived, not running, or made before pins were kept)"))
	}
	return s.cleanErr(err)
}

// DropResult is what drop answers.
type DropResult struct {
	Handle string `json:"handle"`
	// Was is the state the place was in.
	Was string `json:"was"`
	// Heads are the heads that were held and are dropped.
	Heads []HeadRepo `json:"heads,omitempty"`
}

// drop ends the derived place with the handle.
func (s *session) drop(ctx context.Context, handle string) (agenttool.Result, error) {
	if s.connPlace {
		return failed(errConnPlace, nil)
	}
	pm, err := s.peerMaker()
	if err != nil {
		return failed(err, nil)
	}
	if _, err := s.livePlace(); err != nil {
		return failed(err, nil)
	}
	c, err := s.childOf(handle)
	if err != nil {
		return failed(err, nil)
	}
	reg := s.srv.peerReg
	reg.mu.Lock()
	state, holder := c.state, c.holder
	if state == peerGone {
		reg.mu.Unlock()
		return failed(withReason(ReasonGone, fmt.Errorf("%s is gone already (%s)", handle, c.reason)), nil)
	}
	reg.mu.Unlock()
	// The peer's session is cut off first, so that nothing holds the place.
	if holder != nil {
		holder.markGone(errors.New("this place was dropped by its parent"))
	}
	dropped, err := pm.places.Drop(ctx, c.id)
	if err != nil && !errors.Is(err, workspace.ErrPlaceGone) {
		return failed(s.cleanErr(err), nil)
	}
	s.endChild(c, "dropped")
	res := DropResult{Handle: handle, Was: state, Heads: headRepos(dropped.Held)}
	if res.Was == peerWorking && !c.openedOnce() {
		res.Was = peerOffered
	}
	return done(res, nil)
}

// openedOnce says whether a session ever opened the child.
func (c *child) openedOnce() bool {
	c.reg.mu.Lock()
	defer c.reg.mu.Unlock()
	return c.opened
}

// unknownHandle is the refusal of a handle no child of this session has, whoever's it is.
func unknownHandle(handle string) error {
	return withReason(ReasonUnknownHandle, fmt.Errorf("there is no derived place with the handle %q in this session", oneToken(handle)))
}

// childOf is the child with the handle in this session's book, or the refusal.
func (s *session) childOf(handle string) (*child, error) {
	b := s.book()
	reg := s.srv.peerReg
	reg.mu.Lock()
	defer reg.mu.Unlock()
	c, ok := b.children[handle]
	if !ok {
		return nil, unknownHandle(handle)
	}
	return c, nil
}

// endChild records that the child is gone, forgets its verifier and leaves its
// handle among the ended ones, which are bounded.
func (s *session) endChild(c *child, reason string) {
	s.endChildMem(c, reason)
	s.srv.persistPeers(s)
}

func (s *session) endChildMem(c *child, reason string) {
	reg := s.srv.peerReg
	b := s.book()
	reg.mu.Lock()
	defer reg.mu.Unlock()
	if c.state != peerGone {
		c.state, c.reason = peerGone, reason
		b.ended = append(b.ended, c.handle)
	}
	reg.forget(c)
	c.holder = nil
	for len(b.ended) > maxEnded {
		old := b.ended[0]
		b.ended = b.ended[1:]
		if oc := b.children[old]; oc != nil {
			delete(reg.all, oc)
		}
		delete(b.children, old)
		b.order = slices.DeleteFunc(b.order, func(h string) bool { return h == old })
	}
}

// expireOffered drops every derived place that was not opened within its bound.
func (r *Server) expireOffered(ctx context.Context) {
	r.endLeft(ctx)
	reg := r.peerReg
	now := r.o.Peers.now()
	var late []*child
	reg.mu.Lock()
	for c := range reg.all {
		if c.state == peerOffered && !c.opened && c.id != "" && now.Sub(c.derivedAt) >= r.o.Peers.age() {
			late = append(late, c)
		}
	}
	reg.mu.Unlock()
	for _, c := range late {
		r.expireChild(c)
	}
}

// expireChild drops the child if it is still unopened.
func (r *Server) expireChild(c *child) {
	reg := r.peerReg
	reg.mu.Lock()
	if c.state != peerOffered || c.opened || c.id == "" {
		reg.mu.Unlock()
		return
	}
	reg.forget(c)
	id := c.id
	reg.mu.Unlock()
	if pm, ok := newPeerMaker(r.o.Maker); ok {
		ctx, cancel := context.WithTimeout(context.Background(), r.returnTimeout())
		_, _ = pm.places.Drop(ctx, id)
		cancel()
	}
	c.reg.parentOf(c).endChild(c, "expired: not opened in time")
}

// --- opening a derived place from a new session ---

// openDerived opens the derived place whose verifier is sum, in this new session,
// from offered or resting. A token that opens nothing is refused in one sentence,
// whatever the reason.
//
// This is the only road into a derived place: a place is opened by the hash of its
// token, never by a handle.
func (s *session) openDerived(ctx context.Context, sum [sha256.Size]byte) (agenttool.Result, error) {
	// A token that opens nothing is always the one sentence, and an error that is ErrSecret;
	// its reason says why, to the holder of a token the server knows.
	refuse := func(code string) (agenttool.Result, error) {
		return failed(withReason(code, ErrSecret), nil)
	}
	pm, ok := newPeerMaker(s.srv.o.Maker)
	if !ok {
		return refuse(ReasonNotServed)
	}
	s.srv.expireOffered(ctx)
	s.mu.Lock()
	busy := s.making
	s.making = true
	s.mu.Unlock()
	if busy {
		return failed(errMadeAlready, nil)
	}
	unmake := func() {
		s.mu.Lock()
		s.making = false
		s.mu.Unlock()
	}
	reg := s.srv.peerReg
	reg.mu.Lock()
	c := reg.secrets[sum]
	// One session at a time per token; only an offered or a resting place opens.
	if c == nil || c.id == "" || c.holder != nil || (c.state != peerOffered && c.state != peerResting) {
		code := ReasonUnknownToken
		switch {
		case c == nil || c.id == "":
		case c.state == peerGone:
			code = ReasonGone
		case c.state == peerBrought:
			code = ReasonBrought
		case c.state == peerHeld:
			code = ReasonHeld
		case c.state == peerKept:
			code = ReasonKept
		default:
			code = ReasonInUse
		}
		reg.mu.Unlock()
		unmake()
		return refuse(code)
	}
	c.holder = s
	first := c.state == peerOffered
	id := c.id
	made := c.made
	reg.mu.Unlock()
	release := func(state string) {
		reg.mu.Lock()
		c.holder = nil
		if state != "" {
			c.state = state
		}
		reg.mu.Unlock()
	}
	if !first {
		var err error
		made, err = pm.places.Reopen(ctx, id)
		if err != nil {
			release("")
			unmake()
			var pe *workspace.ParentEndedError
			if errors.As(err, &pe) {
				s.parentDeadReason(c, pe.Kind)
				s.srv.forgetPeers(pe.Parent)
				return refuse(ReasonGone)
			}
			if errors.Is(err, workspace.ErrPlaceGone) {
				return refuse(ReasonGone)
			}
			if errors.Is(err, workspace.ErrNotResting) {
				return refuse(ReasonInUse)
			}
			if text, ok := check.ServiceSentences(err, nil, false); ok {
				return failed(&safeError{"the derived place could not be opened again: " + text, err}, nil)
			}
			return failed(fmt.Errorf("the derived place could not be opened again: %w", s.cleanErr(err)), nil)
		}
	}
	remote, err := s.start(ctx, made)
	if err != nil {
		// The place is kept, resting, for another try.
		_ = pm.places.Rest(context.WithoutCancel(ctx), id)
		reg.mu.Lock()
		reg.move(c, peerResting, peerOffered, peerWorking, peerResting)
		c.holder = nil
		reg.mu.Unlock()
		unmake()
		return failed(s.cleanErr(err), nil)
	}
	s.mu.Lock()
	s.remote = remote
	s.mu.Unlock()
	// The place may have been ended while it was opened (the parent dropped it or ended,
	// or it expired): then this session takes nothing, closes what it opened, and says why.
	from := peerResting
	if first {
		from = peerOffered
	}
	reg.mu.Lock()
	moved := reg.move(c, peerWorking, from)
	if moved {
		c.opened = true
	}
	why := c.reason
	reg.mu.Unlock()
	if moved {
		s.srv.persistPeers(c.reg.parentOf(c))
	}
	if gone := s.gone(); !moved || gone != nil {
		if r := s.detach(); r != nil {
			r.Close()
		}
		reg.mu.Lock()
		c.holder = nil
		reg.mu.Unlock()
		unmake()
		if gone != nil {
			return failed(gone, nil)
		}
		return failed(fmt.Errorf("the derived place is over (%s)", why), nil)
	}
	s.mu.Lock()
	s.made, s.m, s.child = true, made, c
	late := s.closing
	s.mu.Unlock()
	s.inheritChecks(reg.parentOf(c))
	if late {
		s.endMu.Lock()
		err := s.settle(made, false)
		s.endMu.Unlock()
		s.srv.record(err)
		return failed(errors.New("the session ended while its place was opened"), nil)
	}
	st, err := s.statement(ctx)
	if err != nil {
		return done(map[string]any{"made": made, "found": !first}, nil)
	}
	return done(map[string]any{"made": made, "found": !first, "place": st}, nil)
}

// parentDeadReason records that a child's parent ended.
func (s *session) parentDeadReason(c *child, kind string) {
	c.reg.parentOf(c).endChild(c, "parent "+kind)
}

// markGone ends this session's use of its place: every tool is refused with err, and
// the offering is closed.
func (s *session) markGone(err error) {
	s.mu.Lock()
	if s.goneErr == nil {
		s.goneErr = err
	}
	s.mu.Unlock()
	if r := s.detach(); r != nil {
		r.Close()
	}
}

// gone is the refusal of a session whose place is over, or nil.
func (s *session) gone() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.goneErr
}

// childFinished is called when the child's own return or abandon ended its place.
func (s *session) childFinished(name string, err error) {
	c := s.child
	if c == nil {
		return
	}
	reg := s.srv.peerReg
	if err != nil {
		var pe *workspace.ParentEndedError
		if errors.As(err, &pe) {
			s.markGone(fmt.Errorf("the parent place ended (%s), so this place is over", pe.Kind))
			c.reg.parentOf(c).endChild(c, "parent "+pe.Kind)
			s.srv.forgetPeers(pe.Parent)
		}
		return
	}
	if name == toolAbandon {
		c.reg.parentOf(c).endChild(c, "abandoned")
		return
	}
	// Held only from working: a place that was dropped or ended while it returned stays gone.
	reg.mu.Lock()
	moved := reg.move(c, peerHeld, peerWorking)
	if moved {
		c.holder = nil
		reg.forget(c)
	}
	reg.mu.Unlock()
	if moved {
		s.srv.persistPeers(reg.parentOf(c))
	}
}

// settleChild is the end of a child's session whose place is not returned: the place
// rests, and the token opens it again.
func (s *session) settleChild(m workspace.Made) error {
	c := s.child
	if r := s.detach(); r != nil {
		r.Close()
	}
	reg := s.srv.peerReg
	pm, ok := newPeerMaker(s.srv.o.Maker)
	ctx, cancel := context.WithTimeout(context.Background(), s.srv.returnTimeout())
	defer cancel()
	if !ok {
		return errors.New("the derived place was left: the maker keeps no peers' places")
	}
	if s.gone() != nil {
		// The place is over: the parent dropped it, or ended.
		reg.mu.Lock()
		c.holder = nil
		reg.mu.Unlock()
		return nil
	}
	if err := pm.places.Rest(ctx, m.ID); err != nil {
		var pe *workspace.ParentEndedError
		if errors.As(err, &pe) {
			c.reg.parentOf(c).endChild(c, "parent "+pe.Kind)
			s.srv.forgetPeers(pe.Parent)
			return nil
		}
		reg.mu.Lock()
		c.holder = nil
		reg.mu.Unlock()
		return fmt.Errorf("the derived place was not put to rest: %w", err)
	}
	reg.mu.Lock()
	reg.move(c, peerResting, peerWorking)
	c.holder = nil
	reg.mu.Unlock()
	s.srv.persistPeers(reg.parentOf(c))
	s.mu.Lock()
	s.ended = true
	s.mu.Unlock()
	return nil
}

// --- the parent's end ---

// peersBlockEnd refuses the end of a parent place that still holds a derived place
// whose work would be lost: an offered, working or resting one (a peer's unreturned
// work), or a held one that was not brought (the heads it holds). The refusal lists
// each handle with its state and, for a held one, its heads, and says how to end the
// place anyway (drop_peers). A brought or gone place never blocks. A child the record
// names that this session could not check (uncheckedLive) blocks too, named by its handle:
// the maker would end it with the parent.
func (s *session) peersBlockEnd(ctx context.Context, name string, drop bool) error {
	if drop || s.child != nil {
		return nil
	}
	pm, ok := newPeerMaker(s.srv.o.Maker)
	if !ok {
		return nil
	}
	// Counted first: a session with unchecked children may have none in its book, and a
	// listing that still fails must not let them through.
	unchecked := s.uncheckedPeers()
	s.mu.Lock()
	has := s.peers != nil && len(s.peers.children) > 0
	s.mu.Unlock()
	if !has && len(unchecked) == 0 {
		return nil
	}
	m, err := s.livePlace()
	if err != nil {
		return nil
	}
	var views []PeerView
	if has {
		views, err = s.peerViews(ctx, pm, m)
		if err != nil {
			if len(unchecked) == 0 {
				return nil
			}
			// The book's own word of each, so that one refusal names both kinds.
			views = s.bookViews()
		}
	}
	unchecked = uncheckedLive(ctx, pm, m, unchecked)
	var lost []string
	for _, v := range views {
		switch v.State {
		case peerOffered:
			lost = append(lost, v.Handle+" is offered: it was never opened, and is dropped")
		case peerWorking:
			lost = append(lost, v.Handle+" is working: its peer's unreturned work is lost")
		case peerResting:
			lost = append(lost, v.Handle+" is resting: its peer's unreturned work is lost")
		case peerKept:
			lost = append(lost, v.Handle+" is kept by the maker and was never opened here: it is dropped")
		case peerHeld:
			var heads []string
			for _, r := range v.Heads {
				for _, h := range r.Heads {
					heads = append(heads, r.Repo+":"+h.Name+" "+short(h.OID))
				}
			}
			lost = append(lost, v.Handle+" is held, not brought: its heads ("+strings.Join(heads, ", ")+") are dropped")
		}
	}
	listed := len(lost)
	if len(unchecked) > 0 {
		handles := make([]string, len(unchecked))
		for i, e := range unchecked {
			handles[i] = oneToken(e.Handle)
		}
		lost = append(lost, fmt.Sprintf("%d that its record names could not be checked, since the maker could not list them (%s): their work may be lost", len(unchecked), strings.Join(handles, ", ")))
	}
	if len(lost) == 0 {
		return nil
	}
	// Only a persistent place found again has unchecked children, so making it again is a
	// way out for them.
	var ways string
	switch {
	case len(unchecked) == 0:
		ways = fmt.Sprintf("Bring the held ones and wait for or drop the others, or call %s again with drop_peers set to drop them all. If this session closes with them live instead, the place is kept and their work is dropped with it after Peers.LeftMaxAge (an hour)", name)
	case listed == 0:
		ways = fmt.Sprintf("End this session and make the place again to have them listed, or call %s again with drop_peers set to drop them all", name)
	default:
		ways = fmt.Sprintf("Bring the held ones and wait for or drop the others; end this session and make the place again to have the unchecked ones listed; or call %s again with drop_peers set to drop them all", name)
	}
	return s.cleanErr(fmt.Errorf("%s is not done: this place still holds derived places that would be lost: %s. %s", name, strings.Join(lost, "; "), ways))
}

// uncheckedPeers is a copy of the record's children this session could not check.
func (s *session) uncheckedPeers() []keptPeer {
	b := s.book()
	reg := s.srv.peerReg
	reg.mu.Lock()
	defer reg.mu.Unlock()
	return slices.Clone(b.unchecked)
}

// uncheckedLive is those of the unchecked children that may still hold work: all of them
// while the maker cannot list the place's derived places, else those it reports neither
// gone nor brought.
func uncheckedLive(ctx context.Context, pm peerMaker, m workspace.Made, unchecked []keptPeer) []keptPeer {
	if len(unchecked) == 0 {
		return nil
	}
	list, err := pm.places.Derived(ctx, m.ID)
	if err != nil {
		return unchecked
	}
	held := map[string]bool{}
	for _, d := range list {
		held[d.ID] = d.State != workspace.StateGone && d.State != workspace.StateBrought
	}
	return slices.DeleteFunc(unchecked, func(e keptPeer) bool { return !held[e.ID] })
}

// bookViews is the book's children as this session last knew them, for when the maker
// cannot be asked.
func (s *session) bookViews() []PeerView {
	b := s.book()
	reg := s.srv.peerReg
	reg.mu.Lock()
	defer reg.mu.Unlock()
	var out []PeerView
	for _, h := range b.order {
		if c := b.children[h]; c != nil {
			out = append(out, PeerView{Handle: h, State: c.state})
		}
	}
	return out
}

// short is an oid as the refusal shows it.
func short(oid string) string {
	if len(oid) > 12 {
		return oid[:12]
	}
	return oid
}

// reclaimOrphans is what a session does with the derived places of a place it took over
// (a persistent place found again). A child this server knows (its id is in the registry
// and it is not gone: its verifier is alive, or it is held or brought) is adopted: it moves
// into this session's book with its handle, its id is added to what the session cleans, and
// its session, if it works, goes on untouched. A child no registry entry knows was made by a
// server that ended, its handle and verifier died with it, and it would hold the maker's slots
// for as long as the maker keeps it: it is dropped. The statement says how many of each.
func (s *session) reclaimOrphans(ctx context.Context, m workspace.Made) {
	pm, ok := newPeerMaker(s.srv.o.Maker)
	if !ok {
		return
	}
	reg := s.srv.peerReg
	// What an earlier process recorded of this place's children: those the maker still
	// holds are rebuilt, with their secrets, and not dropped.
	kept, readable := s.srv.loadPeers(m.ID)
	// The numbering goes on from the record's, whether a child is left or not and whatever
	// its version, and it is taken before the maker is asked, so a listing that fails does
	// not start it over.
	b := s.book()
	reg.mu.Lock()
	b.next = max(b.next, kept.Next)
	reg.mu.Unlock()
	if !readable {
		// A record of a later version: nothing is adopted or dropped from it, and the
		// file is never rewritten by this session.
		s.mu.Lock()
		s.keptRefused = true
		s.mu.Unlock()
		return
	}
	list, err := pm.places.Derived(ctx, m.ID)
	if err != nil {
		s.keepUnchecked(kept)
		return
	}
	adopted, dropped := 0, 0
	restored := map[string]bool{}
	for _, d := range list {
		if d.State == workspace.StateGone {
			continue
		}
		s.mu.Lock()
		_, mine := s.issued[d.ID]
		s.mu.Unlock()
		if mine {
			continue
		}
		reg.mu.Lock()
		var known *child
		for c := range reg.all {
			if c.id == d.ID && c.state != peerGone {
				known = c
			}
		}
		reg.mu.Unlock()
		if known != nil {
			s.adopt(known)
			adopted++
			continue
		}
		if e, ok := kept.entry(d.ID); ok {
			// The record names it: it is never dropped for being unusable.
			restored[d.ID] = true
			s.restoreChild(ctx, pm, e, d, kept.Next)
			adopted++
			continue
		}
		if _, err := pm.places.Drop(ctx, d.ID); err != nil && !errors.Is(err, workspace.ErrPlaceGone) {
			// The maker could not drop it and nothing names it: it is put in the book under a
			// new handle, so that derived lists it and drop can try again.
			s.restoreChild(ctx, pm, keptPeer{ID: d.ID, State: peerKept, DerivedAt: s.srv.o.Peers.now(), orphan: true}, d, kept.Next)
			adopted++
			continue
		}
		dropped++
	}
	// A child the record names and the maker no longer has is listed as gone.
	for _, e := range kept.Peers {
		if restored[e.ID] || s.srv.peerHas(e.ID) {
			continue
		}
		s.restoreGone(e, kept.Next)
	}
	s.srv.persistPeers(s)
	s.mu.Lock()
	s.adopted, s.orphans = adopted, dropped
	s.mu.Unlock()
}

// keepUnchecked is what a session does with the record's children when the maker could not
// list the place's derived places. Those this server holds are adopted, which asks the maker
// nothing. The others are kept as the record has them and written through, so that a later
// session restores them: were they left out of the next write, a later find would drop them
// as orphans.
func (s *session) keepUnchecked(kept keptPeers) {
	reg := s.srv.peerReg
	var unchecked []keptPeer
	adopted := 0
	for _, e := range kept.Peers {
		reg.mu.Lock()
		var known *child
		for c := range reg.all {
			if c.id == e.ID && c.state != peerGone {
				known = c
			}
		}
		reg.mu.Unlock()
		if known == nil {
			unchecked = append(unchecked, e)
			continue
		}
		s.adopt(known)
		adopted++
	}
	b := s.book()
	reg.mu.Lock()
	b.unchecked = unchecked
	reg.mu.Unlock()
	s.mu.Lock()
	s.adopted = adopted
	s.mu.Unlock()
}

// adopt moves the child into this session's book, keeping its handle: the numbering of the
// handles this session makes goes on after the highest it holds, so a handle is never
// reused.
func (s *session) adopt(c *child) {
	reg := s.srv.peerReg
	old := reg.parentOf(c)
	if old == s {
		return
	}
	ob := old.book()
	b := s.book()
	reg.mu.Lock()
	delete(ob.children, c.handle)
	ob.order = slices.DeleteFunc(ob.order, func(h string) bool { return h == c.handle })
	ob.ended = slices.DeleteFunc(ob.ended, func(h string) bool { return h == c.handle })
	if _, taken := b.children[c.handle]; taken {
		// The handle is this session's own already: the adopted child takes the next free
		// one, and the statement says so.
		was := c.handle
		for {
			b.next++
			if _, used := b.children["p"+strconv.Itoa(b.next)]; !used {
				break
			}
		}
		c.handle = "p" + strconv.Itoa(b.next)
		s.mu.Lock()
		s.renamed = append(s.renamed, was+" is now "+c.handle)
		s.mu.Unlock()
	}
	b.children[c.handle] = c
	b.order = append(b.order, c.handle)
	if n, err := strconv.Atoi(strings.TrimPrefix(c.handle, "p")); err == nil && n > b.next {
		b.next = n
	}
	c.parent = s
	reg.mu.Unlock()
	s.mu.Lock()
	if s.issued == nil {
		s.issued = map[string]string{}
	}
	s.issued[c.id] = c.handle
	s.mu.Unlock()
}

// peersLeft are the derived places a parent's end would lose, as "<handle> <state>":
// offered, working, resting, and held and not brought.
func (s *session) peersLeft(ctx context.Context) []string {
	pm, ok := newPeerMaker(s.srv.o.Maker)
	if !ok || s.child != nil {
		return nil
	}
	s.mu.Lock()
	has := s.peers != nil && len(s.peers.children) > 0
	s.mu.Unlock()
	if !has {
		return nil
	}
	m, err := s.livePlace()
	if err != nil {
		return nil
	}
	views, err := s.peerViews(ctx, pm, m)
	if err != nil {
		return nil
	}
	var left []string
	for _, v := range views {
		switch v.State {
		case peerOffered, peerWorking, peerResting, peerKept:
			left = append(left, v.Handle+" "+v.State)
		case peerHeld:
			var heads []string
			for _, r := range v.Heads {
				for _, h := range r.Heads {
					heads = append(heads, r.Repo+":"+h.Name+" "+short(h.OID))
				}
			}
			left = append(left, v.Handle+" held ("+strings.Join(heads, ", ")+")")
		}
	}
	return left
}

// parentEnded is called when the parent's place was returned or abandoned: each child
// is over, its session is cut off, and the result names what became of it.
func (s *session) parentEnded(kind string, ret workspace.Returned) []DerivedEnd {
	s.mu.Lock()
	b := s.peers
	s.mu.Unlock()
	if b == nil {
		return nil
	}
	byID := map[string]workspace.DerivedChild{}
	for _, d := range ret.Derived {
		byID[d.ID] = d
	}
	reg := s.srv.peerReg
	var out []DerivedEnd
	reg.mu.Lock()
	handles := slices.Clone(b.order)
	reg.mu.Unlock()
	for _, h := range handles {
		reg.mu.Lock()
		c := b.children[h]
		if c == nil || c.state == peerGone {
			reg.mu.Unlock()
			continue
		}
		was, holder := c.state, c.holder
		reg.mu.Unlock()
		if holder != nil {
			holder.markGone(fmt.Errorf("the parent place ended (%s), so this place is over", kind))
		}
		end := DerivedEnd{Handle: h, Was: was}
		if d, ok := byID[c.id]; ok {
			end.Reason = d.Reason
			end.Heads = headRepos(d.Held)
		}
		if end.Reason == "" {
			end.Reason = "parent " + kind
		}
		s.endChild(c, end.Reason)
		out = append(out, end)
	}
	return out
}

// DerivedEnd is what became of a derived place when its parent ended.
type DerivedEnd struct {
	Handle string     `json:"handle"`
	Was    string     `json:"was"`
	Reason string     `json:"reason"`
	Heads  []HeadRepo `json:"dropped_heads,omitempty"`
}

// --- bring and derived: the model's ---

// HeadRepo is a repository's heads of a held or brought place.
type HeadRepo struct {
	Repo  string    `json:"repo"`
	Heads []HeadRef `json:"heads"`
}

// HeadRef is one head: its name and the oid the host listed.
type HeadRef struct {
	Name string `json:"name"`
	OID  string `json:"oid"`
}

// plainHead is a held head as the model is told it: the name of the branch. The
// maker holds the heads of a returned derived place as refs/returned/heads/<branch>
// (and refs/returned/detached/<n>), in the repository only it reads.
func plainHead(ref string) string {
	ref = strings.TrimPrefix(ref, "refs/returned/")
	return strings.TrimPrefix(ref, "heads/")
}

func headRepos(in []workspace.BroughtRepo) []HeadRepo {
	var out []HeadRepo
	for _, r := range in {
		hr := HeadRepo{Repo: r.Path}
		for _, ref := range r.Refs {
			hr.Heads = append(hr.Heads, HeadRef{Name: plainHead(ref.Name), OID: ref.OID})
		}
		out = append(out, hr)
	}
	return out
}

// PeerView is a handle as derived tells it.
type PeerView struct {
	// CanBringAgain is told of a brought place: whether its work can still be brought
	// again, to write back a ref that was lost. False once the maker freed it.
	CanBringAgain *bool      `json:"can_bring_again,omitempty"`
	Handle        string     `json:"handle"`
	State         string     `json:"state"`
	Reason        string     `json:"reason,omitempty"`
	Heads         []HeadRepo `json:"heads,omitempty"`
}

type bringArgs struct {
	Handle string `json:"handle" desc:"The derived place's handle, from derived"`
	Stamp  string `json:"stamp,omitempty" desc:"Set by the harness; leave it out"`
}

// peerSet is the session's peer set, offered when the maker keeps peers' places.
func (s *session) peerSet() toolset.Builder {
	return func(toolset.Env) (toolset.Set, error) {
		return toolset.Set{
			ID:       PeerSetID,
			Version:  PeerSetVersion,
			Tools:    []agenttool.Tool{s.bringTool(), s.derivedTool()},
			ReadOnly: []string{toolDerived},
		}, nil
	}
}

func (s *session) bringTool() agenttool.Tool {
	return tool(toolBring,
		"Bring the work a derived place returned into this place: its heads are written as the refs refs/remotes/derived/<handle>/<branch> in this place's repositories, and the answer lists them with their oids. It works for a place whose work is held (its peer returned) or brought already, and brings the same refs again. Merging them is yours, with git. Nothing else of the derived place is readable from here.",
		func(ctx context.Context, a bringArgs) (agenttool.Result, error) {
			return s.cleanResult(s.bring(ctx, a.Handle))
		},
		func(a bringArgs) agenttool.Facts { return s.peerFacts("bring:" + oneToken(a.Handle)) })
}

func (s *session) derivedTool() agenttool.Tool {
	return tool(toolDerived,
		"List this place's derived places by handle: each one's state (offered, working, resting, held, brought or gone, with how it ended) and, for held and brought ones, the heads they hold.",
		func(ctx context.Context, _ noArgs) (agenttool.Result, error) {
			return s.cleanResult(s.derivedList(ctx))
		},
		func(noArgs) agenttool.Facts { return s.peerFacts("derived") })
}

// peerFacts is a claim of the peer set: the place, when it is made, and the peer subject.
func (s *session) peerFacts(sub string) agenttool.Facts {
	var calls []agenttool.FactCall
	if m, err := s.madePlace(); err == nil {
		calls = append(calls, subject("place:"+m.ID))
	}
	return agenttool.Facts{Calls: append(calls, subject("peer:"+sub))}
}

// view is the child as derived tells it, from the maker's list of the parent's children.
func (s *session) peerViews(ctx context.Context, pm peerMaker, m workspace.Made) ([]PeerView, error) {
	s.srv.expireOffered(ctx)
	list, err := pm.places.Derived(ctx, m.ID)
	if err != nil {
		return nil, s.cleanErr(err)
	}
	byID := map[string]workspace.DerivedChild{}
	for _, d := range list {
		byID[d.ID] = d
	}
	b := s.book()
	reg := s.srv.peerReg
	reg.mu.Lock()
	handles := slices.Clone(b.order)
	reg.mu.Unlock()
	var out []PeerView
	defer s.srv.persistPeers(s)
	for _, h := range handles {
		reg.mu.Lock()
		c := b.children[h]
		if c == nil {
			reg.mu.Unlock()
			continue
		}
		mine, reason, opened := c.state, c.reason, c.opened
		reg.mu.Unlock()
		v := PeerView{Handle: h, State: mine, Reason: reason}
		if mine != peerGone {
			d, ok := byID[c.id]
			switch {
			case !ok:
				v.State, v.Reason = peerGone, "no longer held"
			case d.State == workspace.StateGone:
				v.State, v.Reason = peerGone, d.Reason
			case mine == peerKept:
				// The maker holds it and this process cannot open it: it stays kept until dropped.
				v.State, v.Reason = peerKept, keptReason
			case d.State == workspace.StateWorking && !opened:
				v.State = peerOffered
			default:
				v.State = string(d.State)
			}
			v.Heads = headRepos(d.Held)
			if v.State == peerBrought {
				again := d.Refetchable
				v.CanBringAgain = &again
			}
			// What the maker sees is what the handle is.
			reg.mu.Lock()
			if v.State == peerHeld || v.State == peerBrought || v.State == peerGone {
				reg.forget(c)
			}
			if c.state != peerGone {
				c.state, c.reason = v.State, v.Reason
				if v.State == peerGone {
					b.ended = append(b.ended, c.handle)
				}
			}
			reg.mu.Unlock()
		}
		if v.State != peerHeld && v.State != peerBrought {
			v.Heads = nil
		}
		out = append(out, v)
	}
	return out, nil
}

func (s *session) derivedList(ctx context.Context) (agenttool.Result, error) {
	pm, err := s.peerMaker()
	if err != nil {
		return failed(err, nil)
	}
	m, err := s.livePlace()
	if err != nil {
		return failed(err, nil)
	}
	views, err := s.peerViews(ctx, pm, m)
	if err != nil {
		return failed(err, nil)
	}
	if views == nil {
		views = []PeerView{}
	}
	return done(map[string]any{"derived": views}, nil)
}

// BringResult is what bring answers.
type BringResult struct {
	Handle string     `json:"handle"`
	Repos  []HeadRepo `json:"repos"`
	// Missing names the refs a repeated bring found gone, or at another oid, as
	// "<repository>: <ref>"; the work was brought before and is not written again.
	Missing []string `json:"missing,omitempty"`
	// Rewritten names the refs a repeated bring found missing or moved and wrote again from
	// the work the maker still holds, as "<repository>: <ref>".
	Rewritten []string `json:"rewritten,omitempty"`
	// Notes say each of those in a plain line.
	Notes []string `json:"notes,omitempty"`
}

// bring writes the held heads of the child into this place, under the handle.
func (s *session) bring(ctx context.Context, handle string) (agenttool.Result, error) {
	pm, err := s.peerMaker()
	if err != nil {
		return failed(err, nil)
	}
	m, err := s.livePlace()
	if err != nil {
		return failed(err, nil)
	}
	c, err := s.childOf(handle)
	if err != nil {
		return failed(err, nil)
	}
	views, err := s.peerViews(ctx, pm, m)
	if err != nil {
		return failed(err, nil)
	}
	var state, reason string
	for _, v := range views {
		if v.Handle == handle {
			state, reason = v.State, v.Reason
		}
	}
	switch state {
	case peerHeld, peerBrought:
	case peerGone:
		return failed(withReason(ReasonGone, fmt.Errorf("%s is gone (%s): nothing is held", handle, reason)), nil)
	case peerWorking:
		return failed(withReason(ReasonInUse, fmt.Errorf("%s is %s: nothing is held yet; its peer has not returned", handle, state)), nil)
	case peerKept:
		return failed(withReason(ReasonKept, fmt.Errorf("%s is %s: nothing is held yet; drop it", handle, state)), nil)
	default:
		return failed(withReason(ReasonNotReturned, fmt.Errorf("%s is %s: nothing is held yet; its peer has not returned", handle, state)), nil)
	}
	// The maker writes the refs under the handle itself: no name it holds for the derived
	// place reaches this one.
	brought, err := pm.bring.BringAs(ctx, m.ID, c.id, c.handle)
	if err != nil {
		return failed(s.cleanErr(err), nil)
	}
	s.srv.peerReg.transition(c, peerBrought, peerHeld, peerBrought)
	s.srv.persistPeers(s)
	res := BringResult{Handle: handle}
	for _, r := range brought.Repos {
		hr := HeadRepo{Repo: r.Path}
		for _, ref := range r.Refs {
			hr.Heads = append(hr.Heads, HeadRef{Name: ref.Name, OID: ref.OID})
		}
		res.Repos = append(res.Repos, hr)
	}
	for _, r := range brought.Rewritten {
		res.Notes = append(res.Notes, r+" was missing or had moved in your repository, and was written again from the peer's work")
	}
	for _, r := range brought.Missing {
		res.Notes = append(res.Notes, r+" is no longer in your repository at the oid that was brought, and it cannot be written again: the maker no longer holds that work")
	}
	res.Missing, res.Rewritten = brought.Missing, brought.Rewritten
	return done(res, nil)
}

// peerNotes are the notes of a derived place's statement: whose it is.
func (s *session) peerNotes() []workspace.Note {
	nkept := s.keptCount()
	notes := s.peerNotesBase()
	s.mu.Lock()
	refused := s.keptRefused
	s.mu.Unlock()
	if s.child == nil && refused {
		notes = append(notes, workspace.Note{Source: workspace.SourceMade, Text: "the record of this place's derived places is of a version this server does not read: none was adopted or dropped, and the record was left as it is"})
	}
	if n := s.uncheckedCount(); s.child == nil && n > 0 {
		notes = append(notes, workspace.Note{Source: workspace.SourceMade, Text: fmt.Sprintf("the maker could not list this place's derived places: %d that the record names are not listed here, and the record keeps them for a later session", n)})
	}
	if s.child == nil && nkept > 0 {
		notes = append(notes, workspace.Note{Source: workspace.SourceMade, Text: fmt.Sprintf("%d derived places the maker still holds could not be opened by this process: derived lists them as kept, and none was dropped; drop ends one", nkept)})
	}
	return notes
}

func (s *session) peerNotesBase() []workspace.Note {
	s.mu.Lock()
	orphans, adopted, renamed := s.orphans, s.adopted, s.renamed
	s.mu.Unlock()
	if s.child == nil && len(renamed) > 0 {
		return []workspace.Note{{Source: workspace.SourceMade, Text: fmt.Sprintf("derived places found when this place was taken over: %d adopted, with their handles, and %d dropped (left by a server that ended); handles renumbered because they were taken: %s", adopted, orphans, strings.Join(renamed, ", "))}}
	}
	if s.child == nil && (orphans > 0 || adopted > 0) {
		return []workspace.Note{{Source: workspace.SourceMade, Text: fmt.Sprintf("derived places found when this place was taken over: %d adopted, with their handles, and %d dropped (left by a server that ended)", adopted, orphans)}}
	}
	if s.child == nil {
		return nil
	}
	return []workspace.Note{{Source: workspace.SourceMade, Text: "this place is derived for a peer: its return gives its work to the parent session, not to the person, and nothing of it reaches the parent until the parent brings it; it derives nothing; when the parent ends, so does it"}}
}

// leftPlace is a non-persistent parent place left at its session's close with live peers.
type leftPlace struct {
	s     *session
	m     workspace.Made
	since time.Time
	list  []string
}

// leave notes the place as left, to be ended after Peers.LeftMaxAge.
func (r *Server) leave(s *session, m workspace.Made, list []string) {
	r.peerReg.mu.Lock()
	r.peerReg.left = append(r.peerReg.left, &leftPlace{s: s, m: m, since: r.o.Peers.now(), list: list})
	r.peerReg.mu.Unlock()
	if r.o.Peers.Now == nil {
		time.AfterFunc(r.o.Peers.leftAge(), func() { r.endLeft(context.Background()) })
	}
}

// UnbroughtPeers is how many derived places, of the parents this server left at the end
// of their sessions, held work that no bring had taken (offered, working, resting or
// held). A count only: no handle, no id. Nothing keeps them past the process, whose
// secrets are in memory.
func (r *Server) UnbroughtPeers() int {
	r.peerReg.mu.Lock()
	defer r.peerReg.mu.Unlock()
	n := 0
	for _, l := range r.peerReg.left {
		n += len(l.list)
	}
	return n
}

// endLeft ends each left place that has waited its age: its peers are dropped, the place is
// returned, and the list of what was dropped is recorded (handles, states, heads; no ids).
func (r *Server) endLeft(ctx context.Context) {
	reg := r.peerReg
	now := r.o.Peers.now()
	reg.mu.Lock()
	var due []*leftPlace
	keep := reg.left[:0]
	for _, l := range reg.left {
		if now.Sub(l.since) >= r.o.Peers.leftAge() {
			due = append(due, l)
		} else {
			keep = append(keep, l)
		}
	}
	reg.left = keep
	reg.mu.Unlock()
	pm, ok := newPeerMaker(r.o.Maker)
	for _, l := range due {
		if !ok {
			continue
		}
		b := l.s.book()
		reg.mu.Lock()
		var kids []*child
		for _, h := range b.order {
			if c := b.children[h]; c != nil && c.state != peerGone {
				kids = append(kids, c)
			}
		}
		reg.mu.Unlock()
		for _, c := range kids {
			reg.mu.Lock()
			holder := c.holder
			reg.mu.Unlock()
			if holder != nil {
				holder.markGone(errors.New("the parent place ended (left too long), so this place is over"))
			}
			_, _ = pm.places.Drop(ctx, c.id)
			l.s.endChild(c, "parent left too long")
		}
		cctx, cancel := context.WithTimeout(ctx, r.returnTimeout())
		_, err := r.o.Maker.Return(cctx, l.m.ID)
		cancel()
		l.s.mu.Lock()
		l.s.ended = err == nil
		l.s.mu.Unlock()
		r.record(fmt.Errorf("the place %s was ended after being left %s with live peers; dropped: %s", "<parent>", r.o.Peers.leftAge(), strings.Join(l.list, ", ")))
		if err != nil {
			r.record(fmt.Errorf("the left place was not returned: %w", err))
		}
	}
}

// uncheckedCount is how many children of the record the session could not check.
func (s *session) uncheckedCount() int {
	b := s.book()
	reg := s.srv.peerReg
	reg.mu.Lock()
	defer reg.mu.Unlock()
	return len(b.unchecked)
}

// keptCount is how many of the session's children are in the state kept.
func (s *session) keptCount() int {
	b := s.book()
	reg := s.srv.peerReg
	reg.mu.Lock()
	defer reg.mu.Unlock()
	n := 0
	for _, c := range b.children {
		if c.state == peerKept {
			n++
		}
	}
	return n
}
