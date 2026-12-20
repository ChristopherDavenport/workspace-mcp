package box

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	workspace "github.com/ChristopherDavenport/agentworkspace"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/connect"
)

// fakeClock is the clock the offered bound is read on.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// session is a client of the box and what it was told: every result and error text.
type psession struct {
	cli
	told []string
}

func (s *psession) do(tool, args string) (string, bool) {
	s.t.Helper()
	text, isErr := s.cli.do(tool, args)
	s.told = append(s.told, text)
	return text, isErr
}

func (s *psession) must(tool, args string) string {
	s.t.Helper()
	text, isErr := s.do(tool, args)
	if isErr {
		s.t.Fatalf("%s %s: %s", tool, args, text)
	}
	return text
}

type peerKit struct {
	t     *testing.T
	m     *peerFake
	srv   *Server
	loc   string
	clock *fakeClock
	all   []*psession
}

func newPeerKit(t *testing.T, edit func(*Options)) *peerKit {
	t.Helper()
	m := newPeerFake(t)
	clock := &fakeClock{t: time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)}
	o := testOptions(m.fakeMaker)
	o.Maker = m
	o.Peers = Peers{Now: clock.now}
	if edit != nil {
		edit(&o)
	}
	// A parent that still holds derived places when the server closes is left for the sweep,
	// which is an error of the close that these tests do not all mean to look at.
	srv, err := NewServer(o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeWithin(t, srv) })
	return &peerKit{t: t, m: m, srv: srv, clock: clock, loc: o.Request.Location}
}

// session is a new session of the one server.
func (k *peerKit) session() *psession {
	k.t.Helper()
	s := &psession{cli: cli{t: k.t, r: client(k.t, k.srv)}}
	k.all = append(k.all, s)
	return s
}

// parent is a session that made its place.
func (k *peerKit) parent() *psession {
	k.t.Helper()
	p := k.session()
	p.must("make", `{}`)
	return p
}

// derivedPlace is what a test's harness holds of a derived place: derive's answer and
// the token it minted (Secret), which the server never holds.
type derivedPlace struct {
	DeriveResult
	Secret string
}

// mintToken makes a token as a harness does (32 random bytes, base64url) and its
// verifier, the lowercase hex SHA-256 of the token as sent.
func mintToken(t testing.TB) (token, verifier string) {
	t.Helper()
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		t.Fatal(err)
	}
	token = base64.RawURLEncoding.EncodeToString(raw[:])
	sum := sha256.Sum256([]byte(token))
	return token, hex.EncodeToString(sum[:])
}

// freshVerifier is derive's arguments with a verifier of a token no one keeps.
func freshVerifier(t testing.TB) string {
	t.Helper()
	_, v := mintToken(t)
	return `{"verifier":"` + v + `"}`
}

// verifierOf is the verifier of a token.
func verifierOf(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func (k *peerKit) derive(p *psession) derivedPlace {
	k.t.Helper()
	token, verifier := mintToken(k.t)
	var d DeriveResult
	if err := json.Unmarshal([]byte(p.must("derive", `{"verifier":"`+verifier+`"}`)), &d); err != nil || d.Handle == "" {
		k.t.Fatalf("derive answered %+v, %v", d, err)
	}
	return derivedPlace{DeriveResult: d, Secret: token}
}

// connectDerived connects a client to the derived place the token opens, as a
// harness in this process does.
func (k *peerKit) connectDerived(token string) (*connect.Remote, error) {
	k.t.Helper()
	st, ct := sdk.NewInMemoryTransports()
	if _, err := k.srv.ConnectDerived(context.Background(), st, token); err != nil {
		return nil, err
	}
	r, err := connect.Connect(context.Background(), ct, connect.ConnectOptions{Name: "client", Version: "test", Sets: askHarness})
	if err != nil {
		return nil, err
	}
	k.t.Cleanup(func() { r.Close() })
	return r, nil
}

// open is a new session that opened the derived place the token opens.
func (k *peerKit) open(token string) *psession {
	k.t.Helper()
	r, err := k.connectDerived(token)
	if err != nil {
		k.t.Fatalf("opening a derived place: %v", err)
	}
	c := &psession{cli: cli{t: k.t, r: r}}
	k.all = append(k.all, c)
	return c
}

// tryOpen is open for a token that may open nothing: it answers the refusal's text
// and true, or "" and false (the session it opened is closed, and the place rests).
func (k *peerKit) tryOpen(token string) (string, bool) {
	k.t.Helper()
	r, err := k.connectDerived(token)
	if err != nil {
		return err.Error(), true
	}
	r.Close()
	return "", false
}

func (k *peerKit) views(p *psession) map[string]PeerView {
	k.t.Helper()
	var out struct {
		Derived []PeerView `json:"derived"`
	}
	if err := json.Unmarshal([]byte(p.must("derived", `{}`)), &out); err != nil {
		k.t.Fatal(err)
	}
	m := map[string]PeerView{}
	for _, v := range out.Derived {
		m[v.Handle] = v
	}
	return m
}

func eventually(t *testing.T, what string, f func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !f() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// noLeak fails when what a session was told holds a secret or, for the parent's
// session, the place id of a child.
func (k *peerKit) noLeak(s *psession, secrets []string, ids bool) {
	k.t.Helper()
	for _, text := range s.told {
		for _, sec := range secrets {
			if strings.Contains(text, sec) {
				k.t.Errorf("a result holds a secret: %s", text)
			}
		}
		if ids {
			for _, id := range k.m.ids() {
				if strings.Contains(text, id) {
					k.t.Errorf("a result names a child's place %s: %s", id, text)
				}
			}
		}
	}
}

const opensNothing = "this secret opens nothing"

// Every row of machine 2's table, from the parent's and the child's sides.
func TestAPeersPlaceFromDeriveToBring(t *testing.T) {
	k := newPeerKit(t, nil)
	parent := k.parent()
	d := k.derive(parent)
	if d.Handle != "p1" || d.OfferedFor != "10m0s" {
		t.Errorf("derive: %+v", d)
	}
	if v := k.views(parent)["p1"]; v.State != "offered" {
		t.Errorf("after derive: %+v", v)
	}
	// offered: nothing is held to bring.
	if text, isErr := parent.do("bring", `{"handle":"p1"}`); !isErr || !strings.Contains(text, "p1 is offered") {
		t.Errorf("bring of an offered place: %q, %v", text, isErr)
	}
	// A token that is not one opens nothing.
	if text, isErr := k.tryOpen("nope"); !isErr || !strings.Contains(text, opensNothing) {
		t.Errorf("an unknown token: %q, %v", text, isErr)
	}
	// The child opens it.
	child := k.open(d.Secret)
	if v := k.views(parent)["p1"]; v.State != "working" {
		t.Errorf("after the child opened it: %+v", v)
	}
	// One session at a time per secret.
	if text, isErr := k.tryOpen(d.Secret); !isErr || !strings.Contains(text, opensNothing) {
		t.Errorf("a second session with the secret: %q, %v", text, isErr)
	}
	// The child's statement says whose its return is, and it derives nothing.
	p, err := child.r.Place(bounded(t))
	if err != nil || p == nil || !strings.Contains(notesOf(p), "its return gives its work to the parent session, not to the person") {
		t.Errorf("the child's statement: %v, %v", p, err)
	}
	if text, isErr := child.do("derive", freshVerifier(t)); !isErr || !strings.Contains(text, "derives nothing") {
		t.Errorf("a derived place deriving: %q, %v", text, isErr)
	}
	// working: bring is refused, naming the state.
	if text, isErr := parent.do("bring", `{"handle":"p1"}`); !isErr || !strings.Contains(text, "p1 is working") {
		t.Errorf("bring of a working place: %q, %v", text, isErr)
	}
	// The child returns: held, with heads, and the secret opens nothing any more.
	if text := child.must("return", `{}`); !strings.Contains(text, `"held":true`) {
		t.Errorf("the child's return: %s", text)
	}
	v := k.views(parent)["p1"]
	if v.State != "held" || len(v.Heads) != 1 || v.Heads[0].Heads[0].Name != "work" || v.Heads[0].Heads[0].OID != k.m.oid {
		t.Errorf("held: %+v", v)
	}
	if text, isErr := k.tryOpen(d.Secret); !isErr || !strings.Contains(text, opensNothing) {
		t.Errorf("the secret of a returned place: %q, %v", text, isErr)
	}
	// Nothing is in the parent's repository before bring.
	if strings.Contains(k.m.refs(t), "refs/remotes/derived/") {
		t.Errorf("refs before bring: %s", k.m.refs(t))
	}
	// bring: the refs carry the handle, never the place id.
	text := parent.must("bring", `{"handle":"p1"}`)
	var br BringResult
	if err := json.Unmarshal([]byte(text), &br); err != nil || len(br.Repos) != 1 || br.Repos[0].Heads[0].Name != "refs/remotes/derived/p1/work" || br.Repos[0].Heads[0].OID != k.m.oid {
		t.Fatalf("bring: %s, %v", text, err)
	}
	refs := k.m.refs(t)
	if !strings.Contains(refs, "refs/remotes/derived/p1/work "+k.m.oid) || strings.Contains(refs, k.m.ids()[0]) {
		t.Errorf("refs after bring: %s", refs)
	}
	if v := k.views(parent)["p1"]; v.State != "brought" || len(v.Heads) == 0 {
		t.Errorf("brought: %+v", v)
	}
	// brought: the same refs again.
	if again := parent.must("bring", `{"handle":"p1"}`); again != text {
		t.Errorf("a second bring: %s; want %s", again, text)
	}
	if !strings.Contains(k.m.refs(t), "refs/remotes/derived/p1/work") || strings.Contains(k.m.refs(t), k.m.ids()[0]) {
		t.Errorf("refs after a second bring: %s", k.m.refs(t))
	}
	// A repeated bring writes a lost ref again from the work the maker still holds, and says so;
	// derived says the work can be brought again.
	if v := k.views(parent)["p1"]; v.CanBringAgain == nil || !*v.CanBringAgain {
		t.Errorf("derived of a brought place that can be brought again: %+v", v)
	}
	del := func() {
		t.Helper()
		c := exec.Command("git", "update-ref", "-d", "refs/remotes/derived/p1/work")
		c.Dir = k.m.dir
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git update-ref -d: %v\n%s", err, out)
		}
	}
	del()
	var again2 BringResult
	if err := json.Unmarshal([]byte(parent.must("bring", `{"handle":"p1"}`)), &again2); err != nil || len(again2.Rewritten) != 1 || len(again2.Missing) != 0 ||
		len(again2.Notes) != 1 || !strings.Contains(again2.Notes[0], "refs/remotes/derived/p1/work") || !strings.Contains(again2.Notes[0], "written again from the peer's work") {
		t.Errorf("a bring of a ref that was lost: %+v, %v", again2, err)
	}
	if !strings.Contains(k.m.refs(t), "refs/remotes/derived/p1/work "+k.m.oid) {
		t.Errorf("the lost ref was not written back: %s", k.m.refs(t))
	}
	// Once the maker freed the work, a lost ref is named and cannot be written again.
	k.m.freed = true
	del()
	var gone BringResult
	if err := json.Unmarshal([]byte(parent.must("bring", `{"handle":"p1"}`)), &gone); err != nil || len(gone.Missing) != 1 || len(gone.Rewritten) != 0 || len(gone.Notes) != 1 ||
		!strings.Contains(gone.Notes[0], "no longer in your repository at the oid that was brought") {
		t.Errorf("a bring of refs that are gone: %+v, %v", gone, err)
	}
	if v := k.views(parent)["p1"]; v.CanBringAgain == nil || *v.CanBringAgain {
		t.Errorf("derived of a brought place whose work was freed: %+v", v)
	}
	k.m.freed = false
	// A handle that is not one.
	if text, isErr := parent.do("bring", `{"handle":"p9"}`); !isErr || !strings.Contains(text, "no derived place") {
		t.Errorf("bring of an unknown handle: %q, %v", text, isErr)
	}
	// What the maker says of the parent's place names no child.
	parent.must("status", `{}`)
	parent.must("discards", `{}`)
	// The parent's end names each handle and what became of it, and no place id.
	ret := parent.must("return", `{}`)
	if !strings.Contains(ret, `"handle":"p1"`) || !strings.Contains(ret, `"was":"brought"`) {
		t.Errorf("the parent's return: %s", ret)
	}
	k.noLeak(parent, []string{d.Secret}, true)
	k.noLeak(child, []string{d.Secret}, false)
}

func notesOf(p *workspace.Place) string {
	var b strings.Builder
	for _, n := range p.Notes {
		b.WriteString(n.Text + "\n")
	}
	return b.String()
}

func TestAChildThatEndsUnreturnedRestsAndTheSecretOpensItAgain(t *testing.T) {
	k := newPeerKit(t, nil)
	parent := k.parent()
	d := k.derive(parent)
	child := k.open(d.Secret)
	if err := child.r.Close(); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the child to rest", func() bool { return k.views(parent)["p1"].State == "resting" })
	if len(k.m.rested) != 1 {
		t.Errorf("the maker was asked to rest %v", k.m.rested)
	}
	if text, isErr := parent.do("bring", `{"handle":"p1"}`); !isErr || !strings.Contains(text, "p1 is resting") {
		t.Errorf("bring of a resting place: %q, %v", text, isErr)
	}
	again := k.open(d.Secret)
	if v := k.views(parent)["p1"]; v.State != "working" || len(k.m.reopened) != 1 {
		t.Errorf("after reopening: %+v, reopened %v", v, k.m.reopened)
	}
	// And it can be returned from the second session.
	again.must("return", `{}`)
	if v := k.views(parent)["p1"]; v.State != "held" {
		t.Errorf("after the second session returned: %+v", v)
	}
	k.noLeak(parent, []string{d.Secret}, true)
}

func TestAChildThatAbandonsIsGoneAndItsSecretOpensNothing(t *testing.T) {
	k := newPeerKit(t, nil)
	parent := k.parent()
	d := k.derive(parent)
	child := k.open(d.Secret)
	child.must("abandon", `{}`)
	if v := k.views(parent)["p1"]; v.State != "gone" || v.Reason != "abandoned" {
		t.Errorf("after abandon: %+v", v)
	}
	if text, isErr := k.tryOpen(d.Secret); !isErr || !strings.Contains(text, opensNothing) {
		t.Errorf("the secret of an abandoned place: %q, %v", text, isErr)
	}
	if text, isErr := parent.do("bring", `{"handle":"p1"}`); !isErr || !strings.Contains(text, "gone") {
		t.Errorf("bring of a gone place: %q, %v", text, isErr)
	}
}

func TestDropEndsAPlaceInAnyStateAndStopsAWorkingChild(t *testing.T) {
	k := newPeerKit(t, nil)
	parent := k.parent()

	// offered
	d1 := k.derive(parent)
	var dr DropResult
	if err := json.Unmarshal([]byte(parent.must("drop", `{"handle":"p1"}`)), &dr); err != nil || dr.Was != "offered" {
		t.Errorf("drop of an offered place: %+v, %v", dr, err)
	}
	if text, isErr := k.tryOpen(d1.Secret); !isErr || !strings.Contains(text, opensNothing) {
		t.Errorf("the secret of a dropped place: %q, %v", text, isErr)
	}
	if text, isErr := parent.do("drop", `{"handle":"p1"}`); !isErr || !strings.Contains(text, "gone already") {
		t.Errorf("a second drop: %q, %v", text, isErr)
	}

	// working: the child's next call of any tool is refused.
	d2 := k.derive(parent)
	child := k.open(d2.Secret)
	child.must("write", `{"path":"w.txt","content":"x"}`)
	if err := json.Unmarshal([]byte(parent.must("drop", `{"handle":"p2"}`)), &dr); err != nil || dr.Was != "working" {
		t.Errorf("drop of a working place: %+v, %v", dr, err)
	}
	for tool, args := range map[string]string{
		"read":    `{"path":"w.txt"}`,
		"write":   `{"path":"w2.txt","content":"x"}`,
		"bash":    `{"command":"true"}`,
		"status":  `{}`,
		"return":  `{}`,
		"derived": `{}`,
	} {
		text, isErr := callUnstamped(t, child.r, tool, args)
		if !isErr || !strings.Contains(text, "dropped by its parent") {
			t.Errorf("%s in a dropped child: %q, %v", tool, text, isErr)
		}
	}
	if v := k.views(parent)["p2"]; v.State != "gone" || v.Reason != "dropped" {
		t.Errorf("after the drop: %+v", v)
	}

	// held: the heads are dropped and named.
	d3 := k.derive(parent)
	k.open(d3.Secret).must("return", `{}`)
	if err := json.Unmarshal([]byte(parent.must("drop", `{"handle":"p3"}`)), &dr); err != nil || dr.Was != "held" || len(dr.Heads) != 1 {
		t.Errorf("drop of a held place: %+v, %v", dr, err)
	}
	k.noLeak(parent, []string{d1.Secret, d2.Secret, d3.Secret}, true)
}

func TestAnOfferedPlaceNotOpenedInTimeExpires(t *testing.T) {
	k := newPeerKit(t, func(o *Options) { o.Peers.OfferedMaxAge = 5 * time.Minute })
	parent := k.parent()
	d := k.derive(parent)
	k.clock.advance(4 * time.Minute)
	if v := k.views(parent)["p1"]; v.State != "offered" {
		t.Errorf("before the bound: %+v", v)
	}
	k.clock.advance(2 * time.Minute)
	v := k.views(parent)["p1"]
	if v.State != "gone" || !strings.Contains(v.Reason, "expired") {
		t.Errorf("after the bound: %+v", v)
	}
	if len(k.m.dropped) != 1 {
		t.Errorf("the maker dropped %v; want the expired place dropped", k.m.dropped)
	}
	if text, isErr := k.tryOpen(d.Secret); !isErr || !strings.Contains(text, opensNothing) {
		t.Errorf("the secret of an expired place: %q, %v", text, isErr)
	}
	// An opened place does not expire.
	d2 := k.derive(parent)
	k.open(d2.Secret)
	k.clock.advance(time.Hour)
	if v := k.views(parent)["p2"]; v.State != "working" {
		t.Errorf("an opened place: %+v", v)
	}
}

func TestTheParentsEndReachesAWorkingChildAndNamesEachHandle(t *testing.T) {
	k := newPeerKit(t, nil)
	parent := k.parent()
	d1 := k.derive(parent)
	d2 := k.derive(parent)
	working := k.open(d1.Secret)
	working.must("write", `{"path":"w.txt","content":"x"}`)
	_ = d2 // offered: a second handle that is never opened
	// The end is refused, listing each handle and what would be lost, with no place id.
	text, isErr := parent.do("return", `{}`)
	if !isErr || !strings.Contains(text, "p1 is working") || !strings.Contains(text, "p2 is offered") || !strings.Contains(text, "drop_peers") {
		t.Errorf("a return with live peers: %q, %v", text, isErr)
	}
	if text, isErr := parent.do("abandon", `{}`); !isErr || !strings.Contains(text, "p1 is working") {
		t.Errorf("an abandon with live peers: %q, %v", text, isErr)
	}
	if v := k.views(parent)["p1"]; v.State != "working" {
		t.Errorf("a refused return changed the child: %+v", v)
	}
	ret := parent.must("return", `{"drop_peers":true}`)
	var out struct {
		Derived []DerivedEnd `json:"derived"`
	}
	if err := json.Unmarshal([]byte(ret), &out); err != nil || len(out.Derived) != 2 {
		t.Fatalf("the parent's return: %s, %v", ret, err)
	}
	got := map[string]DerivedEnd{}
	for _, e := range out.Derived {
		got[e.Handle] = e
	}
	if got["p1"].Was != "working" || got["p1"].Reason != "parent returned" || got["p2"].Was != "offered" {
		t.Errorf("what became of each: %+v", out.Derived)
	}
	// The working child's next call of any tool is refused, saying the parent ended.
	for tool, args := range map[string]string{"read": `{"path":"w.txt"}`, "bash": `{"command":"true"}`, "return": `{}`, "status": `{}`} {
		if text, isErr := callUnstamped(t, working.r, tool, args); !isErr || !strings.Contains(text, "the parent place ended (returned)") {
			t.Errorf("%s after the parent's end: %q, %v", tool, text, isErr)
		}
	}
	if text, isErr := k.tryOpen(d2.Secret); !isErr || !strings.Contains(text, opensNothing) {
		t.Errorf("a secret after the parent's end: %q, %v", text, isErr)
	}
	k.noLeak(parent, []string{d1.Secret, d2.Secret}, true)
	k.noLeak(working, []string{d1.Secret, d2.Secret}, false)
}

func TestTheParentsAbandonNamesTheHandlesToo(t *testing.T) {
	k := newPeerKit(t, nil)
	parent := k.parent()
	k.derive(parent)
	if text, isErr := parent.do("abandon", `{}`); !isErr || !strings.Contains(text, "p1 is offered") {
		t.Errorf("an abandon with an offered peer: %q, %v", text, isErr)
	}
	ret := parent.must("abandon", `{"drop_peers":true}`)
	if !strings.Contains(ret, `"handle":"p1"`) || !strings.Contains(ret, "parent abandoned") {
		t.Errorf("the parent's abandon: %s", ret)
	}
	k.noLeak(parent, nil, true)
}

func TestTheCapOnADerivedPlacesAParentHolds(t *testing.T) {
	k := newPeerKit(t, func(o *Options) { o.Peers.Max = 2 })
	parent := k.parent()
	k.derive(parent)
	d2 := k.derive(parent)
	if text, isErr := parent.do("derive", freshVerifier(t)); !isErr || !strings.Contains(text, "already holds 2 derived places") || !strings.Contains(text, "p1 offered, p2 offered") {
		t.Errorf("a third derive: %q, %v", text, isErr)
	}
	// A returned place keeps its slot until it is brought or dropped, and the refusal names it.
	k.open(d2.Secret).must("return", `{}`)
	if text, isErr := parent.do("derive", freshVerifier(t)); !isErr || !strings.Contains(text, "p2 held") {
		t.Errorf("a derive while one is held: %q, %v", text, isErr)
	}
	parent.must("bring", `{"handle":"p2"}`)
	var d DeriveResult
	if err := json.Unmarshal([]byte(parent.must("derive", freshVerifier(t))), &d); err != nil || d.Handle != "p3" {
		t.Errorf("a derive after a bring: %+v, %v", d, err)
	}
}

func TestAMakerThatKeepsNoPeersPlacesOffersNoPeerTools(t *testing.T) {
	m := newFakeMaker(t)
	srv := newBox(t, testOptions(m))
	r := client(t, srv)
	for _, s := range r.Sets() {
		if s.ID == PeerSetID {
			t.Errorf("the peer set is offered: %v", r.Sets())
		}
	}
	c := cli{t: t, r: r}
	mustOK(t, c, "make", `{}`)
	if text, isErr := c.do("derive", freshVerifier(t)); !isErr || !strings.Contains(text, "keeps no peers' places") {
		t.Errorf("derive: %q, %v", text, isErr)
	}
	st, _ := sdk.NewInMemoryTransports()
	if _, err := srv.ConnectDerived(context.Background(), st, "x"); !errors.Is(err, ErrSecret) {
		t.Errorf("a token: %v", err)
	}
}

func TestThePeerToolsClaimSomething(t *testing.T) {
	k := newPeerKit(t, nil)
	r := client(t, k.srv)
	for _, c := range []struct{ tool, args, want string }{
		{"bring", `{"handle":"p1"}`, "peer:bring:p1"},
		{"derived", `{}`, "peer:derived"},
	} {
		f, err := r.Facts(bounded(t), connect.Call{Tool: c.tool, Call: call(c.tool, c.args).Call})
		if err != nil || len(f.Calls) == 0 {
			t.Errorf("%s claims %+v, %v", c.tool, f.Calls, err)
			continue
		}
		found := false
		for _, fc := range f.Calls {
			if fc.Text == c.want {
				found = true
			}
			if strings.Contains(fc.Text, "SECRET-VALUE") || strings.Contains(string(fc.Args), "SECRET-VALUE") {
				t.Errorf("%s claims the secret: %+v", c.tool, fc)
			}
		}
		if !found {
			t.Errorf("%s claims %+v; want %s", c.tool, f.Calls, c.want)
		}
	}
	parent := k.parent()
	f, err := r.Facts(bounded(t), call("drop", `{"handle":"p1"}`))
	_ = parent
	if err != nil || len(f.Calls) == 0 {
		t.Errorf("drop claims %+v, %v", f.Calls, err)
	}
}

func TestAHeldPlaceNotBroughtBlocksTheParentsEndAndABroughtOneDoesNot(t *testing.T) {
	k := newPeerKit(t, nil)
	parent := k.parent()
	d := k.derive(parent)
	k.open(d.Secret).must("return", `{}`)
	text, isErr := parent.do("return", `{}`)
	if !isErr || !strings.Contains(text, "p1 is held, not brought") || !strings.Contains(text, "work "+k.m.oid[:12]) {
		t.Errorf("a return with a held place: %q, %v", text, isErr)
	}
	// Brought, it no longer blocks; a gone one never did.
	parent.must("bring", `{"handle":"p1"}`)
	d2 := k.derive(parent)
	parent.must("drop", `{"handle":"p2"}`)
	_ = d2
	ret := parent.must("return", `{}`)
	if !strings.Contains(ret, `"was":"brought"`) {
		t.Errorf("the return: %s", ret)
	}
	k.noLeak(parent, []string{d.Secret, d2.Secret}, true)
}

func TestWhatAMakerSaysIsCleanedOfEveryChildItEverMade(t *testing.T) {
	k := newPeerKit(t, nil)
	parent := k.parent()
	first := k.derive(parent)
	_ = first
	firstID := k.m.ids()[0]
	parent.must("drop", `{"handle":"p1"}`)
	// Past what the book remembers of ended handles, the id is still cleaned.
	for range maxEnded + 3 {
		dr := k.derive(parent)
		parent.must("drop", `{"handle":"`+dr.Handle+`"}`)
	}
	if v := k.views(parent); v["p1"].Handle != "" {
		t.Fatalf("the handle p1 is still in the book: %+v", v["p1"])
	}
	// A bring that fails names the place in the maker's words.
	d := k.derive(parent)
	k.open(d.Secret).must("return", `{}`)
	k.m.failBring = true
	k.m.extraNote = "checkout: the work of place " + firstID + " was kept"
	text, isErr := parent.do("bring", `{"handle":"`+d.Handle+`"}`)
	if !isErr || strings.Contains(text, k.m.ids()[len(k.m.ids())-1]) || !strings.Contains(text, d.Handle) {
		t.Errorf("a failed bring: %q, %v", text, isErr)
	}
	k.m.failBring = false
	parent.must("bring", `{"handle":"`+d.Handle+`"}`)
	ret := parent.must("return", `{}`)
	if strings.Contains(ret, firstID) || !strings.Contains(ret, "p1") {
		t.Errorf("the return names the first child's place or not its handle: %s", ret)
	}
	k.noLeak(parent, nil, true)
}

// A drop while the child's session is opening the place leaves it gone: the session
// takes nothing, says why, and no place or slot is left.
func TestADropWhileTheChildOpensLeavesItGone(t *testing.T) {
	var armed atomic.Bool
	entered := make(chan struct{}, 1)
	gate := make(chan struct{})
	k := newPeerKit(t, func(o *Options) {
		inner := o.Dial
		o.Dial = func(ctx context.Context, argv []string) (sdk.Transport, error) {
			if armed.Load() {
				entered <- struct{}{}
				<-gate
			}
			return inner(ctx, argv)
		}
		o.Peers.Max = 1
	})
	parent := k.parent()
	d := k.derive(parent)
	armed.Store(true)
	var text string
	var isErr bool
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		text, isErr = k.tryOpen(d.Secret)
	}()
	<-entered
	parent.must("drop", `{"handle":"p1"}`)
	armed.Store(false)
	close(gate)
	<-finished
	if !isErr || !strings.Contains(text, "dropped by its parent") {
		t.Errorf("the make of a dropped place: %q, %v", text, isErr)
	}
	if v := k.views(parent)["p1"]; v.State != "gone" || v.Reason != "dropped" {
		t.Errorf("after the race: %+v", v)
	}
	if kid := k.m.kid(k.m.ids()[0]); kid.state != workspace.StateGone || len(k.m.rested) != 0 {
		t.Errorf("the maker's place: %+v, rested %v", kid, k.m.rested)
	}
	// The slot is free: the cap is one.
	if again := k.derive(parent); again.Handle != "p2" {
		t.Errorf("a derive after the race: %+v", again)
	}
}

// A drop while the child returns leaves it gone, whatever the maker made of the return.
func TestADropWhileTheChildReturnsLeavesItGone(t *testing.T) {
	k := newPeerKit(t, func(o *Options) { o.Peers.Max = 1 })
	parent := k.parent()
	d := k.derive(parent)
	child := k.open(d.Secret)
	k.m.returnEntered, k.m.returnGate = make(chan struct{}, 1), make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		child.do("return", `{}`)
	}()
	<-k.m.returnEntered
	parent.must("drop", `{"handle":"p1"}`)
	close(k.m.returnGate)
	<-finished
	if v := k.views(parent)["p1"]; v.State != "gone" || v.Reason != "dropped" {
		t.Errorf("after the race: %+v", v)
	}
	if text, isErr := k.tryOpen(d.Secret); !isErr || !strings.Contains(text, opensNothing) {
		t.Errorf("the secret after the race: %q, %v", text, isErr)
	}
	if again := k.derive(parent); again.Handle != "p2" {
		t.Errorf("a derive after the race (the slot is free): %+v", again)
	}
}

// A place taken over has the derived places no handle is held for dropped.
func TestAPlaceTakenOverDropsTheChildrenItHoldsNoHandleFor(t *testing.T) {
	k := newPeerKit(t, func(o *Options) {
		o.Allow.Persistent = true
		o.Persistent = func(context.Context, string) (workspace.Made, bool, error) {
			return workspace.Made{ID: "fff000000001", Persistent: true, Workdir: "", Descriptor: workspace.Descriptor{Root: "/work/repo"}, Place: fakePlace()}, true, nil
		}
	})
	for _, id := range []string{"abcdef012301", "abcdef012302"} {
		k.m.kids[id] = &fakeKid{id: id, parent: "fff000000001", state: workspace.StateResting}
		k.m.order = append(k.m.order, id)
	}
	gone := "abcdef012303"
	k.m.kids[gone] = &fakeKid{id: gone, parent: "fff000000001", state: workspace.StateGone, reason: "dropped"}
	k.m.order = append(k.m.order, gone)
	parent := k.session()
	text := parent.must("make", `{"persistent":true}`)
	if len(k.m.dropped) != 2 {
		t.Errorf("the maker dropped %v; want the two resting children", k.m.dropped)
	}
	p, err := parent.r.Place(bounded(t))
	if err != nil || p == nil || !strings.Contains(notesOf(p), "0 adopted, with their handles, and 2 dropped") {
		t.Errorf("the statement: %v, %v", p, err)
	}
	for _, id := range k.m.ids() {
		if strings.Contains(notesOf(p), id) || strings.Contains(text, id) {
			t.Errorf("a child's id is told: %s", id)
		}
	}
}

// A session may derive only so many places in all.
func TestASessionDerivesAtMostSoManyPlaces(t *testing.T) {
	k := newPeerKit(t, nil)
	parent := k.parent()
	for i := range maxDerives {
		dr := k.derive(parent)
		if dr.Handle != fmt.Sprintf("p%d", i+1) {
			t.Fatalf("derive %d gave %s", i+1, dr.Handle)
		}
		parent.must("drop", `{"handle":"`+dr.Handle+`"}`)
	}
	if text, isErr := parent.do("derive", freshVerifier(t)); !isErr || !strings.Contains(text, "the most it may in all") {
		t.Errorf("a derive past the bound: %q, %v", text, isErr)
	}
}

func TestAHeldHeadIsAPlainBranchName(t *testing.T) {
	for in, want := range map[string]string{
		"refs/returned/heads/derived":   "derived",
		"refs/returned/heads/feature/x": "feature/x",
		"refs/returned/detached/1":      "detached/1",
		"refs/returned/heads/work":      "work",
	} {
		if got := plainHead(in); got != want {
			t.Errorf("plainHead(%q) = %q; want %q", in, got, want)
		}
	}
}

// persistentKit is a peer kit whose parents are persistent places: a session that ends
// leaves the place, and the next session's make finds it again.
type persistentKit struct {
	*peerKit
	mu     sync.Mutex
	stored *workspace.Made
}

func newPersistentKit(t *testing.T) *persistentKit {
	t.Helper()
	pk := &persistentKit{}
	pk.peerKit = newPeerKit(t, func(o *Options) {
		o.Allow.Persistent = true
		o.Persistent = func(context.Context, string) (workspace.Made, bool, error) {
			pk.mu.Lock()
			defer pk.mu.Unlock()
			if pk.stored != nil {
				return *pk.stored, true, nil
			}
			return workspace.Made{}, false, nil
		}
	})
	return pk
}

// parent is a session that made the persistent place, the first time.
func (pk *persistentKit) parent() *psession {
	pk.t.Helper()
	p := pk.session()
	p.must("make", `{"persistent":true}`)
	pk.mu.Lock()
	made, _, _ := pk.m.recorded()
	made0 := workspace.Made{ID: made[0], Workdir: pk.m.dir, Place: fakePlace(), Persistent: true}
	pk.stored = &made0
	pk.mu.Unlock()
	return p
}

// close ends a session and waits until the server has let go of the place.
func (pk *persistentKit) close(p *psession) {
	pk.t.Helper()
	if err := p.r.Close(); err != nil {
		pk.t.Fatal(err)
	}
	eventually(pk.t, "the server to let go of the place", func() bool {
		pk.srv.mu.Lock()
		defer pk.srv.mu.Unlock()
		return pk.srv.holds[pk.loc] == nil
	})
}

// A persistent parent's end keeps its children; the session that takes the place over
// adopts what this server holds, with the handles, and drops what it does not know.
func TestAPersistentParentKeepsItsChildrenAndTheNextSessionAdoptsThem(t *testing.T) {
	t.Run("a resting child", func(t *testing.T) {
		k := newPersistentKit(t)
		a := k.parent()
		d := k.derive(a)
		child := k.open(d.Secret)
		child.r.Close()
		eventually(t, "the child to rest", func() bool { return k.views(a)["p1"].State == "resting" })
		k.close(a)
		if len(k.m.dropped) != 0 || len(k.m.returned) != 0 {
			t.Fatalf("a persistent parent's end dropped %v, returned %v", k.m.dropped, k.m.returned)
		}
		b := k.session()
		b.must("make", `{"persistent":true}`)
		if v := k.views(b)["p1"]; v.State != "resting" {
			t.Errorf("the adopted handle: %+v", v)
		}
		p, err := b.r.Place(bounded(t))
		if err != nil || p == nil || !strings.Contains(notesOf(p), "1 adopted, with their handles, and 0 dropped") {
			t.Errorf("the statement: %v, %v", p, err)
		}
		// The old secret still opens it, and handles go on after the adopted ones.
		again := k.open(d.Secret)
		if v := k.views(b)["p1"]; v.State != "working" {
			t.Errorf("after the redeem: %+v", v)
		}
		again.must("write", `{"path":"r.txt","content":"x"}`)
		if next := k.derive(b); next.Handle != "p2" {
			t.Errorf("the next handle: %+v", next)
		}
		k.noLeak(b, []string{d.Secret}, true)
	})
	t.Run("a working child", func(t *testing.T) {
		k := newPersistentKit(t)
		a := k.parent()
		d := k.derive(a)
		child := k.open(d.Secret)
		child.must("write", `{"path":"w.txt","content":"x"}`)
		k.close(a)
		b := k.session()
		b.must("make", `{"persistent":true}`)
		// Its session goes on untouched.
		child.must("write", `{"path":"w2.txt","content":"x"}`)
		if v := k.views(b)["p1"]; v.State != "working" {
			t.Errorf("the adopted handle: %+v", v)
		}
		if text, isErr := b.do("bring", `{"handle":"p1"}`); !isErr || !strings.Contains(text, "p1 is working") {
			t.Errorf("bring of a working child: %q, %v", text, isErr)
		}
		// And it returns to its new parent.
		child.must("return", `{}`)
		if v := k.views(b)["p1"]; v.State != "held" {
			t.Errorf("after its return: %+v", v)
		}
		b.must("bring", `{"handle":"p1"}`)
	})
	t.Run("a held child", func(t *testing.T) {
		k := newPersistentKit(t)
		a := k.parent()
		d := k.derive(a)
		k.open(d.Secret).must("return", `{}`)
		k.close(a)
		b := k.session()
		b.must("make", `{"persistent":true}`)
		if v := k.views(b)["p1"]; v.State != "held" || len(v.Heads) != 1 {
			t.Errorf("the adopted handle: %+v", v)
		}
		var br BringResult
		if err := json.Unmarshal([]byte(b.must("bring", `{"handle":"p1"}`)), &br); err != nil || len(br.Repos) != 1 || br.Repos[0].Heads[0].Name != "refs/remotes/derived/p1/work" {
			t.Errorf("bring after the resume: %+v, %v", br, err)
		}
	})
	t.Run("a child no one knows", func(t *testing.T) {
		k := newPersistentKit(t)
		a := k.parent()
		d := k.derive(a)
		k.open(d.Secret).r.Close()
		// A child of a server that ended: the maker holds it, no registry entry does.
		parentID, _, _ := k.m.recorded()
		const unknown = "abcdef0123ff"
		k.m.pmu.Lock()
		k.m.kids[unknown] = &fakeKid{id: unknown, parent: parentID[0], state: workspace.StateResting}
		k.m.order = append(k.m.order, unknown)
		k.m.pmu.Unlock()
		eventually(t, "the child to rest", func() bool { return k.views(a)["p1"].State == "resting" })
		k.close(a)
		b := k.session()
		text := b.must("make", `{"persistent":true}`)
		if len(k.m.dropped) != 1 || k.m.dropped[0] != unknown {
			t.Errorf("the maker dropped %v; want only the unknown child", k.m.dropped)
		}
		p, err := b.r.Place(bounded(t))
		if err != nil || p == nil || !strings.Contains(notesOf(p), "1 adopted, with their handles, and 1 dropped") {
			t.Errorf("the statement: %v, %v", p, err)
		}
		if strings.Contains(notesOf(p), unknown) || strings.Contains(text, unknown) {
			t.Errorf("an id is told")
		}
		if v := k.views(b)["p1"]; v.State != "resting" {
			t.Errorf("the known child: %+v", v)
		}
	})
}

// A transport that closes does not end a non-persistent parent that holds a peer's work:
// the place is left for the sweep, and the close says what is left.
func TestANonPersistentParentWithLivePeersIsLeftNotReturned(t *testing.T) {
	k := newPeerKit(t, nil)
	parent := k.parent()
	d := k.derive(parent)
	child := k.open(d.Secret)
	child.must("write", `{"path":"w.txt","content":"x"}`)
	d2 := k.derive(parent)
	k.open(d2.Secret).must("return", `{}`)
	if err := parent.r.Close(); err != nil {
		t.Fatal(err)
	}
	err := closeWithin(t, k.srv)
	if err == nil || !strings.Contains(err.Error(), "was left, not returned") || !strings.Contains(err.Error(), "p1 ") || !strings.Contains(err.Error(), "p2 held") {
		t.Fatalf("the close: %v", err)
	}
	for _, id := range k.m.ids() {
		if strings.Contains(err.Error(), id) {
			t.Errorf("the error names a child: %v", err)
		}
	}
	made, returned, _ := k.m.recorded()
	for _, id := range returned {
		if id == made[0] {
			t.Errorf("the parent was returned: %v", returned)
		}
	}
	if len(k.m.dropped) != 0 {
		t.Errorf("the maker dropped %v", k.m.dropped)
	}
}

func TestANonPersistentParentWhoseChildrenAreOverIsReturned(t *testing.T) {
	k := newPeerKit(t, nil)
	parent := k.parent()
	d := k.derive(parent)
	k.open(d.Secret).must("return", `{}`)
	parent.must("bring", `{"handle":"p1"}`)
	d2 := k.derive(parent)
	_ = d2
	parent.must("drop", `{"handle":"p2"}`)
	if err := parent.r.Close(); err != nil {
		t.Fatal(err)
	}
	if err := closeWithin(t, k.srv); err != nil {
		t.Errorf("the close: %v", err)
	}
	made, returned, _ := k.m.recorded()
	found := false
	for _, id := range returned {
		if id == made[0] {
			found = true
		}
	}
	if !found {
		t.Errorf("the parent was not returned: %v", returned)
	}
}

// What was cleaned is still the error it was, for errors.Is.
func TestACleanedErrorUnwrapsToTheOriginal(t *testing.T) {
	k := newPeerKit(t, nil)
	parent := k.parent()
	k.derive(parent)
	s, _ := k.srv.newSession()
	s.issued = map[string]string{"abcdef012399": "p9"}
	orig := fmt.Errorf("place abcdef012399 is gone: %w", workspace.ErrPlaceGone)
	got := s.cleanErr(orig)
	if strings.Contains(got.Error(), "abcdef012399") || !strings.Contains(got.Error(), "p9") || !errors.Is(got, workspace.ErrPlaceGone) {
		t.Errorf("cleanErr = %v (is gone: %v)", got, errors.Is(got, workspace.ErrPlaceGone))
	}
	if same := s.cleanErr(errors.New("nothing to clean")); same.Error() != "nothing to clean" {
		t.Errorf("an error with no id: %v", same)
	}
}

func TestAPlaceLeftWithLivePeersIsEndedAfterItsAge(t *testing.T) {
	k := newPeerKit(t, func(o *Options) { o.Peers.LeftMaxAge = 30 * time.Minute })
	parent := k.parent()
	d := k.derive(parent)
	child := k.open(d.Secret)
	child.must("write", `{"path":"w.txt","content":"x"}`)
	if text, isErr := parent.do("return", `{}`); !isErr || !strings.Contains(text, "LeftMaxAge") {
		t.Errorf("the refusal does not say the timer: %q", text)
	}
	parent.r.Close()
	err := closeWithin(t, k.srv)
	if err == nil || !strings.Contains(err.Error(), "p1 ") {
		t.Fatalf("close: %v", err)
	}
	made, _, _ := k.m.recorded()
	k.clock.advance(10 * time.Minute)
	k.srv.endLeft(context.Background())
	if _, ret, _ := k.m.recorded(); len(ret) != 0 {
		t.Errorf("returned too early: %v", ret)
	}
	k.clock.advance(25 * time.Minute)
	k.srv.endLeft(context.Background())
	_, ret, _ := k.m.recorded()
	if len(ret) != 1 || ret[0] != made[0] || len(k.m.dropped) != 1 {
		t.Errorf("returned %v, dropped %v", ret, k.m.dropped)
	}
	if text, isErr := callUnstamped(t, child.r, "read", `{"path":"w.txt"}`); !isErr {
		t.Errorf("the peer still works: %q", text)
	}
	k.srv.mu.Lock()
	var told []string
	for _, e := range k.srv.errs {
		told = append(told, e.Error())
	}
	k.srv.mu.Unlock()
	joined := strings.Join(told, "\n")
	i := strings.Index(joined, "was ended after being left")
	if i < 0 || !strings.Contains(joined[i:], "dropped: p1 ") {
		t.Fatalf("recorded: %s", joined)
	}
	for _, id := range append(k.m.ids(), made...) {
		if strings.Contains(joined[i:], id) {
			t.Errorf("an id is recorded: %s", joined[i:])
		}
	}
}

func TestAnAdoptedHandleThatIsTakenIsRenumbered(t *testing.T) {
	k := newPeerKit(t, nil)
	a := k.parent()
	k.derive(a) // p1 of a
	var c *child
	k.srv.peerReg.mu.Lock()
	for x := range k.srv.peerReg.all {
		c = x
	}
	k.srv.peerReg.mu.Unlock()
	if c == nil {
		t.Fatal("no live child")
	}
	s, _ := k.srv.newSession()
	s.book().children["p1"] = &child{handle: "p1", state: peerGone}
	s.book().order = []string{"p1"}
	s.book().next = 1
	s.adopt(c)
	if c.handle != "p2" || s.book().children["p2"] != c || s.book().children["p1"].state != peerGone {
		t.Errorf("handle %s, book %v", c.handle, s.book().children)
	}
	if len(s.renamed) != 1 || !strings.Contains(s.renamed[0], "is now p2") {
		t.Errorf("renamed %v", s.renamed)
	}
	s.mu.Lock()
	s.made, s.m = true, workspace.Made{ID: "x"}
	s.mu.Unlock()
	if notes := s.peerNotes(); len(notes) != 1 || !strings.Contains(notes[0].Text, "renumbered") {
		t.Errorf("notes %v", notes)
	}
}
