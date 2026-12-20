package box

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	workspace "github.com/ChristopherDavenport/agentworkspace"
)

// procKit is a persistent kit with a state directory, whose server can be ended and
// started again over the same maker and state: a new process.
type procKit struct {
	*persistentKit
	opts  Options
	state string
}

func newProcKit(t *testing.T) *procKit {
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
		wrong := k.session()
		if text, isErr := wrong.do("make", `{"secret":"nope"}`); !isErr || !strings.Contains(text, opensNothing) {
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
		if text, isErr := k.session().do("make", `{"secret":"`+d.Secret+`"}`); !isErr || !strings.Contains(text, opensNothing) {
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
		if text, isErr := k.session().do("make", `{"secret":"`+d.Secret+`"}`); !isErr || !strings.Contains(text, opensNothing) {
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

	t.Run("a brought child is not rebuilt, and the record empties", func(t *testing.T) {
		k := newProcKit(t)
		a := k.parent()
		d := k.derive(a)
		k.open(d.Secret).must("return", `{}`)
		a.must("bring", `{"handle":"p1"}`)
		k.close(a)
		if _, err := os.Stat(k.peersFile()); err == nil {
			t.Errorf("a record is kept of a brought child")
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
