package box

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ChristopherDavenport/workspace-mcp/connect"

	workspace "github.com/ChristopherDavenport/agentworkspace"
)

// found restarts the server and is a session that found the persistent place again.
func (k *procKit) found() *psession {
	k.t.Helper()
	k.restart()
	p := k.session()
	p.must("make", `{"persistent":true}`)
	return p
}

// record is the parent's record as it is on disk.
func (k *procKit) record() keptPeers {
	k.t.Helper()
	raw, err := os.ReadFile(k.peersFile())
	if err != nil {
		k.t.Fatal(err)
	}
	var rec keptPeers
	if err := json.Unmarshal(raw, &rec); err != nil {
		k.t.Fatal(err)
	}
	return rec
}

// noRecord fails when the parent has a record.
func (k *procKit) noRecord(when string) {
	k.t.Helper()
	if raw, err := os.ReadFile(k.peersFile()); !errors.Is(err, os.ErrNotExist) {
		k.t.Errorf("%s: a record: %s, %v", when, raw, err)
	}
}

// While a persistent parent place lives, a handle it gave is never given again, also by a
// new process that finds the place with no child left.
func TestAHandleIsNotGivenAgainAfterARestart(t *testing.T) {
	for _, tc := range []struct {
		name string
		end  func(k *procKit, parent *psession, d derivedPlace)
	}{
		{"brought", func(k *procKit, parent *psession, d derivedPlace) {
			k.open(d.Secret).must("return", `{}`)
			parent.must("bring", `{"handle":"p1"}`)
		}},
		{"dropped", func(k *procKit, parent *psession, _ derivedPlace) {
			parent.must("drop", `{"handle":"p1"}`)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k := newProcKit(t)
			a := k.parent()
			tc.end(k, a, k.derive(a))
			k.close(a)
			// The record keeps the number and no child.
			if rec := k.record(); rec.Version != keptPeersVersion || rec.Next != 1 || len(rec.Peers) != 0 {
				t.Errorf("the record with no child left: %+v", rec)
			}
			// Twice: a process that found no child keeps the number for the next one.
			for range 2 {
				k.close(k.found())
			}
			b := k.found()
			if d := k.derive(b); d.Handle != "p2" {
				t.Errorf("the next handle: %s, want p2", d.Handle)
			}
		})
	}
}

// A record with no version still gives its number, with no child to carry it.
func TestAnOldRecordWithNoChildGivesItsNumber(t *testing.T) {
	k := newProcKit(t)
	a := k.parent()
	k.derive(a)
	k.close(a)
	a = k.found()
	a.must("drop", `{"handle":"p1"}`)
	k.close(a)
	if err := os.WriteFile(k.peersFile(), []byte(`{"next":7,"peers":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if d := k.derive(k.found()); d.Handle != "p8" {
		t.Errorf("the next handle: %s, want p8", d.Handle)
	}
}

// A record of a later version is left as it is, whatever it holds.
func TestARecordOfALaterVersionWithNoChildIsLeft(t *testing.T) {
	k := newProcKit(t)
	a := k.parent()
	k.derive(a)
	k.close(a)
	later := []byte(`{"version":2,"next":7,"peers":[]}`)
	if err := os.WriteFile(k.peersFile(), later, 0o600); err != nil {
		t.Fatal(err)
	}
	b := k.found()
	if d := k.derive(b); d.Handle != "p8" {
		t.Errorf("the next handle: %s, want p8", d.Handle)
	}
	k.close(b)
	if raw, err := os.ReadFile(k.peersFile()); err != nil || string(raw) != string(later) {
		t.Errorf("the record: %s, %v", raw, err)
	}
}

// next is read from a record alone: absent or not a number it is 0.
func TestNextOfARecord(t *testing.T) {
	for data, want := range map[string]int{
		`{"version":9,"next":7,"peers":{}}`: 7,
		`{"version":9}`:                     0,
		`{"next":"7"}`:                      0,
		`{"next":null}`:                     0,
		`{"next":-3}`:                       0,
		`not a record`:                      0,
	} {
		if got := nextOf([]byte(data)); got != want {
			t.Errorf("nextOf(%s) = %d, want %d", data, got, want)
		}
	}
}

// A write never lowers the number the file holds.
func TestAWriteNeverLowersTheNumber(t *testing.T) {
	k := newProcKit(t)
	a := k.parent()
	k.derive(a)
	rec := k.record()
	rec.Next = 50
	raw, _ := json.Marshal(rec)
	if err := os.WriteFile(k.peersFile(), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	a.must("drop", `{"handle":"p1"}`)
	if got := k.record(); got.Next != 50 || len(got.Peers) != 0 {
		t.Errorf("the record after a write: %+v", got)
	}
}

// failListing sets what the maker's listing of derived places fails with.
func (k *procKit) failListing(err error) {
	k.m.pmu.Lock()
	defer k.m.pmu.Unlock()
	k.m.listErr = err
}

// A listing that fails when the place is found loses no recorded child: the record keeps it
// through the session's writes, and a later process restores it.
func TestAFailedListingAtFindKeepsTheRecordsChildren(t *testing.T) {
	for _, state := range []string{"resting", "held"} {
		t.Run(state, func(t *testing.T) {
			k := newProcKit(t)
			a := k.parent()
			d := k.derive(a)
			child := k.open(d.Secret)
			if state == "held" {
				child.must("return", `{}`)
			} else {
				child.r.Close()
				eventually(t, "the child to rest", func() bool { return k.views(a)["p1"].State == "resting" })
			}
			k.close(a)

			k.restart()
			k.failListing(errors.New("the maker could not list"))
			b := k.session()
			statement := b.must("make", `{"persistent":true}`)
			if !strings.Contains(statement, "1 that the record names are not listed here") {
				t.Errorf("the statement: %s", statement)
			}
			k.failListing(nil)
			if d2 := k.derive(b); d2.Handle != "p2" {
				t.Errorf("the next handle: %s, want p2", d2.Handle)
			}
			b.must("drop", `{"handle":"p2"}`)
			k.derive(b)
			if rec := k.record(); len(rec.Peers) != 2 || rec.Next != 3 {
				t.Errorf("the record: %+v", rec)
			}
			k.close(b)

			c := k.found()
			if v := k.views(c)["p1"]; v.State != state {
				t.Errorf("p1 after the later process: %+v", v)
			}
			if slices.Contains(k.m.dropped, k.m.order[0]) {
				t.Errorf("the maker dropped the recorded child: %v", k.m.dropped)
			}
			if rec := k.record(); len(rec.Peers) != 2 {
				t.Errorf("an entry written twice or lost: %+v", rec)
			}
			if state == "resting" {
				k.open(d.Secret).must("status", `{}`)
			} else {
				c.must("bring", `{"handle":"p1"}`)
			}
		})
	}

	t.Run("a child this server holds is adopted", func(t *testing.T) {
		k := newProcKit(t)
		a := k.parent()
		d := k.derive(a)
		k.open(d.Secret).r.Close()
		eventually(t, "the child to rest", func() bool { return k.views(a)["p1"].State == "resting" })
		k.close(a)
		k.failListing(errors.New("the maker could not list"))
		b := k.session()
		b.must("make", `{"persistent":true}`)
		k.failListing(nil)
		if v := k.views(b)["p1"]; v.State != "resting" {
			t.Errorf("p1: %+v", v)
		}
		k.derive(b)
		if rec := k.record(); len(rec.Peers) != 2 {
			t.Errorf("an entry written twice or lost: %+v", rec)
		}
	})
}

// unlisted is a persistent parent with a resting child p1, found again by a new process
// whose maker cannot list it.
func unlisted(t *testing.T) (*procKit, *psession) {
	t.Helper()
	k := newProcKit(t)
	a := k.parent()
	k.open(k.derive(a).Secret).r.Close()
	eventually(t, "the child to rest", func() bool { return k.views(a)["p1"].State == "resting" })
	k.close(a)
	k.restart()
	k.failListing(errors.New("the maker could not list"))
	b := k.session()
	b.must("make", `{"persistent":true}`)
	return k, b
}

// A child the session could not check blocks the parent's end as a listed one does.
func TestUncheckedChildrenBlockTheParentsEnd(t *testing.T) {
	const unchecked = "1 that its record names could not be checked, since the maker could not list them (p1)"
	for _, end := range []string{"return", "abandon"} {
		for _, listing := range []string{"still failing", "working again"} {
			t.Run(end+", the listing "+listing, func(t *testing.T) {
				k, b := unlisted(t)
				if listing == "working again" {
					k.failListing(nil)
				}
				text, isErr := b.do(end, `{}`)
				if !isErr || !strings.Contains(text, unchecked) || !strings.Contains(text, "make the place again") || !strings.Contains(text, "drop_peers") {
					t.Fatalf("%s without drop_peers: %q, %v", end, text, isErr)
				}
				b.must(end, `{"drop_peers":true}`)
				k.noRecord("after the end")
			})
		}
		t.Run(end+" names a listed child too", func(t *testing.T) {
			k, b := unlisted(t)
			k.derive(b)
			for _, listing := range []string{"still failing", "working again"} {
				if listing == "working again" {
					k.failListing(nil)
				}
				text, isErr := b.do(end, `{}`)
				if !isErr || !strings.Contains(text, unchecked) || !strings.Contains(text, "p2 is offered") {
					t.Errorf("%s, the listing %s: %q, %v", end, listing, text, isErr)
				}
			}
			b.must(end, `{"drop_peers":true}`)
		})
	}

	for name, lose := range map[string]func(k *procKit){
		"reported gone": func(k *procKit) { k.m.kids[k.m.order[0]].state = workspace.StateGone },
		"lost": func(k *procKit) {
			delete(k.m.kids, k.m.order[0])
			k.m.order = nil
		},
	} {
		t.Run("one the maker has "+name+" does not block", func(t *testing.T) {
			k, b := unlisted(t)
			k.m.pmu.Lock()
			k.m.listErr = nil
			lose(k)
			k.m.pmu.Unlock()
			b.must("return", `{}`)
		})
	}

	// The end of a persistent parent's session ends no place, checked or not.
	t.Run("the session's end keeps the place", func(t *testing.T) {
		k, b := unlisted(t)
		k.close(b)
		if _, returned, abandoned := k.m.recorded(); len(returned) != 0 || len(abandoned) != 0 || len(k.m.dropped) != 0 {
			t.Errorf("returned %v, abandoned %v, dropped %v", returned, abandoned, k.m.dropped)
		}
		if rec := k.record(); len(rec.Peers) != 1 || rec.Peers[0].Handle != "p1" {
			t.Errorf("the record: %+v", rec)
		}
	})
}

// A place attached again after it was taken for ended writes its record.
func TestAPlaceAttachedAgainWritesItsRecord(t *testing.T) {
	k := newProcKit(t)
	a := k.parent()
	k.derive(a)
	a.must("drop", `{"handle":"p1"}`)
	k.close(a)
	parents, _, _ := k.m.recorded()
	k.srv.forgetPeers(parents[0])
	k.noRecord("after it was taken for ended")
	b := k.session()
	b.must("make", `{"persistent":true}`)
	k.derive(b)
	if rec := k.record(); len(rec.Peers) != 1 {
		t.Errorf("the record: %+v", rec)
	}
}

// A handle is answered only once its number is on disk: a derive whose record cannot be
// written drops the place, gives the slot back and fails.
func TestADeriveThatCannotBeRecordedFails(t *testing.T) {
	k := newProcKit(t, func(o *Options) { o.Peers.Max = 1 })
	a := k.parent()
	tmp := k.peersFile() + ".tmp"
	if err := os.MkdirAll(filepath.Dir(tmp), 0o700); err != nil {
		t.Fatal(err)
	}
	mkdirTmp(t, tmp)
	token, verifier := mintToken(t)
	args := `{"verifier":"` + verifier + `"}`
	_, err := a.r.Call(bounded(t), call("derive", args))
	if connect.Reason(err) != ReasonRecordWriteFailed {
		t.Fatalf("derive with an unwritable record: %v", err)
	}
	if text, isErr := a.do("derive", args); !isErr || text != deriveWrite {
		t.Errorf("the refusal: %q, %v", text, isErr)
	}
	if ids := k.m.ids(); len(ids) != 2 || !slices.Equal(k.m.dropped, ids) {
		t.Errorf("derived %v, dropped %v", ids, k.m.dropped)
	}
	if v := k.views(a); len(v) != 0 {
		t.Errorf("a failed derive is listed: %+v", v)
	}
	if text, isErr := k.tryOpen(token); !isErr || !strings.Contains(text, opensNothing) {
		t.Errorf("the token of a failed derive: %q, %v", text, isErr)
	}
	if err := os.Remove(tmp); err != nil {
		t.Fatal(err)
	}
	// The slot and the verifier are free; the numbers of the failed derives are not given.
	d := decodeAs[DeriveResult](t, a.must("derive", args))
	if d.Handle != "p3" || k.record().Next != 3 {
		t.Errorf("after the write works again: %s, %+v", d.Handle, k.record())
	}
}

// Only a persistent place has a record, so only its end is remembered.
func TestOnlyAPersistentPlaceIsRememberedAsEnded(t *testing.T) {
	k := newPeerKit(t, func(o *Options) { o.StateDir = t.TempDir() })
	p := k.parent()
	k.derive(p)
	p.must("return", `{"drop_peers":true}`)
	k.srv.peersFileMu.Lock()
	defer k.srv.peersFileMu.Unlock()
	if len(k.srv.records) != 0 {
		t.Errorf("a throwaway place is remembered: %v", k.srv.records)
	}
}

// A listing that fails when the place is found does not start the numbering over.
func TestAFailedListingAtFindKeepsTheNumber(t *testing.T) {
	k := newProcKit(t)
	a := k.parent()
	k.derive(a)
	a.must("drop", `{"handle":"p1"}`)
	k.close(a)
	k.restart()
	k.m.pmu.Lock()
	k.m.listErr = errors.New("the maker could not list")
	k.m.pmu.Unlock()
	b := k.session()
	b.must("make", `{"persistent":true}`)
	k.m.pmu.Lock()
	k.m.listErr = nil
	k.m.pmu.Unlock()
	if d := k.derive(b); d.Handle != "p2" {
		t.Errorf("the next handle: %s, want p2", d.Handle)
	}
}

// A parent that never derived writes no record.
func TestAParentThatNeverDerivedWritesNoRecord(t *testing.T) {
	k := newProcKit(t)
	a := k.parent()
	k.views(a)
	k.close(a)
	k.noRecord("after the first session")
	b := k.found()
	k.views(b)
	k.close(b)
	k.noRecord("after a find")
}

// lateWrite is a write of the record as a change of a child that comes after the parent's
// end would make it.
func (k *procKit) lateWrite() {
	k.t.Helper()
	k.srv.peersFileMu.Lock()
	defer k.srv.peersFileMu.Unlock()
	if err := k.srv.writeRecord(k.peersFile(), keptPeers{Version: keptPeersVersion, Next: 1}); err != nil {
		k.t.Fatal(err)
	}
}

// The record goes when the parent place ends, and a late write does not bring it back.
func TestTheRecordGoesWithItsParentPlace(t *testing.T) {
	for _, tc := range []struct {
		name string
		end  func(k *procKit, parent *psession, d derivedPlace)
	}{
		{"returned with no child left", func(_ *procKit, a *psession, _ derivedPlace) {
			a.must("drop", `{"handle":"p1"}`)
			a.must("return", `{}`)
		}},
		{"returned with a live child", func(_ *procKit, a *psession, _ derivedPlace) {
			a.must("return", `{"drop_peers":true}`)
		}},
		{"abandoned with no child left", func(_ *procKit, a *psession, _ derivedPlace) {
			a.must("drop", `{"handle":"p1"}`)
			a.must("abandon", `{}`)
		}},
		{"abandoned with a live child", func(_ *procKit, a *psession, _ derivedPlace) {
			a.must("abandon", `{"drop_peers":true}`)
		}},
		{"found over by a sweep", func(k *procKit, a *psession, _ derivedPlace) {
			a.must("drop", `{"handle":"p1"}`)
			k.close(a)
			parents, _, _ := k.m.recorded()
			k.m.pmu.Lock()
			k.m.swept = []workspace.Swept{{ID: parents[0], Action: "returned"}}
			k.m.pmu.Unlock()
			k.session().must("sweep", `{}`)
		}},
		{"ended elsewhere, as a child's session learns", func(k *procKit, _ *psession, d derivedPlace) {
			child := k.open(d.Secret)
			parents, _, _ := k.m.recorded()
			k.m.pmu.Lock()
			k.m.ended[parents[0]] = "gone"
			k.m.pmu.Unlock()
			if err := child.r.Close(); err != nil {
				k.t.Fatal(err)
			}
			eventually(k.t, "the record to go", func() bool {
				_, err := os.Stat(k.peersFile())
				return errors.Is(err, os.ErrNotExist)
			})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k := newProcKit(t)
			a := k.parent()
			tc.end(k, a, k.derive(a))
			k.noRecord("after the end")
			k.lateWrite()
			k.noRecord("after a later write")
		})
	}
}

// pruneKept keeps the peers record of a place that exists, however old, and removes that of
// one that does not.
func TestAnOldPeersRecordOfALivePlaceIsKept(t *testing.T) {
	state := t.TempDir()
	kd := filepath.Join(state, "box-kept")
	if err := os.MkdirAll(kd, 0o700); err != nil {
		t.Fatal(err)
	}
	const live, dead = "0123456789ab", "ba9876543210"
	old := time.Now().Add(-maxKeptAge - time.Hour)
	for _, name := range []string{live + ".peers.json", live + ".json", dead + ".peers.json"} {
		p := filepath.Join(kd, name)
		if err := os.WriteFile(p, []byte(`{"version":1,"next":1}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}
	(&Server{o: Options{StateDir: state, PlaceExists: func(id string) bool { return id == live }}}).pruneKept()
	for name, want := range map[string]bool{live + ".peers.json": true, live + ".json": false, dead + ".peers.json": false} {
		if _, err := os.Stat(filepath.Join(kd, name)); (err == nil) != want {
			t.Errorf("%s kept: %v, want %v", name, err == nil, want)
		}
	}
}

// The cap counts a session's own derives, not the numbering it took over.
func TestTheDeriveCapDoesNotCountEarlierSessions(t *testing.T) {
	k := newProcKit(t)
	a := k.parent()
	k.derive(a)
	a.must("drop", `{"handle":"p1"}`)
	k.close(a)
	rec := k.record()
	rec.Next = maxDerives + 10
	raw, _ := json.Marshal(rec)
	if err := os.WriteFile(k.peersFile(), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if d := k.derive(k.found()); d.Handle != "p267" {
		t.Errorf("the next handle: %s, want p267", d.Handle)
	}
}
