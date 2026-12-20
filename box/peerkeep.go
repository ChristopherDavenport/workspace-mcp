package box

// What a persistent parent place keeps of its derived places across processes. The
// registry of secrets is in memory, so a harness that resumes a session in a new process
// would lose every peer's unbrought work although the maker still holds the places. For a
// persistent parent alone, the box writes, in its state directory beside the place's kept
// record (box-kept/<place id>.peers.json, mode 0600, on the host and never in a place),
// per child: its handle, the SHA-256 of its secret (never the secret), its place id, the
// state last known and when it was derived. A process that finds the parent again rebuilds
// the entries of the children the maker still holds.
//
// A crash between the maker's derive and the record write leaves a child the record does
// not name. The next find drops it (reclaimOrphans): no work can be lost, since nobody ever
// opened it and no secret for it was ever given out. A child the record names is never
// dropped, only kept (keepChild). A record whose place directory is gone is removed at
// start and at each sweep (pruneKept, Options.PlaceExists).

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	workspace "github.com/ChristopherDavenport/agentworkspace"
)

// keptPeers is the file: the numbering's high mark and the live children.
type keptPeers struct {
	Next  int        `json:"next"`
	Peers []keptPeer `json:"peers"`
}

// keptPeer is one child. Hash is hex SHA-256 of the redeem secret. Made is kept only for a
// child nobody opened yet (its first opening needs the statement Derive made).
type keptPeer struct {
	Handle    string          `json:"handle"`
	Hash      string          `json:"hash"`
	ID        string          `json:"id"`
	State     string          `json:"state"`
	Opened    bool            `json:"opened,omitempty"`
	DerivedAt time.Time       `json:"derived_at"`
	Made      json.RawMessage `json:"made,omitempty"`
}

func (k keptPeers) entry(id string) (keptPeer, bool) {
	for _, e := range k.Peers {
		if e.ID == id {
			return e, true
		}
	}
	return keptPeer{}, false
}

func (r *Server) peersPath(id string) string {
	return filepath.Join(r.o.StateDir, "box-kept", id+".peers.json")
}

// persistPeers writes the parent session's live children, when the session holds a
// persistent place and the box has a state directory; with none to write it removes the
// file. A throwaway parent writes nothing. The latest state wins: the snapshot is taken
// under the file's lock.
func (r *Server) persistPeers(p *session) {
	if r.o.StateDir == "" || p == nil {
		return
	}
	p.mu.Lock()
	persist, made, m, isChild, b := p.persist, p.made, p.m, p.child != nil, p.peers
	keptKids := slices.Clone(p.keptKids)
	p.mu.Unlock()
	if !persist || !made || isChild || !placeIDRE.MatchString(m.ID) {
		return
	}
	r.peersFileMu.Lock()
	defer r.peersFileMu.Unlock()
	rec := keptPeers{}
	reg := r.peerReg
	reg.mu.Lock()
	if b != nil {
		rec.Next = b.next
		for _, h := range b.order {
			c := b.children[h]
			// A brought place is not kept: its work is in the parent's repositories.
			if c == nil || c.state == peerGone || c.state == peerBrought || c.id == "" {
				continue
			}
			e := keptPeer{Handle: c.handle, Hash: hex.EncodeToString(c.hash[:]), ID: c.id, State: c.state, Opened: c.opened, DerivedAt: c.derivedAt}
			if c.state == peerOffered && !c.opened {
				e.Made, _ = json.Marshal(c.made)
			}
			rec.Peers = append(rec.Peers, e)
		}
	}
	reg.mu.Unlock()
	// A child the record names and this process could not open stays named.
	for _, k := range keptKids {
		rec.Peers = append(rec.Peers, k.e)
	}
	rec.Next = max(rec.Next, p.keptNext())
	path := r.peersPath(m.ID)
	if len(rec.Peers) == 0 {
		_ = os.Remove(path)
		return
	}
	if os.MkdirAll(filepath.Dir(path), 0o700) != nil {
		return
	}
	data, err := json.Marshal(rec)
	if err != nil {
		return
	}
	tmp := path + ".tmp"
	if os.WriteFile(tmp, data, 0o600) != nil {
		return
	}
	if os.Rename(tmp, path) != nil {
		_ = os.Remove(tmp)
	}
}

// loadPeers reads what an earlier process recorded of the place's children.
func (r *Server) loadPeers(id string) keptPeers {
	var rec keptPeers
	if r.o.StateDir == "" || !placeIDRE.MatchString(id) {
		return rec
	}
	b, err := os.ReadFile(r.peersPath(id))
	if err != nil || json.Unmarshal(b, &rec) != nil {
		return keptPeers{}
	}
	return rec
}

// forgetPeers removes the file when the parent place has ended.
func (r *Server) forgetPeers(id string) {
	if r.o.StateDir != "" && placeIDRE.MatchString(id) {
		_ = os.Remove(r.peersPath(id))
	}
}

// peerHas says whether the registry holds a live child with the place id.
func (r *Server) peerHas(id string) bool {
	reg := r.peerReg
	reg.mu.Lock()
	defer reg.mu.Unlock()
	for c := range reg.all {
		if c.id == id && c.state != peerGone {
			return true
		}
	}
	return false
}

// restoreChild rebuilds the registry entry of a child the record names and the maker
// still holds, from the maker's state: resting (or working, which nobody holds now) is
// redeemable with the old secret; held is bring-able; offered stays offered when nobody
// opened it. A brought place is not rebuilt. It says whether it did.
//
// A child the maker reports as working was left by a process that crashed: nobody holds
// it now, so the maker is asked to rest it first, and it is rebuilt only if that
// succeeded. A child that cannot be rebuilt (a bad hash, a handle taken or malformed, no
// Made, a rest that failed) is NOT dropped: the record names it, so it is kept by the
// maker and listed as kept (keepChild).
func (s *session) restoreChild(ctx context.Context, pm peerMaker, e keptPeer, d workspace.DerivedChild, next int) bool {
	var hash [sha256.Size]byte
	raw, err := hex.DecodeString(e.Hash)
	if err != nil || len(raw) != sha256.Size {
		return false
	}
	copy(hash[:], raw)
	state, hasSecret := "", false
	var made workspace.Made
	switch d.State {
	case workspace.StateHeld:
		state = peerHeld
	case workspace.StateResting, workspace.StateWorking:
		state, hasSecret = peerResting, true
		if e.State == peerOffered && !e.Opened {
			if len(e.Made) == 0 || json.Unmarshal(e.Made, &made) != nil || made.ID != e.ID {
				return false
			}
			state = peerOffered
		}
	default:
		return false
	}
	if d.State == workspace.StateWorking {
		if s.handleTaken(e.Handle) {
			return false
		}
		if err := pm.places.Rest(ctx, e.ID); err != nil {
			return false
		}
	}
	if !s.insertChild(&child{handle: e.Handle, id: e.ID, made: made, hash: hash, state: state, opened: e.Opened || state != peerOffered, derivedAt: e.DerivedAt, hasSecret: hasSecret}, next) {
		return false
	}
	return true
}

// keptReason is what derived says of a child the record names and this process cannot open.
const keptReason = "kept by the maker; this process cannot open it"

// peerKept is the state of such a child.
const peerKept = "kept"

// keptKid is a child the record names that was not rebuilt: it stays in the record and is
// listed under its recorded handle, or "?" when that cannot be used.
type keptKid struct {
	e      keptPeer
	handle string
}

// handleTaken says whether the handle is of no use for a rebuilt child: not p<n>, or held
// by a child of this session's book or by an earlier kept one.
func (s *session) handleTaken(h string) bool {
	n, err := strconv.Atoi(strings.TrimPrefix(h, "p"))
	if err != nil || !strings.HasPrefix(h, "p") || n < 1 {
		return true
	}
	b := s.book()
	reg := s.srv.peerReg
	reg.mu.Lock()
	_, taken := b.children[h]
	reg.mu.Unlock()
	if taken {
		return true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, k := range s.keptKids {
		if k.handle == h {
			return true
		}
	}
	return false
}

// keepChild lists a named child that could not be rebuilt, and keeps its record entry.
func (s *session) keepChild(e keptPeer, next int) {
	h := e.Handle
	if s.handleTaken(h) {
		h = "?"
	} else {
		n, _ := strconv.Atoi(strings.TrimPrefix(h, "p"))
		b := s.book()
		s.srv.peerReg.mu.Lock()
		b.next = max(b.next, n, next)
		s.srv.peerReg.mu.Unlock()
	}
	s.mu.Lock()
	s.keptKids = append(s.keptKids, keptKid{e: e, handle: h})
	s.mu.Unlock()
}

// restoreGone lists a child the record names and the maker lost.
func (s *session) restoreGone(e keptPeer, next int) {
	s.insertChild(&child{handle: e.Handle, id: e.ID, state: peerGone, reason: "no longer held", derivedAt: e.DerivedAt}, next)
}

// insertChild puts a rebuilt child in this session's book under its recorded handle, and
// in the registry (with its secret when it has one). A handle taken, or not of the form
// p<n>, is refused.
func (s *session) insertChild(c *child, next int) bool {
	n, err := strconv.Atoi(strings.TrimPrefix(c.handle, "p"))
	if err != nil || !strings.HasPrefix(c.handle, "p") || n < 1 {
		return false
	}
	reg := s.srv.peerReg
	b := s.book()
	reg.mu.Lock()
	if _, taken := b.children[c.handle]; taken {
		reg.mu.Unlock()
		return false
	}
	c.reg, c.parent = reg, s
	b.children[c.handle] = c
	b.order = append(b.order, c.handle)
	b.next = max(b.next, n, next)
	reg.all[c] = struct{}{}
	if c.hasSecret {
		reg.secrets[c.hash] = c
	}
	if c.state == peerGone {
		b.ended = append(b.ended, c.handle)
	}
	reg.mu.Unlock()
	s.mu.Lock()
	if s.issued == nil {
		s.issued = map[string]string{}
	}
	s.issued[c.id] = c.handle
	s.mu.Unlock()
	return true
}

// keptNext is the highest handle number of the kept children, so the numbering of a
// record written with no book goes on after it.
func (s *session) keptNext() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, k := range s.keptKids {
		if v, err := strconv.Atoi(strings.TrimPrefix(k.e.Handle, "p")); err == nil {
			n = max(n, v)
		}
	}
	return n
}
