package box

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	workspace "github.com/ChristopherDavenport/agentworkspace"
)

// peerFake is a fake maker that keeps peers' places: it implements Deriver,
// PeerPlaces and Bringer over the fake maker's one directory, which is a git
// repository with a commit, so that a bring can write real refs.
type peerFake struct {
	*fakeMaker

	pmu      sync.Mutex
	n        int
	kids     map[string]*fakeKid
	order    []string
	ended    map[string]string // the parents that ended, and how
	maxKids  int
	dropped  []string
	oid      string
	rested   []string
	restErr  error // Rest fails with it, when set
	dropErr  error // Drop fails with it, when set
	listErr  error // Derived fails with it, when set
	reopened []string
	swept    []workspace.Swept // what Sweep answers

	// returnGate and returnEntered hold a child's Return once it has begun, to force an
	// interleaving: the Return sends on returnEntered, then waits for returnGate.
	returnGate, returnEntered chan struct{}
	// extraNote is added to the notes of a parent's end, as a maker says what it did.
	extraNote string
	// freed says the maker freed the held work of brought children, so a repeated bring
	// cannot write a lost ref again.
	freed bool
	// failBring makes BringAs fail with a message that names the place.
	failBring bool
	// brought records what a bring wrote, by child: the name it was written as, and the refs.
	brought map[string]fakeBrought
}

type fakeBrought struct {
	into, as string
	refs     []workspace.BroughtRef
}

type fakeKid struct {
	id, parent string
	state      workspace.DerivedState
	reason     string
	held       []workspace.BroughtRepo
}

func newPeerFake(t *testing.T) *peerFake {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	m := newFakeMaker(t)
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = m.dir
		cmd.Env = append(os.Environ(), "HOME="+m.dir, "GIT_CONFIG_NOSYSTEM=1", "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(m.dir, "README"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", ".")
	git("commit", "-q", "-m", "init")
	return &peerFake{fakeMaker: m, kids: map[string]*fakeKid{}, ended: map[string]string{}, maxKids: 8, oid: git("rev-parse", "HEAD")}
}

func (m *peerFake) kid(id string) *fakeKid {
	m.pmu.Lock()
	defer m.pmu.Unlock()
	return m.kids[id]
}

// parentEnded is the error of a call on a place whose parent ended, or nil.
func (m *peerFake) parentEnded(k *fakeKid) error {
	if kind, ok := m.ended[k.parent]; ok {
		return &workspace.ParentEndedError{Parent: k.parent, Kind: kind}
	}
	return nil
}

func (m *peerFake) Derive(_ context.Context, from string, _ workspace.DeriveRequest) (workspace.Made, error) {
	m.pmu.Lock()
	defer m.pmu.Unlock()
	if _, ok := m.kids[from]; ok {
		return workspace.Made{}, fmt.Errorf("%w: %w", workspace.ErrNotDerivable, workspace.ErrDerivedDerives)
	}
	live := 0
	for _, k := range m.kids {
		if k.state == workspace.StateWorking || k.state == workspace.StateResting {
			live++
		}
	}
	if live >= m.maxKids {
		return workspace.Made{}, workspace.ErrTooManyPlaces
	}
	m.n++
	id := fmt.Sprintf("abcdef0123%02x", m.n)
	m.kids[id] = &fakeKid{id: id, parent: from, state: workspace.StateWorking}
	m.order = append(m.order, id)
	return workspace.Made{ID: id, Workdir: "", Descriptor: workspace.Descriptor{Root: m.dir}, Place: fakePlace()}, nil
}

func (m *peerFake) Rest(_ context.Context, id string) error {
	m.pmu.Lock()
	defer m.pmu.Unlock()
	k := m.kids[id]
	if k == nil {
		return workspace.ErrPlaceGone
	}
	if m.restErr != nil {
		return m.restErr
	}
	if err := m.parentEnded(k); err != nil {
		return err
	}
	if k.state == workspace.StateWorking {
		k.state = workspace.StateResting
		m.rested = append(m.rested, id)
	}
	return nil
}

func (m *peerFake) Reopen(_ context.Context, id string) (workspace.Made, error) {
	m.pmu.Lock()
	defer m.pmu.Unlock()
	k := m.kids[id]
	if k == nil {
		return workspace.Made{}, workspace.ErrPlaceGone
	}
	if err := m.parentEnded(k); err != nil {
		return workspace.Made{}, err
	}
	if k.state != workspace.StateResting {
		return workspace.Made{}, fmt.Errorf("%w: %s", workspace.ErrNotResting, k.state)
	}
	k.state = workspace.StateWorking
	m.reopened = append(m.reopened, id)
	return workspace.Made{ID: id, Descriptor: workspace.Descriptor{Root: m.dir}, Place: fakePlace()}, nil
}

func (m *peerFake) Drop(_ context.Context, id string) (workspace.Dropped, error) {
	m.pmu.Lock()
	defer m.pmu.Unlock()
	k := m.kids[id]
	if k == nil || k.state == workspace.StateGone {
		return workspace.Dropped{}, workspace.ErrPlaceGone
	}
	if m.dropErr != nil {
		return workspace.Dropped{}, m.dropErr
	}
	d := workspace.Dropped{ID: id, State: k.state, Held: k.held}
	k.state, k.reason, k.held = workspace.StateGone, "dropped", nil
	m.dropped = append(m.dropped, id)
	return d, nil
}

func (m *peerFake) Derived(_ context.Context, parent string) ([]workspace.DerivedChild, error) {
	m.pmu.Lock()
	defer m.pmu.Unlock()
	if m.listErr != nil {
		return nil, m.listErr
	}
	var out []workspace.DerivedChild
	for _, id := range m.order {
		if k := m.kids[id]; k.parent == parent {
			out = append(out, workspace.DerivedChild{ID: id, State: k.state, Reason: k.reason, Held: k.held, Refetchable: k.state == workspace.StateBrought && !m.freed})
		}
	}
	return out, nil
}

func (m *peerFake) Sweep(context.Context) ([]workspace.Swept, error) {
	m.pmu.Lock()
	defer m.pmu.Unlock()
	return m.swept, nil
}

// Return of a child holds its heads; of a parent, ends its children.
func (m *peerFake) Return(ctx context.Context, id string) (workspace.Returned, error) {
	if k := m.kid(id); k != nil {
		if m.returnEntered != nil {
			m.returnEntered <- struct{}{}
			<-m.returnGate
		}
		m.pmu.Lock()
		if err := m.parentEnded(k); err != nil {
			m.pmu.Unlock()
			return workspace.Returned{}, err
		}
		k.state = workspace.StateHeld
		k.held = []workspace.BroughtRepo{{Path: ".", Refs: []workspace.BroughtRef{{Name: "refs/returned/heads/work", OID: m.oid}}}}
		m.pmu.Unlock()
		return workspace.Returned{Repos: []workspace.ReturnedRepo{{Path: ".", Head: m.oid, Held: true}}}, nil
	}
	ret, err := m.fakeMaker.Return(ctx, id)
	m.endChildren(id, "returned", &ret)
	if m.extraNote != "" {
		ret.Notes = append(ret.Notes, m.extraNote)
	}
	return ret, err
}

func (m *peerFake) Abandon(ctx context.Context, id string) (workspace.Returned, error) {
	if k := m.kid(id); k != nil {
		m.pmu.Lock()
		k.state, k.reason, k.held = workspace.StateGone, "abandoned", nil
		m.pmu.Unlock()
		return workspace.Returned{}, nil
	}
	ret, err := m.fakeMaker.Abandon(ctx, id)
	m.endChildren(id, "abandoned", &ret)
	return ret, err
}

func (m *peerFake) endChildren(parent, kind string, ret *workspace.Returned) {
	m.pmu.Lock()
	defer m.pmu.Unlock()
	m.ended[parent] = kind
	for _, id := range m.order {
		k := m.kids[id]
		if k.parent != parent || k.state == workspace.StateGone {
			continue
		}
		d := workspace.DerivedChild{ID: id, State: workspace.StateGone, Reason: "parent " + kind, Held: k.held}
		// The maker names the child's place in its notes too.
		ret.Notes = append(ret.Notes, fmt.Sprintf("checkout: the derived place %s was ended with its parent", id))
		k.state, k.reason, k.held = workspace.StateGone, "parent "+kind, nil
		ret.Derived = append(ret.Derived, d)
	}
}

// BringAs writes the child's held heads in the repository under the name the caller gives,
// as the maker does: the first time it writes them, and a repeated one answers from the
// record and names the refs that are gone.
func (m *peerFake) BringAs(_ context.Context, into, from, as string) (workspace.Brought, error) {
	if m.failBring {
		return workspace.Brought{}, fmt.Errorf("checkout: bundle the work held for place %s: exit status 128", from)
	}
	m.pmu.Lock()
	k := m.kids[from]
	if k == nil || (k.state != workspace.StateHeld && k.state != workspace.StateBrought) {
		m.pmu.Unlock()
		return workspace.Brought{}, fmt.Errorf("checkout: place %s is not a returned derived place", from)
	}
	k.state = workspace.StateBrought
	if m.brought == nil {
		m.brought = map[string]fakeBrought{}
	}
	if rec, ok := m.brought[from]; ok {
		m.pmu.Unlock()
		if rec.as != as || rec.into != into {
			return workspace.Brought{}, fmt.Errorf("checkout: place %s was brought as another name", "<derived place>")
		}
		out := workspace.Brought{Repos: []workspace.BroughtRepo{{Path: ".", Refs: rec.refs}}}
		for _, r := range rec.refs {
			check := exec.Command("git", "rev-parse", "--verify", "-q", r.Name)
			check.Dir = m.dir
			if got, err := check.Output(); err != nil || strings.TrimSpace(string(got)) != r.OID {
				if m.freed {
					out.Missing = append(out.Missing, ".: "+r.Name)
					continue
				}
				write := exec.Command("git", "update-ref", r.Name, r.OID)
				write.Dir = m.dir
				_ = write.Run()
				out.Rewritten = append(out.Rewritten, ".: "+r.Name)
			}
		}
		return out, nil
	}
	ref := "refs/remotes/derived/" + as + "/work"
	m.brought[from] = fakeBrought{into: into, as: as, refs: []workspace.BroughtRef{{Name: ref, OID: m.oid}}}
	m.pmu.Unlock()
	cmd := exec.Command("git", "update-ref", ref, m.oid)
	cmd.Dir = m.dir
	if out, err := cmd.CombinedOutput(); err != nil {
		return workspace.Brought{}, fmt.Errorf("git update-ref: %v: %s", err, out)
	}
	return workspace.Brought{Repos: []workspace.BroughtRepo{{Path: ".", Refs: []workspace.BroughtRef{{Name: ref, OID: m.oid}}}}}, nil
}

// kids' ids, for a test that looks for them in results.
func (m *peerFake) ids() []string {
	m.pmu.Lock()
	defer m.pmu.Unlock()
	return slices.Clone(m.order)
}

func (m *peerFake) refs(t *testing.T) string {
	t.Helper()
	cmd := exec.Command("git", "for-each-ref", "--format=%(refname) %(objectname)")
	cmd.Dir = m.dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git for-each-ref: %v\n%s", err, out)
	}
	return string(out)
}
