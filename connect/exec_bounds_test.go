package connect

import (
	"context"
	"errors"
	"fmt"
	"io"
	"testing"
	"time"

	workspace "github.com/ChristopherDavenport/agentworkspace"

	"github.com/ChristopherDavenport/workspace-mcp/offer"
	"github.com/ChristopherDavenport/workspace-mcp/tools"
	"github.com/ChristopherDavenport/workspace-mcp/toolset"
)

// hungWait is a workspace whose processes' waits do not answer until
// release is closed: an executor that never answers the wait an Exec
// makes of its process.
type hungWait struct {
	workspace.Workspace
	release chan struct{}
}

func (h hungWait) Start(ctx context.Context, cmd workspace.Command) (workspace.Process, error) {
	p, err := workspace.Start(ctx, h.Workspace, cmd)
	if err != nil {
		return nil, err
	}
	return hungProcess{p, h.release}, nil
}

// hungProcess is a process whose Wait is held until release is closed.
type hungProcess struct {
	workspace.Process
	release chan struct{}
}

func (p hungProcess) Wait() (int, error) {
	<-p.release
	return p.Process.Wait()
}

// An Exec whose context ends while the executor never answers the wait
// of its process returns after execGrace, with the wait's error, rather
// than holding the caller for as long as the executor hangs. With or
// without a Stream.
func TestAnExecEndsWhenTheExecutorNeverAnswersTheWait(t *testing.T) {
	ws, err := workspace.NewLocal(t.TempDir(), tools.DefaultEnv(nil))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ws.Close() })
	release := make(chan struct{})
	srv, err := offer.NewServer(offer.ServeOptions{Name: "workspace-mcp", Version: "hung", Processes: true},
		toolset.Env{Workspace: hungWait{ws, release}, Files: tools.NewFiles(ws)}, toolset.Standard())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	r, ss, err := connectTo(srv)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close(); ss.Close() })
	// Registered last, so it runs first: the held waits end before the
	// server and the connection close.
	t.Cleanup(func() { close(release) })
	cases := []struct {
		name string
		cmd  workspace.Command
	}{
		{"without a stream", workspace.Command{Args: []string{"sleep", "60"}}},
		{"with a stream", workspace.Command{Args: []string{"sleep", "60"}, Stream: io.Discard}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			time.AfterFunc(200*time.Millisecond, cancel)
			defer cancel()
			start := time.Now()
			_, err := r.Exec(ctx, tc.cmd)
			took := time.Since(start)
			if !errors.Is(err, errExecUnanswered) {
				t.Errorf("exec: %v; want the unanswered wait", err)
			}
			if took > execGrace+10*time.Second {
				t.Errorf("exec took %s: its wait was not bounded by %s after the context ended", took, execGrace)
			}
		})
	}
}

// An Exec without a Stream keeps its output to execOutputLimit, standard
// output and standard error together: past it the command runs on, its
// status is kept, and the Exec returns what it kept beside ErrCutShort.
// Under it the output is whole and no error is given.
func TestAnExecWithoutAStreamKeepsItsOutputToTheLimit(t *testing.T) {
	s := newServer(t)
	r, _ := s.remote(t)
	cases := []struct {
		name   string
		cmd    string
		status int
		// over is set when the output is past the limit: what is kept is
		// the limit, and onStdout says all of it is standard output.
		over, onStdout bool
		stdout, stderr string
	}{
		{name: "under the limit", cmd: "echo out; echo err >&2", stdout: "out\n", stderr: "err\n"},
		{name: "over it on standard output", cmd: fmt.Sprintf("head -c %d /dev/zero; exit 4", execOutputLimit+4096), status: 4, over: true, onStdout: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, err := r.Exec(context.Background(), workspace.Command{Args: []string{"sh", "-c", tc.cmd}})
			switch {
			case tc.over && !errors.Is(err, workspace.ErrCutShort):
				if out != nil {
					t.Fatalf("exec: %v; want ErrCutShort (kept %d and %d bytes)", err, len(out.Stdout), len(out.Stderr))
				}
				t.Fatalf("exec: %v; want ErrCutShort", err)
			case !tc.over && err != nil:
				t.Fatalf("exec: %v", err)
			case out == nil:
				t.Fatal("no output")
			}
			if out.ExitCode != tc.status {
				t.Errorf("status %d, want %d", out.ExitCode, tc.status)
			}
			if !tc.over {
				if string(out.Stdout) != tc.stdout || string(out.Stderr) != tc.stderr {
					t.Errorf("stdout %q, stderr %q; want %q, %q", out.Stdout, out.Stderr, tc.stdout, tc.stderr)
				}
				return
			}
			if n := len(out.Stdout) + len(out.Stderr); n != execOutputLimit {
				t.Errorf("kept %d bytes; want the limit, %d", n, execOutputLimit)
			}
			if tc.onStdout && len(out.Stderr) != 0 {
				t.Errorf("kept %d bytes of standard error; want none", len(out.Stderr))
			}
		})
	}
}
