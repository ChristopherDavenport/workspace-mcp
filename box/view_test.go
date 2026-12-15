package box

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	workspace "github.com/ChristopherDavenport/agentworkspace"

	"github.com/ChristopherDavenport/workspace-mcp/connect"
	"github.com/ChristopherDavenport/workspace-mcp/offer"
	"github.com/ChristopherDavenport/workspace-mcp/tools"
	"github.com/ChristopherDavenport/workspace-mcp/toolset"
)

// innerPlace is a place's offering in process, as placeOffering is, but
// serving the process methods too: its files are the returned directory's.
func innerPlace(t *testing.T) (string, *connect.Remote) {
	t.Helper()
	dir, ws := localDir(t)
	srv, err := offer.NewServer(offer.ServeOptions{Name: "place", Version: "test", Processes: true},
		toolset.Env{Workspace: ws, Files: tools.NewFiles(ws)}, toolset.Standard())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	return dir, connectIn(t, srv)
}

// viewServer is the box's session as part 2b builds it: the relay of the
// standard set over a lazy executor, and the lazy view as the workspace,
// served in memory with the process methods, and connected to. It returns the
// session's place, which attaches both halves, and the client.
//
// The descriptor is a placeholder. offer reads it once, when the server is
// built, and a session's offering is built at its initialize, before make, so
// the view has no root to offer then; connect refuses an offering that names
// no workspace. How a box names its workspace before make is part 3's.
func viewServer(t *testing.T) (*place, *connect.Remote) {
	t.Helper()
	rel, err := newRelay([]toolset.Builder{toolset.Standard()}, tools.DefaultMaxRead)
	if err != nil {
		t.Fatal(err)
	}
	l, v := rel.lazy(), newView()
	srv, err := offer.NewServer(offer.ServeOptions{
		Name: "box", Version: "test", Processes: true,
		Descriptor: workspace.Descriptor{Kind: workspace.KindContainer, Root: "/placeholder"},
	}, toolset.Env{Workspace: v}, rel.builders(l)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	return newPlace(l, v), connectIn(t, srv)
}

// The client's errors name no more than the server's refusal: mcpworkspace
// sends a refusal's kind, not its text, unless WithErrorText is set. So the
// client is only checked for refusing, and the view for errNoPlace itself.
func TestTheViewBeforeAttachFailsWithNoPlace(t *testing.T) {
	p, client := viewServer(t)
	if _, err := fs.ReadFile(client.FS(), "notes.txt"); err == nil {
		t.Error("reading a file through the client succeeded before attach")
	}
	if _, err := client.Exec(bounded(t), workspace.Command{Args: []string{"true"}}); err == nil {
		t.Error("exec through the client succeeded before attach")
	}
	if _, err := fs.ReadFile(p.v.FS(), "notes.txt"); !errors.Is(err, errNoPlace) {
		t.Errorf("reading a file gave %v; want errNoPlace", err)
	}
	if _, err := p.v.Exec(bounded(t), workspace.Command{Args: []string{"true"}}); !errors.Is(err, errNoPlace) {
		t.Errorf("exec gave %v; want errNoPlace", err)
	}
}

func TestTheViewReadsThePlacesFiles(t *testing.T) {
	innerDir, inner := innerPlace(t)
	p, client := viewServer(t)
	if err := os.WriteFile(filepath.Join(innerDir, "notes.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := p.attach(inner); err != nil {
		t.Fatal(err)
	}
	got, err := fs.ReadFile(client.FS(), "notes.txt")
	if err != nil || string(got) != "hello" {
		t.Errorf("the place's file through the client = %q, %v; want hello", got, err)
	}
	if want := inner.Descriptor().Root; p.v.Root() != want {
		t.Errorf("root %q, want the place's %q", p.v.Root(), want)
	}
}

func TestAProcessStartedThroughTheBoxRunsInThePlace(t *testing.T) {
	innerDir, inner := innerPlace(t)
	p, client := viewServer(t)
	if err := p.attach(inner); err != nil {
		t.Fatal(err)
	}
	out, err := client.Exec(bounded(t), workspace.Command{Args: []string{"sh", "-c", "pwd > started.txt"}})
	if err != nil || out.ExitCode != 0 {
		t.Fatalf("exec: %+v, %v", out, err)
	}
	got, err := os.ReadFile(filepath.Join(innerDir, "started.txt"))
	if err != nil {
		t.Fatalf("the place has no started.txt: %v", err)
	}
	if base := filepath.Base(innerDir); !strings.HasSuffix(strings.TrimSpace(string(got)), base) {
		t.Errorf("started in %q, want the place's directory %q", got, innerDir)
	}
}

func TestTheViewRefusesWrites(t *testing.T) {
	innerDir, inner := innerPlace(t)
	p, _ := viewServer(t)
	if err := p.v.WriteFile(bounded(t), "notes.txt", []byte("hello"), 0o644); !errors.Is(err, errNoPlace) {
		t.Errorf("write before attach gave %v; want errNoPlace", err)
	}
	if err := p.attach(inner); err != nil {
		t.Fatal(err)
	}
	if err := p.v.WriteFile(bounded(t), "notes.txt", []byte("hello"), 0o644); !errors.Is(err, errViewOnly) {
		t.Errorf("write after attach gave %v; want the view's refusal", err)
	}
	if err := p.v.Remove(bounded(t), "notes.txt"); !errors.Is(err, errViewOnly) {
		t.Errorf("remove after attach gave %v; want the view's refusal", err)
	}
	if _, err := os.Stat(filepath.Join(innerDir, "notes.txt")); !os.IsNotExist(err) {
		t.Errorf("the place has the file a refused write named: %v", err)
	}
}

func TestTheViewFailsAgainAfterDetach(t *testing.T) {
	_, inner := innerPlace(t)
	p, client := viewServer(t)
	if err := p.attach(inner); err != nil {
		t.Fatal(err)
	}
	if _, err := fs.Stat(client.FS(), "."); err != nil {
		t.Fatalf("stat while attached: %v", err)
	}
	p.detach()
	if _, err := fs.Stat(client.FS(), "."); err == nil {
		t.Error("stat through the client succeeded after detach")
	}
	if _, err := fs.Stat(p.v.FS(), "."); !errors.Is(err, errNoPlace) {
		t.Errorf("stat after detach gave %v; want errNoPlace", err)
	}
	if p.v.Root() != "" || p.v.Descriptor() != (workspace.Descriptor{}) {
		t.Errorf("root %q and descriptor %+v after detach; want none", p.v.Root(), p.v.Descriptor())
	}
	if err := p.attach(inner); err == nil {
		t.Error("an attach after detach was accepted: a session makes one place")
	}
}
