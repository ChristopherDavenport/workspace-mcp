package box

// What a persistent parent place keeps of its derived places across processes. The
// registry of secrets is in memory, so a harness that resumes a session in a new process
// would lose every peer's unbrought work although the maker still holds the places. For a
// persistent parent alone, the box writes, in its state directory beside the place's kept
// record (box-kept/<place id>.peers.json, mode 0600, on the host and never in a place),
// per child: its handle, its verifier (the SHA-256 of its place token, never the token; none
// for a child that needs reissue), its place id, the state last known and when it was derived,
// under a format version. A process that finds the parent again rebuilds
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
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	workspace "github.com/ChristopherDavenport/agentworkspace"
)

// keptPeersVersion is the format this release writes. A file with no version is the
// format before place tokens: its hashes were of secrets the box made and gave out, so
// none of them is read (see loadPeers), and each child it names opens only after
// reissue. A file of a later version is not read at all.
const keptPeersVersion = 1

// keptPeers is the file: the format's version, the numbering's high mark and the live
// children.
type keptPeers struct {
	Version int        `json:"version"`
	Next    int        `json:"next"`
	Peers   []keptPeer `json:"peers"`
}

// keptPeer is one child. Hash is the hex verifier (SHA-256 of the place token), or empty
// for a child that has none to open with (it needs reissue). Made is kept only for a
// child nobody opened yet (its first opening needs the statement Derive made).
type keptPeer struct {
	Handle    string          `json:"handle"`
	Hash      string          `json:"hash,omitempty"`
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

// keptTarget is the path of the parent session's record, when the session is one whose
// children are recorded: a persistent, made, non-derived place, with a state directory.
// A session that read a record of a version it does not know records nothing, so that
// the file is left as it is.
func (r *Server) keptTarget(p *session) (path string, ok bool) {
	if r.o.StateDir == "" || p == nil {
		return "", false
	}
	p.mu.Lock()
	persist, made, m, isChild, refused := p.persist, p.made, p.m, p.child != nil, p.keptRefused
	p.mu.Unlock()
	if !persist || !made || isChild || refused || !placeIDRE.MatchString(m.ID) {
		return "", false
	}
	return r.peersPath(m.ID), true
}

// recordState is what a session holds of its children's record, read under the
// session's own lock before the registry's is taken (the two are never held in the other
// order).
type recordState struct {
	b        *book
	keptKids []keptKid
	keptNext int
}

func (s *session) recordState() recordState {
	s.mu.Lock()
	b, kids := s.peers, slices.Clone(s.keptKids)
	s.mu.Unlock()
	return recordState{b: b, keptKids: kids, keptNext: s.keptNext()}
}

// snapshot is the record of the parent session's live children; the caller holds
// reg.mu. When with is not nil its hash in the record is hash (and it has one): what a
// reissue is about to make true.
func (r *Server) snapshot(st recordState, with *child, hash [sha256.Size]byte) keptPeers {
	b := st.b
	rec := keptPeers{Version: keptPeersVersion}
	if b != nil {
		rec.Next = b.next
		for _, h := range b.order {
			c := b.children[h]
			// A brought place is not kept: its work is in the parent's repositories.
			if c == nil || c.state == peerGone || c.state == peerBrought || c.id == "" {
				continue
			}
			hs, has := c.hash, c.hasSecret
			if c == with {
				hs, has = hash, true
			}
			e := keptPeer{Handle: c.handle, ID: c.id, State: c.state, Opened: c.opened, DerivedAt: c.derivedAt}
			if has {
				e.Hash = hex.EncodeToString(hs[:])
			}
			if c.state == peerOffered && !c.opened {
				e.Made, _ = json.Marshal(c.made)
			}
			rec.Peers = append(rec.Peers, e)
		}
	}
	// A child the record names and this process could not open stays named.
	for _, k := range st.keptKids {
		rec.Peers = append(rec.Peers, k.e)
	}
	rec.Next = max(rec.Next, st.keptNext)
	return rec
}

// writeKept writes the record atomically (a temporary file, then a rename), mode 0600; a
// record with no children removes the file.
func writeKept(path string, rec keptPeers) error {
	if len(rec.Peers) == 0 {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// persistPeers writes the parent session's live children, when the session holds a
// persistent place and the box has a state directory; with none to write it removes the
// file. A throwaway parent writes nothing. The latest state wins: the snapshot is taken
// under the file's lock. A failed write is not reported: the next change writes again
// (reissue, which must not change memory unless the file says so, writes by itself).
func (r *Server) persistPeers(p *session) {
	path, ok := r.keptTarget(p)
	if !ok {
		return
	}
	r.peersFileMu.Lock()
	defer r.peersFileMu.Unlock()
	reg := r.peerReg
	st := p.recordState()
	reg.mu.Lock()
	rec := r.snapshot(st, nil, [sha256.Size]byte{})
	reg.mu.Unlock()
	_ = writeKept(path, rec)
}

// loadPeers reads what an earlier process recorded of the place's children. The second
// result is false for a record of a version this server does not know: it is not read, and
// the caller leaves every place and the file as they are.
//
// A record of the old format (no version) has its hashes dropped: they were of secrets the
// box gave out, and such a secret must not open a place any more, so the child is loaded
// with no hash, invisible to the bearer lookup, and opens only after reissue. So are both
// children of two that share a hash (a hash is one place's credential or nobody's).
func (r *Server) loadPeers(id string) (keptPeers, bool) {
	var rec keptPeers
	if r.o.StateDir == "" || !placeIDRE.MatchString(id) {
		return rec, true
	}
	b, err := os.ReadFile(r.peersPath(id))
	if err != nil || json.Unmarshal(b, &rec) != nil {
		return keptPeers{}, true
	}
	if rec.Version > keptPeersVersion {
		return keptPeers{}, false
	}
	if rec.Version < keptPeersVersion {
		for i := range rec.Peers {
			rec.Peers[i].Hash = ""
		}
	}
	seen := map[string]int{}
	for _, e := range rec.Peers {
		if e.Hash != "" {
			seen[e.Hash]++
		}
	}
	for i, e := range rec.Peers {
		if seen[e.Hash] > 1 {
			rec.Peers[i].Hash = ""
		}
	}
	rec.Version = keptPeersVersion
	return rec, true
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
	// No hash is a child that opens only after reissue (see loadPeers).
	hashed := e.Hash != ""
	if hashed {
		raw, err := hex.DecodeString(e.Hash)
		if err != nil || len(raw) != sha256.Size {
			return false
		}
		copy(hash[:], raw)
	}
	state, hasSecret := "", false
	var made workspace.Made
	switch d.State {
	case workspace.StateHeld:
		state = peerHeld
	case workspace.StateResting, workspace.StateWorking:
		state, hasSecret = peerResting, hashed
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
	// One restored hash must not take another child's place in the lookup: a hash some
	// other child holds already is nobody's, and this child needs reissue.
	if c.hasSecret {
		if _, taken := reg.secrets[c.hash]; taken {
			c.hasSecret = false
		} else {
			reg.secrets[c.hash] = c
		}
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
