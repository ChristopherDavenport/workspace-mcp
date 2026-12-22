package box

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ChristopherDavenport/workspace-mcp/connect"

	workspace "github.com/ChristopherDavenport/agentworkspace"
)

// procKit is a persistent kit with a state directory, whose server can be ended and
// started again over the same maker and state: a new process.
type procKit struct {
	*persistentKit
	opts  Options
	state string
}

func newProcKit(t *testing.T, edits ...func(*Options)) *procKit {
	t.Helper()
	pk := &persistentKit{}
	state := t.TempDir()
	var opts Options
	pk.peerKit = newPeerKit(t, func(o *Options) {
		o.Allow.Persistent = true
		o.StateDir = state
		o.Persistent = func(context.Context, string) (workspace.Made, bool, error) {
			pk.mu.Lock()
			defer pk.mu.Unlock()
			if pk.stored != nil {
				return *pk.stored, true, nil
			}
			return workspace.Made{}, false, nil
		}
		for _, e := range edits {
			e(o)
		}
		opts = *o
	})
	return &procKit{persistentKit: pk, opts: opts, state: state}
}

// restart ends the server (the process exits) and starts another over the same maker and
// state; the sessions of the kit are the new server's from now on.
func (k *procKit) restart() {
	k.t.Helper()
	_ = closeWithin(k.t, k.srv)
	srv, err := NewServer(k.opts)
	if err != nil {
		k.t.Fatal(err)
	}
	k.t.Cleanup(func() { closeWithin(k.t, srv) })
	k.srv = srv
}

func (k *procKit) peersFile() string {
	k.t.Helper()
	parents, _, _ := k.m.recorded()
	return filepath.Join(k.state, "box-kept", parents[0]+".peers.json")
}

// A harness that resumes a persistent parent in a new process finds its peers again: a
// resting one opens with the old secret and has its work; a held one is brought.
func TestAPersistentParentsPeersSurviveANewProcess(t *testing.T) {
	t.Run("a resting child", func(t *testing.T) {
		k := newProcKit(t)
		a := k.parent()
		d := k.derive(a)
		child := k.open(d.Secret)
		child.must("write", `{"path":"w.txt","content":"kept work"}`)
		child.r.Close()
		eventually(t, "the child to rest", func() bool { return k.views(a)["p1"].State == "resting" })
		k.close(a)

		// The record holds the hash of the secret, never the secret, and no place of the child.
		raw, err := os.ReadFile(k.peersFile())
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256([]byte(d.Secret))
		if strings.Contains(string(raw), d.Secret) || !strings.Contains(string(raw), hex.EncodeToString(sum[:])) {
			t.Errorf("the record: %s", raw)
		}
		k.restart()

		b := k.session()
		b.must("make", `{"persistent":true}`)
		if v := k.views(b)["p1"]; v.State != "resting" {
			t.Fatalf("p1 after the new process: %+v", v)
		}
		// A wrong secret still opens nothing.
		if text, isErr := k.tryOpen("nope"); !isErr || !strings.Contains(text, opensNothing) {
			t.Errorf("a wrong secret: %q, %v", text, isErr)
		}
		again := k.open(d.Secret)
		if got := again.must("read", `{"path":"w.txt"}`); !strings.Contains(got, "kept work") {
			t.Errorf("the reopened place's work: %q", got)
		}
		if v := k.views(b)["p1"]; v.State != "working" {
			t.Errorf("after the redeem: %+v", v)
		}
		again.must("return", `{}`)
		if v := k.views(b)["p1"]; v.State != "held" {
			t.Errorf("after the return: %+v", v)
		}
		b.must("bring", `{"handle":"p1"}`)
		if next := k.derive(b); next.Handle != "p2" {
			t.Errorf("the next handle: %+v", next)
		}
		k.noLeak(b, []string{d.Secret}, true)
	})

	t.Run("a held child", func(t *testing.T) {
		k := newProcKit(t)
		a := k.parent()
		d := k.derive(a)
		k.open(d.Secret).must("return", `{}`)
		k.close(a)
		k.restart()
		b := k.session()
		b.must("make", `{"persistent":true}`)
		if v := k.views(b)["p1"]; v.State != "held" || len(v.Heads) != 1 {
			t.Fatalf("p1 after the new process: %+v", v)
		}
		b.must("bring", `{"handle":"p1"}`)
		// The secret of a held place opens nothing.
		if text, isErr := k.tryOpen(d.Secret); !isErr || !strings.Contains(text, opensNothing) {
			t.Errorf("the secret of a held place: %q, %v", text, isErr)
		}
	})

	t.Run("a child the maker lost is gone", func(t *testing.T) {
		k := newProcKit(t)
		a := k.parent()
		d := k.derive(a)
		k.open(d.Secret).r.Close()
		eventually(t, "the child to rest", func() bool { return k.views(a)["p1"].State == "resting" })
		k.close(a)
		k.restart()
		k.m.pmu.Lock()
		delete(k.m.kids, k.m.order[0])
		k.m.order = nil
		k.m.pmu.Unlock()
		b := k.session()
		b.must("make", `{"persistent":true}`)
		if v := k.views(b)["p1"]; v.State != "gone" || v.Reason != "no longer held" {
			t.Errorf("p1: %+v", v)
		}
		if text, isErr := k.tryOpen(d.Secret); !isErr || !strings.Contains(text, opensNothing) {
			t.Errorf("the secret of a lost place: %q, %v", text, isErr)
		}
	})

	t.Run("a child the record does not name is dropped", func(t *testing.T) {
		k := newProcKit(t)
		a := k.parent()
		d := k.derive(a)
		k.open(d.Secret).r.Close()
		eventually(t, "the child to rest", func() bool { return k.views(a)["p1"].State == "resting" })
		parentID, _, _ := k.m.recorded()
		const unknown = "abcdef0123ff"
		k.m.pmu.Lock()
		k.m.kids[unknown] = &fakeKid{id: unknown, parent: parentID[0], state: workspace.StateResting}
		k.m.order = append(k.m.order, unknown)
		k.m.pmu.Unlock()
		k.close(a)
		k.restart()
		b := k.session()
		b.must("make", `{"persistent":true}`)
		if len(k.m.dropped) != 1 || k.m.dropped[0] != unknown {
			t.Errorf("the maker dropped %v; want only the unrecorded child", k.m.dropped)
		}
		if v := k.views(b)["p1"]; v.State != "resting" {
			t.Errorf("p1: %+v", v)
		}
	})

	t.Run("a brought child is not rebuilt, and the record names no child", func(t *testing.T) {
		k := newProcKit(t)
		a := k.parent()
		d := k.derive(a)
		k.open(d.Secret).must("return", `{}`)
		a.must("bring", `{"handle":"p1"}`)
		k.close(a)
		if rec := k.record(); len(rec.Peers) != 0 || rec.Next != 1 {
			t.Errorf("the record of a parent whose child was brought: %+v", rec)
		}
	})
}

// A throwaway parent's children end with the process: no record is written.
func TestAThrowawayParentWritesNoPeerRecord(t *testing.T) {
	state := t.TempDir()
	k := newPeerKit(t, func(o *Options) { o.StateDir = state })
	parent := k.parent()
	d := k.derive(parent)
	k.open(d.Secret).r.Close()
	eventually(t, "the child to rest", func() bool { return k.views(parent)["p1"].State == "resting" })
	files, _ := filepath.Glob(filepath.Join(state, "box-kept", "*.peers.json"))
	if len(files) != 0 {
		t.Errorf("a throwaway parent wrote %v", files)
	}
}

// editRecord rewrites the first entry of the parent's record.
func (k *procKit) editRecord(edit func(map[string]any)) {
	k.t.Helper()
	raw, err := os.ReadFile(k.peersFile())
	if err != nil {
		k.t.Fatal(err)
	}
	var rec map[string]any
	if err := json.Unmarshal(raw, &rec); err != nil {
		k.t.Fatal(err)
	}
	edit(rec["peers"].([]any)[0].(map[string]any))
	raw, _ = json.Marshal(rec)
	if err := os.WriteFile(k.peersFile(), raw, 0o600); err != nil {
		k.t.Fatal(err)
	}
}

// A child the record names is never dropped for being unusable, and none is left with no handle:
// a hash that is not one means the child has none (it needs reissue), a handle of no use goes to
// the next free one, and a child this process cannot open is kept, in the book, where drop
// ends it.
func TestAChildTheRecordNamesIsRebuiltWhateverIsWrongWithItsEntry(t *testing.T) {
	for _, tc := range []struct {
		name, handle, state string
		edit                func(map[string]any)
		note                string
	}{
		{"a bad hash", "p1", "resting", func(e map[string]any) { e["hash"] = "zz" }, ""},
		{"a malformed handle", "p2", "resting", func(e map[string]any) { e["handle"] = "x1" }, "handles renumbered"},
		{"an unopened child with no statement to open it by", "p1", "kept", func(e map[string]any) {
			e["state"] = "offered"
			delete(e, "opened")
			delete(e, "made")
		}, "could not be opened by this process"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k := newProcKit(t)
			a := k.parent()
			d := k.derive(a)
			k.open(d.Secret).r.Close()
			eventually(t, "the child to rest", func() bool { return k.views(a)["p1"].State == "resting" })
			k.close(a)
			k.editRecord(tc.edit)
			k.restart()
			b := k.session()
			statement := b.must("make", `{"persistent":true}`)
			if len(k.m.dropped) != 0 {
				t.Errorf("the maker dropped %v; a named child is never dropped", k.m.dropped)
			}
			v := k.views(b)[tc.handle]
			if v.State != tc.state {
				t.Errorf("the child as derived lists it: %+v", v)
			}
			if tc.state == "kept" && v.Reason != keptReason {
				t.Errorf("reason %q", v.Reason)
			}
			if tc.note != "" && !strings.Contains(statement, tc.note) {
				t.Errorf("the statement says nothing of it: %s", statement)
			}
			raw, err := os.ReadFile(k.peersFile())
			if err != nil || !strings.Contains(string(raw), k.m.order[0]) {
				t.Errorf("the record no longer names the child: %s, %v", raw, err)
			}
			// Whatever it is, the child has a road: reissue (a resting one) or drop (any).
			_, nv := mintToken(t)
			if tc.state == "resting" {
				b.must("reissue", reissueArgsFor(tc.handle, nv))
			} else if text, isErr := b.do("reissue", reissueArgsFor(tc.handle, nv)); !isErr || reasonSentence(text) != reissueKept {
				t.Errorf("reissue of a kept child: %q, %v", text, isErr)
			}
			if got := decodeAs[DropResult](t, b.must("drop", `{"handle":"`+tc.handle+`"}`)); got.Handle != tc.handle {
				t.Errorf("drop: %+v", got)
			}
			if len(k.m.dropped) != 1 {
				t.Errorf("the maker dropped %v", k.m.dropped)
			}
		})
	}
}

func reasonSentence(text string) string { return text }

// A child the maker reports as working at find was left by a crashed process: it is
// rested first and the old secret opens it. If the rest fails it is kept, not dropped.
func TestAWorkingChildAtFindIsRestedFirst(t *testing.T) {
	t.Run("rested and opened with the old secret", func(t *testing.T) {
		k := newProcKit(t)
		a := k.parent()
		d := k.derive(a)
		k.close(a) // the child was never opened: the maker has it working
		k.restart()
		b := k.session()
		b.must("make", `{"persistent":true}`)
		k.m.pmu.Lock()
		rested := slices.Clone(k.m.rested)
		k.m.pmu.Unlock()
		if len(rested) != 1 {
			t.Fatalf("rested %v, want the child once", rested)
		}
		if v := k.views(b)["p1"]; v.State != "offered" && v.State != "resting" {
			t.Fatalf("p1 after the find: %+v", v)
		}
		k.open(d.Secret).must("status", `{}`)
	})
	t.Run("a rest that fails keeps the child", func(t *testing.T) {
		k := newProcKit(t, func(o *Options) { o.Peers.Max = 1 })
		a := k.parent()
		k.derive(a)
		k.close(a)
		k.restart()
		k.m.restErr = errors.New("the maker could not rest it")
		b := k.session()
		b.must("make", `{"persistent":true}`)
		if len(k.m.dropped) != 0 {
			t.Errorf("dropped %v", k.m.dropped)
		}
		if v := k.views(b)["p1"]; v.State != "kept" {
			t.Errorf("p1: %+v", v)
		}
		// It holds a slot against the cap, bring and reissue refuse it by reason, a new process
		// still finds it kept (the record names it), and drop ends it.
		_, nv := mintToken(t)
		for tool, args := range map[string]string{"reissue": reissueArgsFor("p1", nv), "bring": `{"handle":"p1"}`} {
			res, err := b.r.Call(bounded(t), call(tool, args))
			_ = res
			if connect.Reason(err) != ReasonKept {
				t.Errorf("%s of a kept child: %v", tool, err)
			}
		}
		if res, err := b.r.Call(bounded(t), call("derive", `{"verifier":"`+nv+`"}`)); connect.Reason(err) != ReasonCap {
			t.Errorf("a kept child holds no slot: %v %v", res, err)
		}
		k.restart()
		c := k.session()
		c.must("make", `{"persistent":true}`)
		if v := k.views(c)["p1"]; v.State != "kept" {
			t.Errorf("p1 after another restart: %+v", v)
		}
		k.m.restErr = nil
		if got := decodeAs[DropResult](t, c.must("drop", `{"handle":"p1"}`)); got.Was != "kept" {
			t.Errorf("drop: %+v", got)
		}
		if v := k.views(c)["p1"]; v.State != "gone" {
			t.Errorf("p1 after drop: %+v", v)
		}
	})
}

// A record that names a child the maker lists under another parent does not touch
// that child.
func TestARecordNamingAnotherParentsChildDropsNothing(t *testing.T) {
	k := newProcKit(t)
	a := k.parent()
	d := k.derive(a)
	k.open(d.Secret).r.Close()
	eventually(t, "the child to rest", func() bool { return k.views(a)["p1"].State == "resting" })
	k.close(a)
	k.m.pmu.Lock()
	k.m.kids[k.m.order[0]].parent = "otherparent01"
	k.m.pmu.Unlock()
	k.restart()
	b := k.session()
	b.must("make", `{"persistent":true}`)
	if len(k.m.dropped) != 0 {
		t.Errorf("dropped %v: the child is another parent's", k.m.dropped)
	}
	if k.m.kid(k.m.order[0]).state == workspace.StateGone {
		t.Error("the other parent's child was ended")
	}
}

// A record whose place directory is gone is removed, at the server's start and at a
// sweep; the records of a place that still has its directory stay.
func TestStaleKeptRecordsAreRemovedWithTheirPlace(t *testing.T) {
	state := t.TempDir()
	kd := filepath.Join(state, "box-kept")
	if err := os.MkdirAll(kd, 0o700); err != nil {
		t.Fatal(err)
	}
	const live, dead = "0123456789ab", "ba9876543210"
	if err := os.Mkdir(filepath.Join(state, live), 0o700); err != nil {
		t.Fatal(err)
	}
	write := func() {
		for _, id := range []string{live, dead} {
			for _, suffix := range []string{".json", ".peers.json"} {
				if err := os.WriteFile(filepath.Join(kd, id+suffix), []byte(`{}`), 0o600); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	exists := func(id string) bool { _, err := os.Stat(filepath.Join(state, id)); return err == nil }
	check := func(when string) {
		t.Helper()
		for _, suffix := range []string{".json", ".peers.json"} {
			if _, err := os.Stat(filepath.Join(kd, dead+suffix)); err == nil {
				t.Errorf("%s: the record %s of a gone place is still there", when, dead+suffix)
			}
			if _, err := os.Stat(filepath.Join(kd, live+suffix)); err != nil {
				t.Errorf("%s: the record %s of a live place was removed", when, live+suffix)
			}
		}
	}
	// At start.
	write()
	k := newPeerKit(t, func(o *Options) { o.StateDir = state; o.PlaceExists = exists })
	check("at start")
	// At a sweep.
	write()
	s := k.session()
	s.must("sweep", `{}`)
	check("at a sweep")
}

// A persistent parent found again by a new process has the project checks of its first make,
// from the kept record, and a child derived from it afterwards inherits them and reads the
// project's text.
func TestAFoundPersistentParentsLaterChildrenInheritTheKeptProjectChecks(t *testing.T) {
	files := map[string]string{"go.mod": "module m\n", "workspace.md": projectMD}
	pk := &persistentKit{}
	var op *Options
	pl := newPlaceKitWith(t, files, func(o *Options) {
		o.EcosystemChecks = EcosystemChecks{Enabled: []string{"go"}}
		o.Allow.Persistent = true
		o.StateDir = t.TempDir()
		o.Persistent = func(context.Context, string) (workspace.Made, bool, error) {
			pk.mu.Lock()
			defer pk.mu.Unlock()
			if pk.stored != nil {
				return *pk.stored, true, nil
			}
			return workspace.Made{}, false, nil
		}
		op = o
	})
	pk.peerKit = pl.peerKit
	k := &procKit{persistentKit: pk, opts: *op, state: op.StateDir}
	a := k.parent()
	pk.mu.Lock()
	pk.stored.Descriptor.Root = pk.m.dir
	pk.mu.Unlock()
	k.close(a)
	// The files change after the first make: the found place must not read them again.
	writeTree(t, k.m.dir, map[string]string{"workspace.md": "---\nchecks:\n  other:\n    run: [\"true\"]\n---\nOTHER-BODY\n"})
	k.restart()

	b := k.session()
	b.must("make", `{"persistent":true}`)
	d := k.derive(b)
	child := k.open(d.Secret)
	names := statusNames(t, child.cli)
	for _, n := range []string{"unit", "nolock"} {
		if !slices.Contains(names, n) {
			t.Errorf("the child lacks %q: %v", n, names)
		}
	}
	if slices.Contains(names, "other") {
		t.Errorf("the child has a check of a file read again: %v", names)
	}
	p, err := child.r.Place(bounded(t))
	if err != nil || p == nil {
		t.Fatalf("place: %v", err)
	}
	var body strings.Builder
	for _, pt := range p.ProjectText {
		b, _ := json.Marshal(pt)
		body.Write(b)
	}
	if !strings.Contains(body.String(), "PROJECT-BODY-MARKER") || strings.Contains(body.String(), "OTHER-BODY") {
		t.Errorf("the child's project text: %s", body.String())
	}
}
