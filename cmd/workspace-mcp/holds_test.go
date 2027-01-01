//go:build unix

package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agenttool"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/connect"
	"github.com/ChristopherDavenport/workspace-mcp/tools"
)

// The program itself, not only package command: serve --holds starts a holder
// of its own binary, whose work a later serve finds, and a stop signal to the
// holder ends that work with it.
func TestServeWithHoldsAsTheProgramRunsIt(t *testing.T) {
	cache, err := os.MkdirTemp("", "wsh")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(cache) })
	t.Setenv("XDG_CACHE_HOME", cache)
	t.Setenv(asProgramEnv, "1")
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	dial := func() *connect.Remote {
		t.Helper()
		r, err := connect.Dial(ctx, func(context.Context) (sdk.Transport, error) {
			cmd := exec.Command(self, "serve", "--holds", "--dir="+dir)
			cmd.Stderr = os.Stderr
			return &sdk.CommandTransport{Command: cmd}, nil
		}, connect.ConnectOptions{Name: "test", Version: "v0", Hold: "program"})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { r.Close() })
		return r
	}
	bash := func(r *connect.Remote, command string) string {
		t.Helper()
		args, err := json.Marshal(map[string]string{"command": command})
		if err != nil {
			t.Fatal(err)
		}
		res, err := r.Call(ctx, connect.Call{Tool: "bash", Call: agenttool.Call{ID: "b", Args: args}})
		if err != nil {
			t.Fatal(err)
		}
		return tools.Text(res)
	}
	number := func(out string) int {
		t.Helper()
		m := regexp.MustCompile(`pid=(\d+)`).FindStringSubmatch(out)
		if m == nil {
			t.Fatalf("no process id in %q", out)
		}
		pid, _ := strconv.Atoi(m[1])
		return pid
	}

	first := dial()
	holder := number(bash(first, "echo pid=$PPID"))
	t.Cleanup(func() { syscall.Kill(holder, syscall.SIGTERM) })
	res, err := first.Call(agenttool.ContextWithTasks(ctx, &agenttool.LocalTasks{}), connect.Call{Tool: "background",
		Call: agenttool.Call{ID: "s", Args: json.RawMessage(`{"action":"start","command":"echo $$ > pid; exec sleep 60"}`)}})
	if err != nil || res.Task == nil {
		t.Fatalf("the background start: %+v %v", res, err)
	}
	command := pidWritten(t, filepath.Join(dir, "pid"))
	killAtEnd(t, command)
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	second := dial()
	if got := number(bash(second, "echo pid=$PPID")); got != holder {
		t.Errorf("another holder, %d, not %d", got, holder)
	}
	if hold, ok := second.Hold(); !ok || !hold.Found {
		t.Errorf("the hold: %+v %v", hold, ok)
	}
	if err := syscall.Kill(holder, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if !processEnded(t, command) {
		t.Errorf("the held command %d runs on after its holder was stopped", command)
	}
}
