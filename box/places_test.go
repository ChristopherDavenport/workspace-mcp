package box

// A session has one place, by make, derive or reopen, and no place belongs to another.

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	workspace "github.com/ChristopherDavenport/agentworkspace"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/connect"
)

// eventually waits for f, for what, and fails after 20 seconds.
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

func notesOf(p *workspace.Place) string {
	var b strings.Builder
	for _, n := range p.Notes {
		b.WriteString(n.Text + "\n")
	}
	return b.String()
}

// placesKit is a server over a maker that derives places.
type placesKit struct {
	t   *testing.T
	m   *placesFake
	srv *Server
}

func newPlacesKit(t *testing.T, edit func(*Options)) *placesKit {
	t.Helper()
	m, o := placesOptions(t, edit)
	return &placesKit{t: t, m: m, srv: newBox(t, o)}
}

// newFailingKit is newPlacesKit for a test whose server's Close reports errors, which it reads.
func newFailingKit(t *testing.T, edit func(*Options)) *placesKit {
	t.Helper()
	m, o := placesOptions(t, edit)
	srv, err := NewServer(o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeWithin(t, srv) })
	return &placesKit{t: t, m: m, srv: srv}
}

func placesOptions(t *testing.T, edit func(*Options)) (*placesFake, Options) {
	t.Helper()
	m := newPlacesFake(t)
	o := testOptions(m.fakeMaker)
	o.Maker, o.Dial = m, m.dial
	if edit != nil {
		edit(&o)
	}
	return m, o
}

// failingDial makes o's places start no offering while the returned flag is set.
func failingDial(o *Options) *atomic.Bool {
	fail := &atomic.Bool{}
	dial := o.Dial
	o.Dial = func(ctx context.Context, argv []string) (sdk.Transport, error) {
		if fail.Load() {
			return nil, errors.New("the offering did not start")
		}
		return dial(ctx, argv)
	}
	return fail
}

// rested derives from a new session, closes it and answers the id of the place at rest.
func (k *placesKit) rested(from string) string {
	k.t.Helper()
	before := k.held()
	c, id := k.derive(from)
	c.r.Close()
	eventually(k.t, "the place to rest", func() bool { return k.state(id) == workspace.StateResting && k.held() == before })
	return id
}

// session is a client of a new session, with no place.
func (k *placesKit) session() cli {
	k.t.Helper()
	return cli{t: k.t, r: client(k.t, k.srv)}
}

// must calls a tool that must succeed, and answers its text.
func (c cli) must(tool, args string) string {
	c.t.Helper()
	return mustOK(c.t, c, tool, args)
}

// got calls a tool that gives c its place, and answers the place's id.
func got(t *testing.T, c cli, tool, args string) string {
	t.Helper()
	ans := decodeAs[madeAnswer](t, mustOK(t, c, tool, args))
	if ans.Made.ID == "" {
		t.Fatalf("%s answered no place", tool)
	}
	return ans.Made.ID
}

func (k *placesKit) place() (cli, string) {
	k.t.Helper()
	c := k.session()
	return c, got(k.t, c, toolMake, `{}`)
}

func (k *placesKit) derive(from string) (cli, string) {
	k.t.Helper()
	c := k.session()
	return c, got(k.t, c, toolDerive, `{"from":"`+from+`"}`)
}

// returned derives from a new session, returns at once and answers the held place's id.
func (k *placesKit) returned(from string) string {
	k.t.Helper()
	c, id := k.derive(from)
	mustOK(k.t, c, toolReturn, `{}`)
	return id
}

// state is the maker's state of the derived place id.
func (k *placesKit) state(id string) workspace.DerivedState {
	kid, _ := k.m.kid(id)
	return kid.state
}

// held is the number of keys the server holds.
func (k *placesKit) held() int {
	k.srv.mu.Lock()
	defer k.srv.mu.Unlock()
	return len(k.srv.holds)
}

// refused calls a tool that must be refused with want in its text, and with the reason code.
func refused(t *testing.T, c cli, tool, args, code, want string) {
	t.Helper()
	res, err := c.r.Call(bounded(t), call(tool, args))
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("%s %s: %v, %q; want a refusal containing %q", tool, args, err, res.Output.Text, want)
		return
	}
	if got := connect.Reason(err); got != code {
		t.Errorf("%s %s: reason %q, want %q (%v)", tool, args, got, code, err)
	}
}

func byID(id string) string { return `{"place":"` + id + `"}` }

func TestADerivedPlaceIsInAGroupOnlyWhenAsked(t *testing.T) {
	k := newPlacesKit(t, func(o *Options) { o.Allow.Groups = true })
	a := k.session()
	aid := got(t, a, toolMake, `{"group":"site","member":"web"}`)
	k.derive(aid)
	got(t, k.session(), toolDerive, `{"from":"`+aid+`","group":"site","member":"client"}`)
	k.m.pmu.Lock()
	defer k.m.pmu.Unlock()
	if g := k.m.groups; len(g) != 2 || g[0] != nil || g[1] == nil || *g[1] != (workspace.PlaceGroup{Name: "site", Member: "client"}) {
		t.Errorf("the maker was asked to derive into %+v; want no group, then the one named", g)
	}
}

func TestAGroupIsRefusedToADeriveUnlessAllowed(t *testing.T) {
	k := newPlacesKit(t, nil)
	_, aid := k.place()
	refused(t, k.session(), toolDerive, `{"from":"`+aid+`","group":"site","member":"client"}`, "", "Allow.Groups")
	if len(k.m.kids) != 0 {
		t.Error("the refused derive made a place")
	}
}

func TestAPlaceIsDerivedFromAnotherSessionsAtAnyDepth(t *testing.T) {
	k := newPlacesKit(t, nil)
	a, aid := k.place()
	mustOK(t, a, "write", `{"path":"a.txt","content":"of the source"}`)
	b, bid := k.derive(aid)
	mustOK(t, b, "write", `{"path":"b.txt","content":"of the first"}`)
	c, cid := k.derive(bid)
	for name, want := range map[string]string{"a.txt": "of the source", "b.txt": "of the first"} {
		if got := mustOK(t, c, "read", `{"path":"`+name+`"}`); !strings.Contains(got, want) {
			t.Errorf("at depth two %s = %q, want %q", name, got, want)
		}
	}
	if kid, _ := k.m.kid(cid); kid.from != bid {
		t.Errorf("derived from %s, want %s", kid.from, bid)
	}
	if _, isErr := a.do("read", `{"path":"b.txt"}`); !isErr {
		t.Error("the source reads the derived place's file")
	}
	// A session has one place.
	for tool, args := range map[string]string{toolMake: `{}`, toolDerive: `{"from":"` + aid + `"}`, toolReopen: byID(bid)} {
		if text, isErr := c.do(tool, args); !isErr || !strings.Contains(text, "made already") {
			t.Errorf("%s in a session with a place: %q", tool, text)
		}
	}
	list := mustOK(t, k.session(), toolDerived, `{"of":"`+aid+`"}`)
	if !strings.Contains(list, bid) || strings.Contains(list, cid) || !strings.Contains(list, `"working"`) {
		t.Errorf("derived of the source: %s", list)
	}
}

func TestADerivedPlaceWorksOnAfterItsSourceEndsAndItsReturnHoldsItsWork(t *testing.T) {
	k := newPlacesKit(t, nil)
	a, aid := k.place()
	b, bid := k.derive(aid)
	mustOK(t, a, toolReturn, `{}`)
	mustOK(t, b, "write", `{"path":"b.txt","content":"later"}`)
	text := mustOK(t, b, toolReturn, `{}`)
	if !strings.Contains(text, heldNote) || k.state(bid) != workspace.StateHeld {
		t.Errorf("the derived place's return (%s): %s", k.state(bid), text)
	}
	refused(t, k.session(), toolDerive, `{"from":"`+aid+`"}`, ReasonNotDerivable, "no session holds the place")
	if k.held() != 0 {
		t.Errorf("%d holds left after both ended", k.held())
	}
}

func TestAPlaceAtRestIsReopened(t *testing.T) {
	k := newPlacesKit(t, nil)
	_, aid := k.place()
	b, bid := k.derive(aid)
	mustOK(t, b, "write", `{"path":"b.txt","content":"kept"}`)
	b.r.Close()
	eventually(t, "the place to rest", func() bool { return k.state(bid) == workspace.StateResting && k.held() == 1 })
	c := k.session()
	ans := decodeAs[struct {
		Found bool `json:"found"`
	}](t, mustOK(t, c, toolReopen, byID(bid)))
	if !ans.Found {
		t.Error("reopen answered found = false")
	}
	if got := mustOK(t, c, "read", `{"path":"b.txt"}`); !strings.Contains(got, "kept") {
		t.Errorf("the reopened place's file: %q", got)
	}
	if text := statementText(t, c); !strings.Contains(text, heldNote) {
		t.Errorf("the reopened place's statement: %s", text)
	}
}

func TestAHeldPlaceIsRefusedToReopenDropBringAndLand(t *testing.T) {
	k := newPlacesKit(t, nil)
	a, aid := k.place()
	_, bid := k.derive(aid)
	for _, tc := range []struct {
		tool string
		args func(id string) string
	}{
		{toolReopen, byID},
		{toolDrop, byID},
		{toolBring, func(id string) string { return `{"from":"` + id + `","as":"x"}` }},
		{toolLand, byID},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			// Another session's place, and for the calls a session with a place makes, its own.
			c := k.session()
			if tc.tool == toolBring {
				c, _ = k.place()
			}
			for _, id := range []string{aid, bid} {
				refused(t, c, tc.tool, tc.args(id), ReasonInUse, "a session holds the place "+id)
			}
			if tc.tool != toolReopen {
				refused(t, a, tc.tool, tc.args(aid), ReasonInUse, "a session holds the place "+aid)
			}
		})
	}
	if k.state(bid) != workspace.StateWorking || len(k.m.dropped) != 0 {
		t.Errorf("a refused call reached the maker: %s, dropped %v", k.state(bid), k.m.dropped)
	}
	// The holds are as they were: each session's place is still its own.
	refused(t, k.session(), toolDrop, byID(bid), ReasonInUse, "a session holds the place")
}

func TestOfTwoSessionsReopeningOnePlaceAtOnceOneWins(t *testing.T) {
	k := newPlacesKit(t, nil)
	_, aid := k.place()
	b, bid := k.derive(aid)
	b.r.Close()
	eventually(t, "the place to rest", func() bool { return k.state(bid) == workspace.StateResting && k.held() == 1 })
	sessions := []cli{k.session(), k.session()}
	texts := make([]string, len(sessions))
	failed := make([]bool, len(sessions))
	var wg sync.WaitGroup
	for i, c := range sessions {
		wg.Add(1)
		go func() {
			defer wg.Done()
			texts[i], failed[i] = c.do(toolReopen, byID(bid))
		}()
	}
	wg.Wait()
	if failed[0] == failed[1] {
		t.Fatalf("want one winner: %v %q", failed, texts)
	}
	if len(k.m.reopened) != 1 {
		t.Errorf("reopened %v", k.m.reopened)
	}
	// The loser may try again with another call.
	loser := sessions[0]
	if failed[1] {
		loser = sessions[1]
	}
	mustOK(t, loser, toolMake, `{}`)
}

func TestAFailedStartIsUndoneForEachWayToAPlace(t *testing.T) {
	var fail *atomic.Bool
	k := newPlacesKit(t, func(o *Options) { fail = failingDial(o) })
	_, aid := k.place()
	b, bid := k.derive(aid)
	b.r.Close()
	eventually(t, "the place to rest", func() bool { return k.state(bid) == workspace.StateResting && k.held() == 1 })
	for _, tc := range []struct {
		tool, args string
		undone     func() bool
	}{
		{toolMake, `{}`, func() bool { _, _, abandoned := k.m.recorded(); return len(abandoned) == 1 }},
		{toolDerive, `{"from":"` + aid + `"}`, func() bool { return slices.Equal(k.m.dropped, []string{"abcdef012302"}) }},
		{toolReopen, byID(bid), func() bool { return k.state(bid) == workspace.StateResting && len(k.m.rested) == 2 }},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			c := k.session()
			fail.Store(true)
			text, isErr := c.do(tc.tool, tc.args)
			fail.Store(false)
			if !isErr || !strings.Contains(text, "the offering did not start") {
				t.Fatalf("%q", text)
			}
			if !tc.undone() || k.held() != 1 {
				t.Errorf("not undone: dropped %v, rested %v, %d holds", k.m.dropped, k.m.rested, k.held())
			}
			// The session has no place, and may try again.
			got(t, c, toolMake, `{}`)
			c.r.Close()
			eventually(t, "the session's place to be released", func() bool { return k.held() == 1 })
		})
	}
}

func TestASessionThatClosesWhileItDerivesLeavesThePlaceAtRest(t *testing.T) {
	h := newHook()
	k := newPlacesKit(t, nil)
	_, aid := k.place()
	k.m.deriveHook = h
	s, err := k.srv.newSession()
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := s.derive(bounded(t), aid, groupArgs{})
		done <- err
	}()
	<-h.entered
	if err := s.end(); err != nil {
		t.Fatal(err)
	}
	close(h.release)
	if err := <-done; err == nil || !strings.Contains(err.Error(), "the session ended") {
		t.Errorf("derive = %v", err)
	}
	ids := k.m.ids()
	if len(ids) != 1 || k.state(ids[0]) != workspace.StateResting || k.held() != 1 {
		t.Errorf("derived %v, %d holds", ids, k.held())
	}
}

func TestBringPutsHeldWorkInTheCallersPlaceOnce(t *testing.T) {
	k := newPlacesKit(t, nil)
	_, aid := k.place()
	b := k.returned(aid)
	// Another session's place, not the source.
	c, _ := k.derive(aid)
	args := `{"from":"` + b + `","as":"first"}`
	refused(t, k.session(), toolBring, args, "", "no place: call make first")
	text := mustOK(t, c, toolBring, args)
	const ref = "refs/heads/brought/first/work"
	brought := decodeAs[workspace.Brought](t, text)
	if len(brought.Repos) != 1 || len(brought.Repos[0].Refs) != 1 || brought.Repos[0].Refs[0].Name != ref {
		t.Fatalf("bring: %s", text)
	}
	ids := k.m.ids()
	kid, _ := k.m.kid(ids[len(ids)-1])
	if got := gitIn(t, kid.dir, "rev-parse", ref); got != k.m.oid {
		t.Errorf("%s in the caller's place = %q", ref, got)
	}
	refused(t, c, toolBring, args, ReasonGone, "gone")
	if _, ok := k.srv.keptChecks(b); ok {
		t.Error("the brought place's record is kept")
	}
}

func TestLandAndDrop(t *testing.T) {
	k := newPlacesKit(t, nil)
	_, aid := k.place()
	b := k.returned(aid)
	c, cid := k.derive(aid)
	c.r.Close()
	eventually(t, "the place to rest", func() bool { return k.state(cid) == workspace.StateResting && k.held() == 1 })
	h := k.session() // no place
	k.srv.storeKept(b, keptRecord{Version: keptVersion})
	k.srv.storeKept(cid, keptRecord{Version: keptVersion})
	if text := mustOK(t, h, toolLand, byID(b)); !strings.Contains(text, "workspace/"+b+"/derived") {
		t.Errorf("land: %s", text)
	}
	refused(t, h, toolLand, byID(b), ReasonGone, "gone")
	if text := mustOK(t, h, toolDrop, byID(cid)); !strings.Contains(text, `"state":"resting"`) {
		t.Errorf("drop: %s", text)
	}
	refused(t, h, toolDrop, byID(cid), ReasonGone, "gone")
	refused(t, h, toolReopen, byID(cid), ReasonGone, "the place is over")
	for _, id := range []string{b, cid} {
		if _, ok := k.srv.keptChecks(id); ok {
			t.Errorf("the record of %s is kept", id)
		}
	}
}

func TestAServerHoldsAtMostSoManyDerivedPlaces(t *testing.T) {
	k := newPlacesKit(t, func(o *Options) { o.MaxDerived = 2 })
	_, aid := k.place()
	b, bid := k.derive(aid)
	b.r.Close()
	eventually(t, "the place to rest", func() bool { return k.state(bid) == workspace.StateResting && k.held() == 1 })
	one, _ := k.derive(aid)
	k.derive(aid)
	refused(t, k.session(), toolDerive, `{"from":"`+aid+`"}`, ReasonCap, "holds 2 derived places")
	refused(t, k.session(), toolReopen, byID(bid), ReasonCap, "holds 2 derived places")
	// A return frees a slot; a made place takes none.
	k.place()
	mustOK(t, one, toolReturn, `{}`)
	mustOK(t, k.session(), toolReopen, byID(bid))
}

func TestTwoDerivesAtOnceDoNotPassTheCap(t *testing.T) {
	h := newHook()
	k := newPlacesKit(t, func(o *Options) { o.MaxDerived = 1 })
	_, aid := k.place()
	k.m.deriveHook = h
	first, second := k.session(), k.session()
	done := make(chan bool, 1)
	go func() {
		_, isErr := first.do(toolDerive, `{"from":"`+aid+`"}`)
		done <- isErr
	}()
	<-h.entered
	refused(t, second, toolDerive, `{"from":"`+aid+`"}`, ReasonCap, "holds 1 derived places")
	close(h.release)
	if <-done {
		t.Error("the first derive failed")
	}
}

func TestTheChecksOfADerivedPlaceAreItsSourcesWhateverTheSourceDidToItsTests(t *testing.T) {
	var pc *peerCheck
	k := newPlacesKit(t, func(o *Options) { pc = withChecks(t, o, goModuleWithTests()) })
	a, aid := k.place()
	mustOK(t, a, "read", `{"path":"a_test.go"}`)
	mustOK(t, a, "write", `{"path":"a_test.go","content":"package m\n\nimport \"testing\"\n\nfunc TestNew(t *testing.T) {}\n"}`)
	b, bid := k.derive(aid)
	checksOf := func(c cli) map[string]Check {
		t.Helper()
		var s *session
		k.srv.mu.Lock()
		for id, h := range k.srv.holds {
			if (id == aid) == (c == a) {
				s = h.by
			}
		}
		k.srv.mu.Unlock()
		cs, _ := s.engine.Snapshot()
		return cs
	}
	src, derived := checksOf(a), checksOf(b)
	if len(src["go-test"].Expect) == 0 || !reflect.DeepEqual(src, derived) {
		t.Errorf("the derived place's checks differ:\n source %+v\n derived %+v", src, derived)
	}
	for _, e := range derived["go-test"].Expect {
		if slices.Contains(e.Tests, "TestNew") {
			t.Errorf("the derived place is held to the tests in its tree as found: %v", e.Tests)
		}
	}
	mustOK(t, b, "check", `{"name":"go-vet"}`)
	pc.cm.cmu.Lock()
	defer pc.cm.cmu.Unlock()
	if !slices.Equal(pc.ranOver, []string{bid}) {
		t.Errorf("plans ran over %v, want %s", pc.ranOver, bid)
	}
}

func TestASourceThatReturnsWhileItIsDerivedFromStillGivesItsRecord(t *testing.T) {
	h := newHook()
	k := newPlacesKit(t, func(o *Options) { withChecks(t, o, goModuleWithTests()) })
	a, aid := k.place()
	k.m.derivedHook = h
	b := k.session()
	done := make(chan bool, 1)
	go func() {
		_, isErr := b.do(toolDerive, `{"from":"`+aid+`"}`)
		done <- isErr
	}()
	<-h.entered
	mustOK(t, a, toolReturn, `{}`)
	close(h.release)
	if <-done {
		t.Fatal("derive failed")
	}
	id := k.m.ids()[0]
	if rec, ok := k.srv.keptChecks(id); !ok || len(rec.check("go-test").Default.Expect) == 0 {
		t.Errorf("the derived place's record: %+v, %v", rec, ok)
	}
}

func TestADerivedPlaceHasItsSourcesProjectChecksAndText(t *testing.T) {
	files := goModule()
	files["workspace.md"] = projectMD
	k := newPlacesKit(t, func(o *Options) { withChecks(t, o, files) })
	a, aid := k.place()
	// The source's own copy changes after its make: the derived place reads the record.
	mustOK(t, a, "write", `{"path":"workspace.md","content":"---\n---\nchanged\n"}`)
	b, _ := k.derive(aid)
	if got, want := statusNames(t, b), statusNames(t, a); !slices.Equal(got, want) || !slices.Contains(got, "unit") {
		t.Errorf("the derived place's checks %v, the source's %v", got, want)
	}
	ps, err := a.r.Place(bounded(t))
	if err != nil {
		t.Fatal(err)
	}
	cs, err := b.r.Place(bounded(t))
	if err != nil {
		t.Fatal(err)
	}
	if len(cs.ProjectText) == 0 || !slices.Equal(textsOf(cs.ProjectText), textsOf(ps.ProjectText)) {
		t.Errorf("project text: derived %v, source %v", cs.ProjectText, ps.ProjectText)
	}
}

// A derived place's statement says that its return holds its work, and nothing else of where
// it came from; the source's says nothing. No answer about it names its source either.
func TestTheStatementAndAnswersOfADerivedPlaceNameNoOtherPlace(t *testing.T) {
	k := newPlacesKit(t, func(o *Options) { withChecks(t, o, goModule()) })
	a, aid := k.place()
	b := k.session()
	answers := map[string]string{"derive": mustOK(t, b, toolDerive, `{"from":"`+aid+`"}`)}
	bid := decodeAs[madeAnswer](t, answers["derive"]).Made.ID
	answers["status"] = mustOK(t, b, toolStatus, `{}`)
	statements := func(c cli, says int) {
		t.Helper()
		p, err := c.r.Place(bounded(t))
		if err != nil || p == nil {
			t.Fatal(p, err)
		}
		raw, _ := json.Marshal(p)
		if n := strings.Count(notesOf(p), heldNote); n != says {
			t.Errorf("the note is said %d times, want %d: %s", n, says, notesOf(p))
		}
		for _, bad := range []string{aid, "parent", "peer", derivedNote} {
			if strings.Contains(string(raw), bad) {
				t.Errorf("the statement holds %q: %s", bad, raw)
			}
		}
	}
	statements(a, 0)
	statements(b, 1)
	b.r.Close()
	eventually(t, "the place to rest", func() bool { return k.state(bid) == workspace.StateResting && k.held() == 1 })
	c := k.session()
	answers["reopen"] = mustOK(t, c, toolReopen, byID(bid))
	statements(c, 1)
	answers["return"] = mustOK(t, c, toolReturn, `{}`)
	for name, text := range answers {
		for _, bad := range []string{aid, derivedNote} {
			if strings.Contains(text, bad) {
				t.Errorf("the answer of %s holds %q: %s", name, bad, text)
			}
		}
	}
}

// A persistent place left by an idle session is no derived place: no call that takes an id acts
// on it, and the next make finds it.
func TestAPersistentPlaceLeftIsRefusedToEveryCallByID(t *testing.T) {
	var (
		mu     sync.Mutex
		stored *workspace.Made
	)
	k := newPlacesKit(t, func(o *Options) {
		o.Allow.Persistent = true
		o.Persistent = func(context.Context, string) (workspace.Made, bool, error) {
			mu.Lock()
			defer mu.Unlock()
			if stored != nil {
				return *stored, true, nil
			}
			return workspace.Made{}, false, nil
		}
	})
	s, err := k.srv.newSession()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.makePlace(bounded(t), makeArgs{Persistent: true}); err != nil {
		t.Fatal(err)
	}
	made, _, _ := k.m.recorded()
	id := made[0]
	mu.Lock()
	stored = &workspace.Made{ID: id, Workdir: k.m.dir, Place: fakePlace(), Persistent: true}
	mu.Unlock()
	if err := s.endLeaving(); err != nil || k.held() != 0 {
		t.Fatalf("endLeaving: %v, %d holds", err, k.held())
	}
	refused(t, k.session(), toolDerive, `{"from":"`+id+`"}`, ReasonNotDerivable, "no session holds the place")
	refused(t, k.session(), toolReopen, byID(id), ReasonInUse, "not a derived place")
	refused(t, k.session(), toolDrop, byID(id), "", "not a derived place")
	refused(t, k.session(), toolLand, byID(id), "", "not a derived place")
	other, _ := k.place()
	refused(t, other, toolBring, `{"from":"`+id+`","as":"x"}`, "", "not a derived place")
	if k.held() != 1 {
		t.Errorf("%d holds after the refusals, want the other place's alone", k.held())
	}
	next := k.session()
	ans := decodeAs[struct {
		Made  workspace.Made `json:"made"`
		Found bool           `json:"found"`
	}](t, mustOK(t, next, toolMake, `{"persistent":true}`))
	if !ans.Found || ans.Made.ID != id {
		t.Errorf("the next make: %+v", ans)
	}
}

func TestAnUndoThatFailsLeavesThePlaceBehind(t *testing.T) {
	var fail *atomic.Bool
	k := newFailingKit(t, func(o *Options) { fail = failingDial(o) })
	_, aid := k.place()
	bid := k.rested(aid)
	broken := errors.New("the maker is broken")
	k.m.failAbandons(broken)
	k.m.pmu.Lock()
	k.m.dropErr, k.m.restErr = broken, broken
	k.m.pmu.Unlock()
	fail.Store(true)
	for _, tc := range []struct{ tool, args string }{
		{toolMake, `{}`},
		{toolDerive, `{"from":"` + aid + `"}`},
		{toolReopen, byID(bid)},
	} {
		c := k.session()
		text, isErr := c.do(tc.tool, tc.args)
		if !isErr || !strings.Contains(text, "could not be undone") {
			t.Errorf("%s: %q", tc.tool, text)
		}
		if k.held() != 1 {
			t.Errorf("%s: %d holds, want the source's alone", tc.tool, k.held())
		}
		if text, isErr := c.do(toolMake, `{}`); !isErr || !strings.Contains(text, "made already") {
			t.Errorf("%s: the session got another place: %q", tc.tool, text)
		}
	}
	if err := closeWithin(t, k.srv); err == nil || strings.Count(err.Error(), "was left behind") != 3 {
		t.Errorf("close: %v", err)
	}
}

func TestARestThatFailsAtASessionsEndIsReportedByClose(t *testing.T) {
	k := newFailingKit(t, nil)
	_, aid := k.place()
	b, bid := k.derive(aid)
	k.m.pmu.Lock()
	k.m.restErr = errors.New("the container will not stop")
	k.m.pmu.Unlock()
	b.r.Close()
	eventually(t, "the hold to be released", func() bool { return k.held() == 1 })
	if list := mustOK(t, k.session(), toolDerived, `{"of":"`+aid+`"}`); !strings.Contains(list, bid) || !strings.Contains(list, `"working"`) {
		t.Errorf("derived: %s", list)
	}
	if err := closeWithin(t, k.srv); err == nil || !strings.Contains(err.Error(), "the place "+bid+" was not put to rest: the container will not stop") {
		t.Errorf("close: %v", err)
	}
}

func TestADerivedPlaceWhoseReturnFailedRestsAtItsSessionsEnd(t *testing.T) {
	k := newPlacesKit(t, nil)
	_, aid := k.place()
	b, bid := k.derive(aid)
	k.m.pmu.Lock()
	k.m.kidReturnErr = errors.New("the return failed")
	k.m.pmu.Unlock()
	if text, isErr := b.do(toolReturn, `{}`); !isErr {
		t.Fatalf("return: %q", text)
	}
	b.r.Close()
	eventually(t, "the place to rest", func() bool { return k.state(bid) == workspace.StateResting && k.held() == 1 })
	mustOK(t, k.session(), toolReopen, byID(bid))
}

func TestClosingTheServerRestsADerivedPlace(t *testing.T) {
	k := newPlacesKit(t, nil)
	_, aid := k.place()
	_, bid := k.derive(aid)
	if err := closeWithin(t, k.srv); err != nil {
		t.Fatal(err)
	}
	if _, returned, _ := k.m.recorded(); k.state(bid) != workspace.StateResting || k.held() != 0 || !slices.Equal(returned, []string{aid}) {
		t.Errorf("after the close: %s, %d holds, returned %v", k.state(bid), k.held(), returned)
	}
}

func TestOnlyAPlaceIDIsTakenForOne(t *testing.T) {
	k := newPlacesKit(t, nil)
	a, _ := k.place()
	for _, bad := range []string{"/work/repo", "", "0123456789AB", "0123456789abc"} {
		for tool, args := range map[string]string{
			toolDerive: `{"from":"` + bad + `"}`, toolReopen: byID(bad), toolDrop: byID(bad),
			toolLand: byID(bad), toolDerived: `{"of":"` + bad + `"}`,
		} {
			refused(t, k.session(), tool, args, "", "a place id is 12 lowercase hex digits")
		}
		refused(t, a, toolBring, `{"from":"`+bad+`","as":"x"}`, "", "a place id is 12 lowercase hex digits")
	}
}

func TestAMakerThatDerivesNothingRefusesEachCallNamingIt(t *testing.T) {
	o := testOptions(newFakeMaker(t))
	srv := newBox(t, o)
	c := cli{t: t, r: client(t, srv)}
	const id = "0123456789ab"
	for tool, tc := range map[string]struct{ args, want string }{
		toolDerive:  {`{"from":"` + id + `"}`, "does not support deriving a place"},
		toolReopen:  {byID(id), "does not support reopening a place"},
		toolDrop:    {byID(id), "does not support dropping a place"},
		toolLand:    {byID(id), "does not support landing held work"},
		toolBring:   {`{"from":"` + id + `","as":"x"}`, "does not support bringing held work"},
		toolDerived: {`{"of":"` + id + `"}`, "does not support listing derived places"},
	} {
		refused(t, c, tool, tc.args, ReasonNotServed, tc.want)
	}
	mustOK(t, c, toolMake, `{}`)
}

func TestARecordOfDerivedPlacesAnEarlierVersionKeptIsRemovedUnread(t *testing.T) {
	state := t.TempDir()
	dir := filepath.Join(state, "box-kept")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"0123456789ab.peers.json", "0123456789ab.json"} {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	o := testOptions(newFakeMaker(t))
	o.StateDir, o.PlaceExists = state, func(string) bool { return true }
	newBox(t, o)
	ents, err := os.ReadDir(dir)
	if err != nil || len(ents) != 1 || ents[0].Name() != "0123456789ab.json" {
		t.Errorf("box-kept: %v, %v", ents, err)
	}
}
