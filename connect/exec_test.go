package connect

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	workspace "github.com/ChristopherDavenport/agentworkspace"

	"github.com/ChristopherDavenport/workspace-mcp/offer"
	"github.com/ChristopherDavenport/workspace-mcp/tools"
	"github.com/ChristopherDavenport/workspace-mcp/toolset"
)

// An Exec runs a command where the executor's workspace is, as the
// workspace's own Exec does: at the directory it names (relative to the
// root), with the environment it gives, and with its own output and
// status. The harness's git commands run this way behind an executor.
func TestAnExecRunsWhereTheWorkspaceIs(t *testing.T) {
	s := newServer(t)
	r, _ := s.remote(t)
	if err := os.Mkdir(filepath.Join(s.dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name   string
		cmd    workspace.Command
		stdout string
		status int
	}{
		{"the root", workspace.Command{Args: []string{"sh", "-c", "pwd"}}, s.ws.Root() + "\n", 0},
		{"a directory the command names", workspace.Command{Args: []string{"sh", "-c", "pwd"}, Dir: "sub"}, filepath.Join(s.ws.Root(), "sub") + "\n", 0},
		{"the environment it gives", workspace.Command{Args: []string{"sh", "-c", "echo $DAX_TEST"}, Env: []string{"DAX_TEST=here"}}, "here\n", 0},
		{"its own status and output", workspace.Command{Args: []string{"sh", "-c", "echo out; exit 3"}}, "out\n", 3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, err := r.Exec(context.Background(), tc.cmd)
			if err != nil {
				t.Fatal(err)
			}
			if string(out.Stdout) != tc.stdout || out.ExitCode != tc.status {
				t.Errorf("stdout %q, status %d; want %q, status %d", out.Stdout, out.ExitCode, tc.stdout, tc.status)
			}
		})
	}
}

// An executor whose workspace cannot start a process answers no process
// method, so its Exec is refused as unsupported, with what to do, and
// nothing is run anywhere: the harness's git reads then stay off.
func TestAnExecWithoutStartIsRefused(t *testing.T) {
	dir := t.TempDir()
	ws, err := workspace.NewLocal(dir, tools.DefaultEnv(nil))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ws.Close() })
	srv, err := offer.NewServer(offer.ServeOptions{Name: "workspace-mcp", Version: "old", Processes: true},
		toolset.Env{Workspace: notStarter{ws}, Files: tools.NewFiles(ws)}, toolset.Standard())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	r, ss, err := connectTo(srv)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close(); ss.Close() })
	sentinel := filepath.Join(dir, "ran")
	cases := []struct {
		name string
		cmd  workspace.Command
	}{
		{"a command", workspace.Command{Args: []string{"touch", sentinel}}},
		{"a command with an environment", workspace.Command{Args: []string{"touch", sentinel}, Env: []string{"DAX_TEST=here"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := r.Exec(context.Background(), tc.cmd)
			if !errors.Is(err, errors.ErrUnsupported) || !strings.Contains(err.Error(), "update the server where it runs") {
				t.Errorf("exec: %v", err)
			}
			if _, err := os.Stat(sentinel); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the command ran: %v", err)
			}
		})
	}
}
