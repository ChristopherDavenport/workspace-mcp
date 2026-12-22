package box

// reissue: a derived place's token replaced by handle, and the kept-peers file's format
// version.

import (
	"errors"

	"encoding/json"
	workspace "github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/workspace-mcp/connect"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// httpOver serves the kit's current server over HTTP, as newHTTPKit does.
func httpOver(t *testing.T, k *peerKit) *httpKit {
	t.Helper()
	h := k.srv.HTTPHandler(HTTPOptions{Token: testToken}).(*connHandler)
	h.wrongDelay = time.Millisecond
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)
	return &httpKit{peerKit: k, ts: ts, h: h}
}

func reissueArgsFor(handle, verifier string) string {
	return `{"handle":"` + handle + `","verifier":"` + verifier + `"}`
}

func TestReissueReplacesTheToken(t *testing.T) {
	k := newHTTPKit(t, HTTPOptions{}, nil)
	parent := k.parent()
	d := k.derive(parent)
	// The place is opened, written in, and rests.
	child := k.mustDial(d.Secret)
	child.must("write", `{"path":"w.txt","content":"kept work"}`)
	child.r.Close()
	eventually(t, "the child to rest", func() bool { return k.views(parent)["p1"].State == "resting" })

	token, verifier := mintToken(t)
	text := parent.must("reissue", reissueArgsFor("p1", verifier))
	var res ReissueResult
	if err := json.Unmarshal([]byte(text), &res); err != nil || res != (ReissueResult{Handle: "p1", State: "resting"}) {
		t.Fatalf("reissue answered %q, %v", text, err)
	}
	var generic map[string]any
	_ = json.Unmarshal([]byte(text), &generic)
	if len(generic) != 2 {
		t.Errorf("the result holds more than the handle and the state: %s", text)
	}
	for what, bad := range map[string]string{"the token": token, "its verifier": verifier, "the old token": d.Secret, "the old verifier": verifierOf(d.Secret), "a path": "/"} {
		if strings.Contains(text, bad) {
			t.Errorf("reissue's result holds %s: %s", what, text)
		}
	}
	// The old token opens nothing: the usual error in process, the usual delayed 401 over HTTP.
	if text, isErr := k.tryOpen(d.Secret); !isErr || !strings.Contains(text, opensNothing) {
		t.Errorf("the old token in process: %q, %v", text, isErr)
	}
	if code, _, _ := k.rawRequest(http.MethodPost, d.Secret, "", initBody); code != http.StatusUnauthorized {
		t.Errorf("the old token over HTTP: %d, want 401", code)
	}
	if _, err := k.dial(d.Secret); err == nil {
		t.Error("a client connected with the old token")
	}
	// The new one opens the place, and the work in it is still there.
	again := k.mustDial(token)
	if got := again.must("read", `{"path":"w.txt"}`); !strings.Contains(got, "kept work") {
		t.Errorf("the work after reissue: %q", got)
	}
	k.noLeak(parent, []string{token, verifier, d.Secret}, true)
}

func TestReissueAnswersAnotherParentsHandleAsUnknown(t *testing.T) {
	k := newPeerKit(t, nil)
	owner, other, empty := k.parent(), k.parent(), k.parent()
	d := k.derive(owner)
	_, verifier := mintToken(t)
	want, isErr := empty.do("reissue", reissueArgsFor("p1", verifier))
	if !isErr || !strings.Contains(want, "there is no derived place") {
		t.Fatalf("an unknown handle: %q, %v", want, isErr)
	}
	if got, isErr := other.do("reissue", reissueArgsFor("p1", verifier)); !isErr || got != want {
		t.Errorf("another parent's handle: %q, %v; want exactly %q", got, isErr, want)
	}
	// Nothing changed: the token opens it still.
	k.open(d.Secret)
}

func TestReissueRefusesWhatItMustAndChangesNothing(t *testing.T) {
	k := newPeerKit(t, nil)
	parent := k.parent()
	held := k.derive(parent)
	k.derive(parent)
	_, fresh := mintToken(t)

	// A session holds the place: refused, and the holder's session goes on.
	child := k.open(held.Secret)
	if text, isErr := parent.do("reissue", reissueArgsFor("p1", fresh)); !isErr || text != reissueHeld {
		t.Errorf("a place a session holds: %q, %v", text, isErr)
	}
	if _, isErr := child.do("status", `{}`); isErr {
		t.Error("the holder's session stopped working")
	}
	if text, isErr := k.tryOpen(held.Secret); !isErr || !strings.Contains(text, opensNothing) {
		t.Errorf("the place is in use: %q, %v", text, isErr)
	}
	// Its work waits to be brought: still held.
	child.must("return", `{}`)
	if text, isErr := parent.do("reissue", reissueArgsFor("p1", fresh)); !isErr || text != reissueHeld {
		t.Errorf("a place whose work is held: %q, %v", text, isErr)
	}
	// Brought: over.
	parent.must("bring", `{"handle":"p1"}`)
	if text, isErr := parent.do("reissue", reissueArgsFor("p1", fresh)); !isErr || text != reissueGone {
		t.Errorf("a brought place: %q, %v", text, isErr)
	}
	// Dropped: over.
	parent.must("drop", `{"handle":"p2"}`)
	if text, isErr := parent.do("reissue", reissueArgsFor("p2", fresh)); !isErr || text != reissueGone {
		t.Errorf("a dropped place: %q, %v", text, isErr)
	}

	// A verifier refused as derive refuses it, and the place keeps its token.
	live := k.derive(parent)
	taken := k.derive(parent)
	for _, c := range []struct{ name, verifier, want string }{
		{"malformed", "abc", verifierMalformed},
		{"upper case", strings.ToUpper(verifierOf(live.Secret)), verifierMalformed},
		{"the hash of nothing", verifierOf(""), verifierEmpty},
		{"another place's", verifierOf(taken.Secret), verifierTaken},
		{"its own", verifierOf(live.Secret), verifierTaken},
	} {
		text, isErr := parent.do("reissue", reissueArgsFor(live.Handle, c.verifier))
		if !isErr || text != c.want {
			t.Errorf("%s: %q, %v, want %q", c.name, text, isErr, c.want)
		}
	}
	if text, isErr := parent.do("reissue", `{"handle":"`+live.Handle+`"}`); !isErr || !strings.Contains(text, "verifier") {
		t.Errorf("no verifier: %q, %v", text, isErr)
	}
	k.open(live.Secret)
}

func TestAnOpenAndAReissueAtOnceEndInOneOfTwoOutcomes(t *testing.T) {
	k := newPeerKit(t, nil)
	parent := k.parent()
	opened, reissued := 0, 0
	for i := 0; i < 60; i++ {
		d := k.derive(parent)
		token, verifier := mintToken(t)
		var wg sync.WaitGroup
		var openErr error
		var rText string
		var rErr bool
		wg.Add(2)
		go func() {
			defer wg.Done()
			r, err := k.connectDerived(d.Secret)
			openErr = err
			_ = r
		}()
		go func() {
			defer wg.Done()
			rText, rErr = parent.cli.do("reissue", reissueArgsFor(d.Handle, verifier))
		}()
		wg.Wait()
		switch {
		case openErr == nil && rErr && rText == reissueHeld:
			// The open came first: the place is held, and the new token opens nothing.
			opened++
			if text, isErr := k.tryOpen(token); !isErr || !strings.Contains(text, opensNothing) {
				t.Fatalf("round %d: the unissued token opened: %q, %v", i, text, isErr)
			}
		case openErr != nil && !rErr:
			// The reissue came first: the old token opens nothing, the new one does.
			reissued++
			if openErr.Error() != secretOpens {
				t.Fatalf("round %d: the old token failed with %v", i, openErr)
			}
			k.open(token)
		default:
			t.Fatalf("round %d: open %v, reissue %q (%v): not one of the two legal outcomes", i, openErr, rText, rErr)
		}
		parent.must("drop", `{"handle":"`+d.Handle+`"}`)
	}
	t.Logf("%d opens first, %d reissues first", opened, reissued)
}

// --- the record ---

// editWholeRecord rewrites the parent's record.
func (k *procKit) editWholeRecord(edit func(rec map[string]any)) []byte {
	k.t.Helper()
	raw, err := os.ReadFile(k.peersFile())
	if err != nil {
		k.t.Fatal(err)
	}
	var rec map[string]any
	if err := json.Unmarshal(raw, &rec); err != nil {
		k.t.Fatal(err)
	}
	edit(rec)
	raw, _ = json.Marshal(rec)
	if err := os.WriteFile(k.peersFile(), raw, 0o600); err != nil {
		k.t.Fatal(err)
	}
	return raw
}

// restingChild derives a place on a persistent parent, writes in it, and lets it rest.
func (k *procKit) restingChild(parent *psession, file string) derivedPlace {
	k.t.Helper()
	d := k.derive(parent)
	c := k.open(d.Secret)
	c.must("write", `{"path":"`+file+`","content":"kept work"}`)
	c.r.Close()
	eventually(k.t, "the child to rest", func() bool { return k.views(parent)[d.Handle].State == "resting" })
	return d
}

func TestAnOldFormatRecordOpensNothingUntilReissue(t *testing.T) {
	k := newProcKit(t)
	a := k.parent()
	d := k.restingChild(a, "w.txt")
	k.close(a)
	// A record as the release before place tokens wrote it: no version member.
	raw := k.editWholeRecord(func(rec map[string]any) { delete(rec, "version") })
	if strings.Contains(string(raw), `"version"`) || !strings.Contains(string(raw), verifierOf(d.Secret)) {
		t.Fatalf("the hand-made old record: %s", raw)
	}
	k.restart()
	b := k.session()
	b.must("make", `{"persistent":true}`)
	if v := k.views(b)["p1"]; v.State != "resting" {
		t.Fatalf("the old record's child: %+v", v)
	}
	// Its token, which the test knows, opens nothing: in process, and over HTTP.
	if text, isErr := k.tryOpen(d.Secret); !isErr || !strings.Contains(text, opensNothing) {
		t.Errorf("the old token in process: %q, %v", text, isErr)
	}
	h := httpOver(t, k.peerKit)
	if code, _, _ := h.rawRequest(http.MethodPost, d.Secret, "", initBody); code != http.StatusUnauthorized {
		t.Errorf("the old token over HTTP: %d, want 401", code)
	}
	// Reissue makes it usable, and the file is now in the new format.
	token, verifier := mintToken(t)
	b.must("reissue", reissueArgsFor("p1", verifier))
	disk, err := os.ReadFile(k.peersFile())
	if err != nil || !strings.Contains(string(disk), `"version":1`) || !strings.Contains(string(disk), verifier) || strings.Contains(string(disk), verifierOf(d.Secret)) {
		t.Errorf("the record after reissue: %s, %v", disk, err)
	}
	if text, isErr := k.tryOpen(d.Secret); !isErr || !strings.Contains(text, opensNothing) {
		t.Errorf("the old token after reissue: %q, %v", text, isErr)
	}
	child := h.mustDial(token)
	if got := child.must("read", `{"path":"w.txt"}`); !strings.Contains(got, "kept work") {
		t.Errorf("the work: %q", got)
	}
}

func TestChildrenThatShareAHashLoadWithNoHash(t *testing.T) {
	k := newProcKit(t)
	a := k.parent()
	d1 := k.restingChild(a, "one.txt")
	d2 := k.restingChild(a, "two.txt")
	k.close(a)
	// A new-format record whose two children carry one hash.
	k.editWholeRecord(func(rec map[string]any) {
		peers := rec["peers"].([]any)
		peers[1].(map[string]any)["hash"] = peers[0].(map[string]any)["hash"]
	})
	k.restart()
	b := k.session()
	b.must("make", `{"persistent":true}`)
	views := k.views(b)
	if views["p1"].State != "resting" || views["p2"].State != "resting" {
		t.Fatalf("the children: %+v", views)
	}
	for name, tok := range map[string]string{"the first's": d1.Secret, "the second's": d2.Secret} {
		if text, isErr := k.tryOpen(tok); !isErr || !strings.Contains(text, opensNothing) {
			t.Errorf("%s token opened a place that shares its hash: %q, %v", name, text, isErr)
		}
	}
	// Each needs reissue, and then opens.
	t1, v1 := mintToken(t)
	t2, v2 := mintToken(t)
	b.must("reissue", reissueArgsFor("p1", v1))
	b.must("reissue", reissueArgsFor("p2", v2))
	if got := k.open(t1).must("read", `{"path":"one.txt"}`); !strings.Contains(got, "kept work") {
		t.Errorf("p1's work: %q", got)
	}
	if got := k.open(t2).must("read", `{"path":"two.txt"}`); !strings.Contains(got, "kept work") {
		t.Errorf("p2's work: %q", got)
	}
}

func TestARecordOfALaterVersionIsLeftAsItIs(t *testing.T) {
	k := newProcKit(t)
	a := k.parent()
	d := k.restingChild(a, "w.txt")
	k.close(a)
	raw := k.editWholeRecord(func(rec map[string]any) { rec["version"] = keptPeersVersion + 1 })
	k.restart()
	b := k.session()
	statement := b.must("make", `{"persistent":true}`)
	if !strings.Contains(statement, "of a version this server does not read") {
		t.Errorf("the statement says nothing of it: %s", statement)
	}
	if len(k.m.dropped) != 0 {
		t.Errorf("the maker dropped %v", k.m.dropped)
	}
	if len(k.views(b)) != 0 {
		t.Errorf("a child was loaded from a record of a later version: %+v", k.views(b))
	}
	if text, isErr := k.tryOpen(d.Secret); !isErr || !strings.Contains(text, opensNothing) {
		t.Errorf("the token of a child from such a record: %q, %v", text, isErr)
	}
	// A change by this session does not rewrite the file.
	k.derive(b)
	disk, err := os.ReadFile(k.peersFile())
	if err != nil || string(disk) != string(raw) {
		t.Errorf("the record was changed: %s, %v", disk, err)
	}
}

func TestAFailedRecordWriteRefusesReissueAndChangesNothing(t *testing.T) {
	k := newProcKit(t)
	a := k.parent()
	d := k.restingChild(a, "w.txt")
	// The temporary file's name is taken by a directory: no write can succeed.
	if err := os.Mkdir(k.peersFile()+".tmp", 0o700); err != nil {
		t.Fatal(err)
	}
	token, verifier := mintToken(t)
	if text, isErr := a.do("reissue", reissueArgsFor("p1", verifier)); !isErr || text != reissueWrite {
		t.Fatalf("a failed write: %q, %v", text, isErr)
	}
	// Nothing changed: the old token opens the place, the new one does not.
	if text, isErr := k.tryOpen(token); !isErr || !strings.Contains(text, opensNothing) {
		t.Errorf("the new token after a failed write: %q, %v", text, isErr)
	}
	k.open(d.Secret).r.Close()
	eventually(t, "the child to rest", func() bool { return k.views(a)["p1"].State == "resting" })
	// With the write possible again the reissue goes through, record first.
	if err := os.Remove(k.peersFile() + ".tmp"); err != nil {
		t.Fatal(err)
	}
	a.must("reissue", reissueArgsFor("p1", verifier))
	disk, err := os.ReadFile(k.peersFile())
	if err != nil || !strings.Contains(string(disk), verifier) {
		t.Errorf("the record: %s, %v", disk, err)
	}
	k.open(token)
}

// A parent closes a resting or offered child without opening it, whatever put it out of reach
// of its token: dropped, it frees its slot against the cap at once and the maker drops the place.
func TestDropEndsARestingChildThatCannotBeReissuedAndFreesItsSlot(t *testing.T) {
	cap1 := func(o *Options) { o.Peers.Max = 1 }
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, k *procKit, a *psession) (parent *psession)
	}{
		{"a child restored from a record with no version (no hash)", func(t *testing.T, k *procKit, a *psession) *psession {
			k.restingChild(a, "w.txt")
			k.close(a)
			k.editWholeRecord(func(rec map[string]any) { delete(rec, "version") })
			k.restart()
			b := k.session()
			b.must("make", `{"persistent":true}`)
			return b
		}},
		{"a child whose reissue was refused", func(t *testing.T, k *procKit, a *psession) *psession {
			k.restingChild(a, "w.txt")
			mkdirTmp(t, k.peersFile()+".tmp")
			_, v := mintToken(t)
			if _, isErr := a.do("reissue", reissueArgsFor("p1", v)); !isErr {
				t.Fatal("the reissue was not refused")
			}
			return a
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			k := newProcKit(t, cap1)
			a := k.parent()
			p := tc.setup(t, k, a)
			if v := k.views(p)["p1"]; v.State != "resting" {
				t.Fatalf("p1: %+v", v)
			}
			_, v := mintToken(t)
			if text, isErr := p.do("derive", `{"verifier":"`+v+`"}`); !isErr || !strings.Contains(text, "most it may") {
				t.Fatalf("the slot is not held: %q, %v", text, isErr)
			}
			out := decodeAs[DropResult](t, p.must("drop", `{"handle":"p1"}`))
			if out.Was != "resting" || out.Handle != "p1" {
				t.Errorf("drop answered %+v", out)
			}
			if got := k.views(p)["p1"]; got.State != "gone" || got.Reason != "dropped" {
				t.Errorf("after the drop: %+v", got)
			}
			if len(k.m.dropped) != 1 {
				t.Errorf("the maker dropped %v", k.m.dropped)
			}
			// The slot is free. The record is made writable again first: a derive that cannot
			// be recorded fails.
			if err := os.RemoveAll(k.peersFile() + ".tmp"); err != nil {
				t.Fatal(err)
			}
			p.must("derive", `{"verifier":"`+v+`"}`)
		})
	}
}

// drop of each state: what it does and what it answers.
func TestDropOfEachStateOfAChild(t *testing.T) {
	k := newPeerKit(t, func(o *Options) { o.Peers.Max = 8 })
	parent := k.parent()
	offered := k.derive(parent)
	resting := k.derive(parent)
	k.open(resting.Secret).r.Close()
	eventually(t, "resting", func() bool { return k.views(parent)["p2"].State == "resting" })
	held := k.derive(parent)
	k.open(held.Secret).must("return", `{}`)
	working := k.derive(parent)
	w := k.open(working.Secret)
	brought := k.derive(parent)
	k.open(brought.Secret).must("return", `{}`)
	parent.must("bring", `{"handle":"p5"}`)
	for h, want := range map[string]string{"p1": "offered", "p2": "resting", "p3": "held", "p4": "working", "p5": "brought"} {
		if got := decodeAs[DropResult](t, parent.must("drop", `{"handle":"`+h+`"}`)); got.Was != want {
			t.Errorf("drop %s: was %q, want %q", h, got.Was, want)
		}
	}
	if text, isErr := parent.do("drop", `{"handle":"p1"}`); !isErr || !strings.Contains(text, "gone already") {
		t.Errorf("a second drop: %q, %v", text, isErr)
	}
	// The working peer is cut off.
	if _, isErr := w.do("status", `{}`); !isErr {
		t.Error("the dropped working peer still works")
	}
	_ = offered
}

// derived lists every child of the session the maker holds for it: the ones it restored, the ones
// left behind after a client took a fresh place, and one no record names that the maker could
// not drop at the find (it is put in the book, under a new handle, where drop can try again).
func TestDerivedListsEveryChildTheMakerHoldsForTheParent(t *testing.T) {
	k := newProcKit(t, func(o *Options) { o.Peers.Max = 8 })
	a := k.parent()
	// A client's earlier place, left resting after it took a fresh one.
	k.restingChild(a, "old.txt")
	fresh := k.derive(a)
	k.open(fresh.Secret).must("write", `{"path":"new.txt","content":"x"}`)
	k.close(a)
	// A third child no record names (the file lost it).
	k.editWholeRecord(func(rec map[string]any) {
		rec["peers"] = rec["peers"].([]any)[:1]
	})
	k.m.dropErr = errors.New("the maker could not drop it")
	k.restart()
	b := k.session()
	b.must("make", `{"persistent":true}`)
	views := k.views(b)
	if len(views) != 2 {
		t.Fatalf("derived lists %d children, the maker holds 2 for this parent: %+v", len(views), views)
	}
	held := 0
	for _, id := range k.m.ids() {
		if kid := k.m.kid(id); kid != nil && kid.state != workspace.StateGone {
			held++
		}
	}
	if held != 2 {
		t.Fatalf("the maker holds %d", held)
	}
	// Each child listed has a road: drop ends it and frees its slot.
	k.m.dropErr = nil
	for h := range views {
		b.must("drop", `{"handle":"`+h+`"}`)
	}
	for _, v := range k.views(b) {
		if v.State != "gone" {
			t.Errorf("after the drops: %+v", v)
		}
	}
	for _, id := range k.m.ids() {
		if kid := k.m.kid(id); kid != nil && kid.state != workspace.StateGone {
			t.Errorf("the maker still holds %s", id)
		}
	}
}

// A child no record names, put in the book after the maker could not drop it, is kept whatever
// the maker says of it (here resting): reissue refuses it by reason, and drop ends it.
func TestAnUnnamedChildIsKeptEvenIfTheMakerSaysResting(t *testing.T) {
	k := newProcKit(t)
	a := k.parent()
	k.restingChild(a, "w.txt")
	k.close(a)
	k.editWholeRecord(func(rec map[string]any) { rec["peers"] = []any{} })
	k.m.dropErr = errors.New("the maker could not drop it")
	k.restart()
	b := k.session()
	b.must("make", `{"persistent":true}`)
	views := k.views(b)
	if len(views) != 1 {
		t.Fatalf("%+v", views)
	}
	for h, v := range views {
		if v.State != "kept" {
			t.Fatalf("%s: %+v", h, v)
		}
		_, nv := mintToken(t)
		_, err := b.r.Call(bounded(t), call("reissue", reissueArgsFor(h, nv)))
		if connect.Reason(err) != ReasonKept {
			t.Errorf("reissue: %v", err)
		}
		k.m.dropErr = nil
		b.must("drop", `{"handle":"`+h+`"}`)
		if got := k.views(b)[h]; got.State != "gone" {
			t.Errorf("after drop: %+v", got)
		}
	}
}

// Two children that share a hash both lose it, whichever is restored first: neither opens, both
// need reissue, and the hash is in the lookup for no one.
func TestChildrenThatShareAHashAreBothWithoutItAtInsert(t *testing.T) {
	k := newPeerKit(t, nil)
	s, err := k.srv.newSession()
	if err != nil {
		t.Fatal(err)
	}
	token, v := mintToken(t)
	_ = v
	sum := sha256Of(token)
	var h [32]byte
	copy(h[:], sum)
	c1 := &child{handle: "p1", id: "aaaaaaaaaaaa", state: peerResting, hash: h, hasSecret: true}
	c2 := &child{handle: "p2", id: "bbbbbbbbbbbb", state: peerResting, hash: h, hasSecret: true}
	s.insertChild(c1, 0)
	s.insertChild(c2, 0)
	reg := k.srv.peerReg
	reg.mu.Lock()
	defer reg.mu.Unlock()
	if c1.hasSecret || c2.hasSecret {
		t.Errorf("the children keep the hash: %v %v", c1.hasSecret, c2.hasSecret)
	}
	if _, ok := reg.secrets[h]; ok {
		t.Error("the shared hash is in the lookup")
	}
}
