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
// opened it and no token for it was ever made. A child the record names is never
// dropped, only kept (restoreChild). The record also holds the number of the last handle
// given, so it stays with no child in it until the parent place ends (forgetPeers): a
// handle is not given again while the place lives. A record whose place directory is gone
// is removed at start and at each sweep, and one whose directory is there is not pruned by
// age (pruneKept, Options.PlaceExists).

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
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
	// orphan says no record names the child: it is the maker's listing alone (not in the
	// file). Its resting or working place is kept, whatever the maker says of it.
	orphan bool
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
	b *book
}

func (s *session) recordState() recordState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return recordState{b: s.peers}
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
			if (c.state == peerOffered || c.state == peerKept) && !c.opened && c.made.ID != "" {
				e.Made, _ = json.Marshal(c.made)
			}
			rec.Peers = append(rec.Peers, e)
		}
		// What the record named and this session could not check is written through as it
		// was, unless the book holds a child of that place after all.
		for _, e := range b.unchecked {
			held := false
			for _, c := range b.children {
				held = held || c.id == e.ID
			}
			if !held {
				rec.Peers = append(rec.Peers, e)
			}
		}
	}
	return rec
}

// writeRecord is writeKept, unless the record's place has ended (forgetPeers), when nothing
// is written: a late change of a child must not bring the file back. It never lowers the
// number: the larger of the file's next and the record's is written. That holds among the
// writes of this server alone (the caller holds peersFileMu); reading and writing are not
// atomic between two server processes.
func (r *Server) writeRecord(path string, rec keptPeers) error {
	if r.records[path] {
		return nil
	}
	if data, err := os.ReadFile(path); err == nil {
		rec.Next = max(rec.Next, nextOf(data))
	}
	return writeKept(path, rec)
}

// nextOf is the member next of a record, read alone, so that it is had from a record of any
// version; absent or not a number it is 0.
func nextOf(data []byte) int {
	var rec struct {
		Next json.RawMessage `json:"next"`
	}
	var n int
	if json.Unmarshal(data, &rec) != nil || json.Unmarshal(rec.Next, &n) != nil {
		return 0
	}
	return max(n, 0)
}

// noteRecord remembers that this server attached the persistent place, the only kind that
// has a record, so that the place's end can stop later writes of it.
func (r *Server) noteRecord(id string) {
	if r.o.StateDir == "" || !placeIDRE.MatchString(id) {
		return
	}
	r.peersFileMu.Lock()
	defer r.peersFileMu.Unlock()
	if r.records == nil {
		r.records = map[string]bool{}
	}
	// A place being attached lives, also one that was once reported gone by mistake.
	r.records[r.peersPath(id)] = false
}

// writeKept writes the record atomically (a temporary file, then a rename), mode 0600. A
// record with no children keeps the numbering's high mark, so that a handle is not given
// again by a later process; one with no children and no handle ever given removes the file.
func writeKept(path string, rec keptPeers) error {
	if len(rec.Peers) == 0 && rec.Next == 0 {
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

// persistPeers writes the parent session's live children and the numbering of its handles,
// when the session holds a persistent place and the box has a state directory. With no
// child left the file keeps the numbering alone; a parent that never derived has no file,
// and a place that has ended has none again. A throwaway parent writes nothing. The latest
// state wins: the snapshot is taken under the file's lock. A failed write is not reported:
// the next change writes again, and most callers ignore the error. derive does not, since a
// handle is answered only once its number is on disk; reissue, which must not change memory
// unless the file says so, writes by itself.
func (r *Server) persistPeers(p *session) error {
	path, ok := r.keptTarget(p)
	if !ok {
		return nil
	}
	r.peersFileMu.Lock()
	defer r.peersFileMu.Unlock()
	reg := r.peerReg
	st := p.recordState()
	reg.mu.Lock()
	rec := r.snapshot(st, nil, [sha256.Size]byte{})
	reg.mu.Unlock()
	return r.writeRecord(path, rec)
}

// loadPeers reads what an earlier process recorded of the place's children. The second
// result is false for a record of a version this server does not know: nothing of it is read
// but next (nextOf), so that the numbering goes on, and the caller leaves every place and
// the file as they are.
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
		return keptPeers{Next: nextOf(b)}, false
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

// forgetPeers removes the file when the parent place has ended, and lets nothing write it
// again in this process.
func (r *Server) forgetPeers(id string) {
	if r.o.StateDir == "" || !placeIDRE.MatchString(id) {
		return
	}
	r.peersFileMu.Lock()
	defer r.peersFileMu.Unlock()
	path := r.peersPath(id)
	// A place this server never attached as persistent has no writer here to stop.
	if _, ok := r.records[path]; ok {
		r.records[path] = true
	}
	_ = os.Remove(path)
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
// still holds, from the maker's state, and always puts it in the session's book: a child the
// record names is never dropped for being unusable, and none is left with no handle.
//
//   - resting (or working, which nobody holds now, so the maker is asked to rest it first) is
//     openable with its token; held is bring-able; brought can be brought again; an offered
//     one nobody opened stays offered.
//   - A child with no usable hash (an old record, a hash that is not one, a hash two children
//     share) has none and opens only after reissue.
//   - A child that cannot be made one of those (it was never opened and the record has not the
//     statement its first opening needs, or the maker could not rest it) is in the state
//     "kept": the maker holds it, this process cannot open it, and drop ends it.
//   - A handle that is not p<n> or is taken goes to the next free one, and the statement says
//     so (renamed).
func (s *session) restoreChild(ctx context.Context, pm peerMaker, e keptPeer, d workspace.DerivedChild, next int) {
	var hash [sha256.Size]byte
	hashed := e.Hash != ""
	if hashed {
		raw, err := hex.DecodeString(e.Hash)
		if err != nil || len(raw) != sha256.Size {
			hashed = false
		} else {
			copy(hash[:], raw)
		}
	}
	state, hasSecret := peerKept, false
	var made workspace.Made
	switch d.State {
	case workspace.StateHeld:
		state = peerHeld
	case workspace.StateBrought:
		state = peerBrought
	case workspace.StateResting, workspace.StateWorking:
		state, hasSecret = peerResting, hashed
		if !e.Opened && (e.State == peerOffered || e.State == peerKept) {
			if len(e.Made) == 0 || json.Unmarshal(e.Made, &made) != nil || made.ID != e.ID {
				state, hasSecret = peerKept, false
				made = workspace.Made{}
			} else if e.State == peerOffered {
				state = peerOffered
			}
		}
		switch {
		case e.orphan:
			// Nothing names it, so nothing may open it: only drop and derived reach it.
			state, hasSecret = peerKept, false
		case d.State == workspace.StateWorking:
			if err := pm.places.Rest(ctx, e.ID); err != nil {
				state, hasSecret = peerKept, false
			}
		}
	}
	s.insertChild(&child{handle: e.Handle, id: e.ID, made: made, hash: hash, state: state, opened: e.Opened || state == peerResting || state == peerHeld, derivedAt: e.DerivedAt, hasSecret: hasSecret, reason: map[bool]string{true: keptReason}[state == peerKept]}, next)
}

// keptReason is what derived says of a child the maker holds and this process cannot open.
const keptReason = "kept by the maker; this process cannot open it: drop it"

// peerKept is the state of such a child.
const peerKept = "kept"

// restoreGone lists a child the record names and the maker lost.
func (s *session) restoreGone(e keptPeer, next int) {
	s.insertChild(&child{handle: e.Handle, id: e.ID, state: peerGone, reason: "no longer held", derivedAt: e.DerivedAt}, next)
}

// insertChild puts a rebuilt child in this session's book under its recorded handle, and
// in the registry (with its verifier when it has one). A handle taken, or not of the form
// p<n>, is refused.
func (s *session) insertChild(c *child, next int) bool {
	reg := s.srv.peerReg
	b := s.book()
	reg.mu.Lock()
	n, err := strconv.Atoi(strings.TrimPrefix(c.handle, "p"))
	_, taken := b.children[c.handle]
	if err != nil || !strings.HasPrefix(c.handle, "p") || n < 1 || taken {
		// A handle of no use takes the next free one.
		was := c.handle
		b.next = max(b.next, next)
		for {
			b.next++
			if _, used := b.children["p"+strconv.Itoa(b.next)]; !used {
				break
			}
		}
		c.handle = "p" + strconv.Itoa(b.next)
		n = b.next
		if was != "" {
			s.mu.Lock()
			s.renamed = append(s.renamed, oneToken(was)+" is now "+c.handle)
			s.mu.Unlock()
		}
	}
	c.reg, c.parent = reg, s
	b.children[c.handle] = c
	b.order = append(b.order, c.handle)
	b.next = max(b.next, n, next)
	reg.all[c] = struct{}{}
	// One restored hash must not take another child's place in the lookup: a hash some
	// other child holds already is nobody's, and this child needs reissue.
	// Neither child keeps a hash two share, as at load (loadPeers): both need reissue.
	if c.hasSecret {
		if other, taken := reg.secrets[c.hash]; taken {
			delete(reg.secrets, c.hash)
			other.hasSecret = false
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
