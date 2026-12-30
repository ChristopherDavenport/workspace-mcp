package connect

import (
	"errors"
	"io/fs"
	"testing"

	workspace "github.com/ChristopherDavenport/agentworkspace"
)

// A connection's workspace is the executor's: its root and files, and where
// its commands run. Nothing can be written through it, and closing it leaves
// the connection open.
func TestAConnectionsWorkspace(t *testing.T) {
	r, _ := newServer(t).remote(t)
	ws := r.Workspace()
	if ws.Descriptor() != r.Descriptor() || ws.Root() == "" {
		t.Errorf("descriptor %+v, root %q; want the executor's %+v", ws.Descriptor(), ws.Root(), r.Descriptor())
	}
	for _, err := range []error{ws.WriteFile(t.Context(), "f", nil, 0o600), ws.Remove(t.Context(), "f")} {
		if !errors.Is(err, ErrReadOnly) || !errors.Is(err, errors.ErrUnsupported) {
			t.Errorf("a write gave %v, want ErrReadOnly", err)
		}
	}
	if err := ws.Close(); err != nil {
		t.Fatal(err)
	}
	out, err := ws.Exec(t.Context(), workspace.Command{Args: []string{"sh", "-c", "pwd; echo here > made"}})
	if err != nil || string(out.Stdout) != ws.Root()+"\n" {
		t.Fatalf("exec gave %+v, %v; want it run in %s", out, err, ws.Root())
	}
	if b, err := fs.ReadFile(ws.FS(), "made"); err != nil || string(b) != "here\n" {
		t.Errorf("read %q, %v, want what the command wrote", b, err)
	}
}
