package box

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	workspace "github.com/ChristopherDavenport/agentworkspace"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/offer"
	"github.com/ChristopherDavenport/workspace-mcp/tools"
	"github.com/ChristopherDavenport/workspace-mcp/toolset"
)

// placesFake is the fake maker that derives places: it implements Deriver, PeerPlaces, BringerAs
// and HeldLander. A made place's work is the fake maker's one directory, a git repository with a
// commit; a derived place has a copy of its source's, so that a bring can write real refs.
type placesFake struct {
	*fakeMaker
	t *testing.T

	pmu      sync.Mutex
	n        int
	kids     map[string]*fakeKid
	order    []string
	over     map[string]bool // the made places that were returned or abandoned
	oid      string
	rested   []string
	reopened []string
	dropped  []string
	swept    []workspace.Swept       // what Sweep answers
	groups   []*workspace.PlaceGroup // the group each Derive was asked for

	// What Rest, Drop and the Return of a derived place answer, when set.
	restErr, dropErr, kidReturnErr error

	// deriveHook holds a Derive once it has begun, and derivedHook once its place is made;
	// nil lets it run.
	deriveHook, derivedHook *hook
}

type fakeKid struct {
	id, from, dir string
	state         workspace.DerivedState
	reason        string
	held          []workspace.BroughtRepo
}

func newPlacesFake(t *testing.T) *placesFake {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	m := newFakeMaker(t)
	gitIn(t, m.dir, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(m.dir, "README"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, m.dir, "add", ".")
	gitIn(t, m.dir, "commit", "-q", "-m", "init")
	return &placesFake{fakeMaker: m, t: t, kids: map[string]*fakeKid{}, over: map[string]bool{}, oid: gitIn(t, m.dir, "rev-parse", "HEAD")}
}

// gitIn runs git in dir and answers its output.
func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "HOME="+dir, "GIT_CONFIG_NOSYSTEM=1", "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Errorf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// kid is a copy of the derived place id, and false when there is none.
func (m *placesFake) kid(id string) (fakeKid, bool) {
	m.pmu.Lock()
	defer m.pmu.Unlock()
	k := m.kids[id]
	if k == nil {
		return fakeKid{}, false
	}
	return *k, true
}

// ids are the derived places, in the order they were derived.
func (m *placesFake) ids() []string {
	m.pmu.Lock()
	defer m.pmu.Unlock()
	return slices.Clone(m.order)
}

// made is what Derive and Reopen answer of a derived place, with the note checkout's Derive
// puts on it.
func (m *placesFake) made(k *fakeKid) workspace.Made {
	return workspace.Made{ID: k.id, Descriptor: workspace.Descriptor{Root: k.dir}, Place: fakePlace(), Notes: []string{"derived from place " + k.from}}
}

// notDerived is the refusal, as checkout's, of an id that is a made place's and no derived
// place's, or nil when it is neither.
func (m *placesFake) notDerived(id string) error {
	made, _, _ := m.recorded()
	if !slices.Contains(made, id) || m.over[id] {
		return nil
	}
	return fmt.Errorf("fake: place %s is not a derived place", id)
}

func (m *placesFake) Derive(ctx context.Context, from string, req workspace.DeriveRequest) (workspace.Made, error) {
	m.deriveHook.pass()
	defer m.derivedHook.pass()
	m.pmu.Lock()
	defer m.pmu.Unlock()
	m.groups = append(m.groups, req.Group)
	src := m.dir
	if k := m.kids[from]; k != nil {
		src = k.dir
		if k.state != workspace.StateWorking {
			return workspace.Made{}, workspace.ErrNotDerivable
		}
	} else if m.over[from] {
		return workspace.Made{}, workspace.ErrNotDerivable
	}
	dir := m.t.TempDir()
	if err := os.CopyFS(dir, os.DirFS(src)); err != nil {
		return workspace.Made{}, err
	}
	m.n++
	id := fmt.Sprintf("abcdef0123%02x", m.n)
	m.kids[id] = &fakeKid{id: id, from: from, dir: dir, state: workspace.StateWorking}
	m.order = append(m.order, id)
	return m.made(m.kids[id]), nil
}

func (m *placesFake) Rest(_ context.Context, id string) error {
	m.pmu.Lock()
	defer m.pmu.Unlock()
	k := m.kids[id]
	switch {
	case m.restErr != nil:
		return m.restErr
	case k == nil || k.state != workspace.StateWorking:
		return errors.New("fake: not a working derived place")
	}
	k.state = workspace.StateResting
	m.rested = append(m.rested, id)
	return nil
}

func (m *placesFake) Reopen(_ context.Context, id string) (workspace.Made, error) {
	m.pmu.Lock()
	defer m.pmu.Unlock()
	k := m.kids[id]
	switch err := m.notDerived(id); {
	case err != nil:
		return workspace.Made{}, fmt.Errorf("%w: %w", workspace.ErrNotResting, err)
	case k == nil || k.state == workspace.StateGone:
		return workspace.Made{}, workspace.ErrPlaceGone
	case k.state != workspace.StateResting:
		return workspace.Made{}, fmt.Errorf("%w: it is %s", workspace.ErrNotResting, k.state)
	}
	k.state = workspace.StateWorking
	m.reopened = append(m.reopened, id)
	return m.made(k), nil
}

func (m *placesFake) Drop(_ context.Context, id string) (workspace.Dropped, error) {
	m.pmu.Lock()
	defer m.pmu.Unlock()
	k := m.kids[id]
	switch err := m.notDerived(id); {
	case err != nil:
		return workspace.Dropped{}, err
	case m.dropErr != nil:
		return workspace.Dropped{}, m.dropErr
	case k == nil || k.state == workspace.StateGone:
		return workspace.Dropped{}, workspace.ErrPlaceGone
	}
	d := workspace.Dropped{ID: id, State: k.state, Held: k.held}
	k.state, k.reason, k.held = workspace.StateGone, "dropped", nil
	m.dropped = append(m.dropped, id)
	return d, nil
}

func (m *placesFake) Derived(_ context.Context, from string) ([]workspace.DerivedChild, error) {
	m.pmu.Lock()
	defer m.pmu.Unlock()
	var out []workspace.DerivedChild
	for _, id := range m.order {
		if k := m.kids[id]; k.from == from {
			out = append(out, workspace.DerivedChild{ID: id, State: k.state, Reason: k.reason, Held: k.held})
		}
	}
	return out, nil
}

func (m *placesFake) Sweep(context.Context) ([]workspace.Swept, error) {
	m.pmu.Lock()
	defer m.pmu.Unlock()
	return m.swept, nil
}

// Return of a derived place holds its heads.
func (m *placesFake) Return(ctx context.Context, id string) (workspace.Returned, error) {
	m.pmu.Lock()
	if k := m.kids[id]; k != nil {
		defer m.pmu.Unlock()
		if m.kidReturnErr != nil {
			return workspace.Returned{}, m.kidReturnErr
		}
		k.state = workspace.StateHeld
		k.held = []workspace.BroughtRepo{{Path: ".", Refs: []workspace.BroughtRef{{Name: "refs/returned/heads/work", OID: m.oid}}}}
		return workspace.Returned{Repos: []workspace.ReturnedRepo{{Path: ".", Head: m.oid, Held: true}}}, nil
	}
	m.over[id] = true
	m.pmu.Unlock()
	return m.fakeMaker.Return(ctx, id)
}

func (m *placesFake) Abandon(ctx context.Context, id string) (workspace.Returned, error) {
	m.pmu.Lock()
	if k := m.kids[id]; k != nil {
		defer m.pmu.Unlock()
		k.state, k.reason = workspace.StateGone, "abandoned"
		return workspace.Returned{}, nil
	}
	m.over[id] = true
	m.pmu.Unlock()
	return m.fakeMaker.Abandon(ctx, id)
}

// end ends the held place id for what was done with its work, or says it cannot.
func (m *placesFake) end(id, reason string) error {
	m.pmu.Lock()
	defer m.pmu.Unlock()
	k := m.kids[id]
	switch err := m.notDerived(id); {
	case err != nil:
		return err
	case k == nil || k.state == workspace.StateGone:
		return workspace.ErrPlaceGone
	case k.state != workspace.StateHeld:
		return fmt.Errorf("fake: the place is %s, not held", k.state)
	}
	k.state, k.reason, k.held = workspace.StateGone, reason, nil
	return nil
}

func (m *placesFake) BringAs(_ context.Context, into, from, as string) (workspace.Brought, error) {
	dir := m.dir
	if k, ok := m.kid(into); ok {
		dir = k.dir
	}
	if err := m.end(from, "brought"); err != nil {
		return workspace.Brought{}, err
	}
	ref := "refs/heads/brought/" + as + "/work"
	gitIn(m.t, dir, "update-ref", ref, m.oid)
	return workspace.Brought{Repos: []workspace.BroughtRepo{{Path: ".", Refs: []workspace.BroughtRef{{Name: ref, OID: m.oid}}}}}, nil
}

func (m *placesFake) LandHeld(_ context.Context, id string) (workspace.Returned, error) {
	if err := m.end(id, "landed"); err != nil {
		return workspace.Returned{}, err
	}
	branch := "workspace/" + id + "/derived"
	gitIn(m.t, m.dir, "update-ref", "refs/heads/"+branch, m.oid)
	return workspace.Returned{Repos: []workspace.ReturnedRepo{{Path: ".", Branch: branch, Head: m.oid}}}, nil
}

// dial is the fake maker's, but a derived place's offering serves that place's directory.
func (m *placesFake) dial(ctx context.Context, argv []string) (sdk.Transport, error) {
	k, ok := m.kid(argv[len(argv)-1])
	if !ok {
		return m.fakeMaker.dial(ctx, argv)
	}
	ws, err := workspace.NewLocal(k.dir, tools.DefaultEnv(nil))
	if err != nil {
		return nil, err
	}
	m.t.Cleanup(func() { ws.Close() })
	inner, err := offer.NewServer(offer.ServeOptions{Name: "place", Version: "test", Processes: true},
		toolset.Env{Workspace: ws, Files: tools.NewFiles(ws)}, toolset.Standard())
	if err != nil {
		return nil, err
	}
	m.t.Cleanup(func() { inner.Close() })
	st, ct := sdk.NewInMemoryTransports()
	if _, err := inner.Connect(context.Background(), st, nil); err != nil {
		return nil, err
	}
	return ct, nil
}
