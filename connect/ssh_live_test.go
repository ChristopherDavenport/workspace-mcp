//go:build ssh

package connect

// The live test of the ssh dialer, against a real sshd:
//
//	WORKSPACE_MCP_SSH_TARGET=ssh://alias/~/dir go test -tags ssh -run TestSSHLive -v ./connect
//
// The URL names a directory on a machine of this one's platform, reached
// with no prompt; CI runs one on itself (.github/workflows/ci.yml). The test
// writes and removes a file there, and removes the copy of itself it
// provisions.

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	workspace "github.com/ChristopherDavenport/agentworkspace"
)

func TestSSHLive(t *testing.T) {
	url := os.Getenv("WORKSPACE_MCP_SSH_TARGET")
	if url == "" {
		t.Skip("WORKSPACE_MCP_SSH_TARGET is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	to := target(t, url)
	// This test binary is the program (main_test.go), named apart from a
	// released workspace-mcp in the remote's cache.
	p := selfProvision(t)
	p.Name, p.Version = "workspace-mcp-test", develVersion
	local, err := p.open()
	must(t, err)
	defer local.f.Close()

	var logs []string
	dial := SSH(to, p, SSHOptions{Log: func(line string) { t.Log(line); logs = append(logs, line) }})
	// The harness's own ssh, for what is left on the remote.
	d := &sshDialer{t: to}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if _, stderr, err := d.run(ctx, `rm -f "$HOME`+cacheDir+`/`+p.remoteName(local.sum)+`"`, nil); err != nil {
			t.Errorf("removing the copy: %v: %s", err, stderr)
		}
	}()

	r, err := Dial(ctx, dial, ConnectOptions{Name: "test", Version: "v0"})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if desc := r.Descriptor(); desc.Kind != workspace.KindLocal || desc.Host != to.Host {
		t.Errorf("descriptor %+v", desc)
	}

	name := fmt.Sprintf("workspace-mcp-live-%d.txt", os.Getpid())
	callTool(t, r, "write", `{"path":"`+name+`","content":"over sshd\n"}`)
	if got := callTool(t, r, "read", `{"path":"`+name+`"}`); !strings.Contains(got, "over sshd") {
		t.Errorf("read: %q", got)
	}
	if got := callTool(t, r, "bash", `{"command":"cat `+name+` && rm `+name+` && pwd"}`); !strings.Contains(got, "over sshd") || !strings.Contains(got, r.Descriptor().Root) {
		t.Errorf("bash: %q", got)
	}

	proc := start(t, r, workspace.Command{Args: []string{"sh", "-c", "echo $PPID; echo $$; exec sleep 1000"}})
	out := bufio.NewReader(proc.Stdout())
	var pids []int // the server and the process it runs
	for range 2 {
		line, err := out.ReadString('\n')
		must(t, err)
		pid, err := strconv.Atoi(strings.TrimSpace(line))
		must(t, err)
		pids = append(pids, pid)
	}
	if err := r.Close(); err != nil {
		t.Errorf("close: %v", err)
	}
	for _, pid := range pids {
		running := true
		for range 50 {
			said, stderr, err := d.run(ctx, fmt.Sprintf("kill -0 %d 2>/dev/null && echo running; exit 0", pid), nil)
			if err != nil {
				t.Fatalf("%v: %s", err, stderr)
			}
			if running = strings.Contains(string(said), "running"); !running {
				break
			}
			time.Sleep(200 * time.Millisecond)
		}
		if running {
			t.Errorf("process %d is still running on the remote", pid)
		}
	}

	// A second connection finds the copy.
	logs = nil
	r2, err := Dial(ctx, SSH(to, p, SSHOptions{Log: func(line string) { logs = append(logs, line) }}), ConnectOptions{Name: "test", Version: "v0"})
	if err != nil {
		t.Fatal(err)
	}
	r2.Close()
	if got := strings.Join(logs, "\n"); strings.Contains(got, "copying") || !strings.Contains(got, "the cached copy") {
		t.Errorf("the second dial logged %q", got)
	}
}
