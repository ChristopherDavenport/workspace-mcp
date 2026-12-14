package offer

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agenttool"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/connect"
)

// runWait bounds each wait a Run test makes.
const runWait = 10 * time.Second

// TestRunEndsARunningCallWhenItsContextEnds: Run ends when its context does,
// without the client hanging up: the command a call started is ended with the
// session's requests, the session closes, and Run returns nil.
func TestRunEndsARunningCallWhenItsContextEnds(t *testing.T) {
	srv, dir := limitServer(t, 0)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st, ct := sdk.NewInMemoryTransports()
	done := make(chan error, 1)
	go func() { done <- srv.Run(ctx, st) }()

	cctx, ccancel := context.WithTimeout(context.Background(), runWait)
	defer ccancel()
	r, err := connect.Connect(cctx, ct, connect.ConnectOptions{Name: "test", Version: "1"})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	args, err := json.Marshal(map[string]string{"command": "echo $$ > pid; exec sleep 30"})
	if err != nil {
		t.Fatal(err)
	}
	call := make(chan error, 1)
	go func() {
		_, err := r.Call(cctx, connect.Call{Tool: "bash", Call: agenttool.Call{ID: "b", Args: args}})
		call <- err
	}()
	pid := pidWritten(t, filepath.Join(dir, "pid"))
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Run after its context ended: %v, want nil", err)
		}
	case <-time.After(runWait):
		t.Fatal("Run did not end when its context did")
	}
	select {
	case <-call:
	case <-time.After(runWait):
		t.Error("the call did not return")
	}
	if !processEnded(pid) {
		t.Errorf("process %d still running after Run ended", pid)
	}
}

// pidWritten waits for the file at path to hold a process id, and returns it.
func pidWritten(t *testing.T, path string) int {
	t.Helper()
	deadline := time.Now().Add(runWait)
	for {
		if raw, err := os.ReadFile(path); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil {
				return pid
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("no process id in %s", path)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// processEnded waits for process pid to end, and reports whether it did
// within runWait. A command's wait reaps the process, so it is gone once it
// has ended.
func processEnded(pid int) bool {
	deadline := time.Now().Add(runWait)
	for syscall.Kill(pid, 0) == nil {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
	return true
}
