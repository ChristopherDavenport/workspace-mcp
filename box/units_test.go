package box

import (
	"bufio"
	"context"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	workspace "github.com/ChristopherDavenport/agentworkspace"

	"github.com/ChristopherDavenport/workspace-mcp/tools"
)

// fakeUnits are units that are programs of this machine, cat for each, offered
// as a unit's set offers them, and recording the processes it started.
type fakeUnits struct {
	*workspace.Offering

	mu      sync.Mutex
	started []workspace.Process
}

const fakeDigest = "sha256:feed"

func newFakeUnits(t *testing.T) *fakeUnits {
	t.Helper()
	ws, err := workspace.NewLocal(t.TempDir(), tools.DefaultEnv(nil))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ws.Close() })
	offering, err := workspace.Offer(ws, []workspace.OfferedServer{{
		Server:  workspace.Server{Name: "echo", Description: "says it back"},
		Command: workspace.Command{Args: []string{"cat"}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	return &fakeUnits{Offering: offering}
}

func (u *fakeUnits) StartServer(ctx context.Context, name string, stderr io.Writer) (workspace.Process, error) {
	p, err := u.Offering.StartServer(ctx, name, stderr)
	if err == nil {
		u.mu.Lock()
		u.started = append(u.started, p)
		u.mu.Unlock()
	}
	return p, err
}

func (u *fakeUnits) processes() []workspace.Process {
	u.mu.Lock()
	defer u.mu.Unlock()
	return slices.Clone(u.started)
}

func (u *fakeUnits) Place(name string) (workspace.Place, bool) {
	if name != "echo" {
		return workspace.Place{}, false
	}
	return fakePlace(), true
}

func (u *fakeUnits) Digest() string { return fakeDigest }

// echo writes a line to p and reads it back.
func echo(t *testing.T, p workspace.Process, line string) {
	t.Helper()
	if _, err := io.WriteString(p.Stdin(), line+"\n"); err != nil {
		t.Fatal(err)
	}
	got, err := bufio.NewReader(p.Stdout()).ReadString('\n')
	if err != nil || got != line+"\n" {
		t.Fatalf("the unit answered %q, %v; want %q", got, err, line)
	}
}

func TestUnitsAreServedBeforeAndAfterMake(t *testing.T) {
	m := newFakeMaker(t)
	units := newFakeUnits(t)
	o := testOptions(m)
	o.Units = units
	srv := newBox(t, o)
	r := client(t, srv)
	ctx := bounded(t)

	list, err := r.Servers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := []workspace.Server{{Name: "echo", Description: "says it back"}}
	if !slices.Equal(list, want) {
		t.Errorf("Servers before make = %+v, want %+v", list, want)
	}
	if got := r.ServersDigest(); got != fakeDigest {
		t.Errorf("the offering's servers digest %q, want %q", got, fakeDigest)
	}
	st, err := r.ServerPlace(ctx, "echo")
	if err != nil || st == nil || st.Network == nil || st.Network.Mode != workspace.NetworkNone {
		t.Errorf("the unit's statement = %+v, %v", st, err)
	}

	// Before a make a process has no place to start in, and a unit starts. The
	// refusal says no more than that the workspace refused it; after the make
	// the same start works.
	if _, err := r.Start(ctx, workspace.Command{Args: []string{"true"}}); err == nil {
		t.Error("process.start before make started a process")
	}
	p, err := r.StartServer(ctx, "echo", nil)
	if err != nil {
		t.Fatalf("servers.start before make: %v", err)
	}
	echo(t, p, "before")
	if err := p.Close(); err != nil {
		t.Error(err)
	}

	if _, err := mk(t, r, `{}`); err != nil {
		t.Fatalf("make: %v", err)
	}
	out, err := r.Exec(ctx, workspace.Command{Args: []string{"sh", "-c", "pwd"}})
	if err != nil {
		t.Fatalf("process.start after make: %v", err)
	}
	if got := strings.TrimSpace(string(out.Stdout)); got != m.dir {
		t.Errorf("process.start after make ran in %q, want the place %q", got, m.dir)
	}
	q, err := r.StartServer(ctx, "echo", nil)
	if err != nil {
		t.Fatalf("servers.start after make: %v", err)
	}
	echo(t, q, "after")

	// The session's end ends the unit's processes it started.
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	started := units.processes()
	if len(started) != 2 {
		t.Fatalf("%d processes started, want 2", len(started))
	}
	for _, p := range started {
		done := make(chan struct{})
		go func() {
			p.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			t.Fatal("a unit's process outlived its session")
		}
	}
}

func TestWithoutUnitsNoServersAreOffered(t *testing.T) {
	srv := newBox(t, testOptions(newFakeMaker(t)))
	r := client(t, srv)
	ctx := bounded(t)
	if list, err := r.Servers(ctx); err != nil || len(list) != 0 {
		t.Errorf("Servers = %+v, %v; want none", list, err)
	}
	if got := r.ServersDigest(); got != "" {
		t.Errorf("a servers digest with no units: %q", got)
	}
	if _, err := r.StartServer(ctx, "echo", nil); err == nil {
		t.Error("a server started with no units")
	}
}
