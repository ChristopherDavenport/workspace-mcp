package tools

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/ChristopherDavenport/agenttool"
	workspace "github.com/ChristopherDavenport/agentworkspace"
)

// A resumed session's started record of a process task whose group a
// harness that died left running: the background tool's resumer ends the
// group its ref names, and the task is lost with an error saying so.
// The group is started by a program of its own, which ends without closing it.
func TestResumingAProcessTaskEndsWhatItsRefNames(t *testing.T) {
	dir := t.TempDir()
	died := exec.Command(os.Args[0], "-test.run=^TestStartAndEnd$")
	died.Env = append(os.Environ(), "WORKSPACE_MCP_TEST_LOST="+dir, "GORACE=atexit_sleep_ms=0")
	if out, err := died.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	ref, err := os.ReadFile(filepath.Join(dir, "ref"))
	if errors.Is(err, os.ErrNotExist) {
		t.Skip("this machine cannot name a process durably")
	}
	var named struct{ PGID int }
	if err != nil || json.Unmarshal(ref, &named) != nil || named.PGID <= 1 {
		t.Fatalf("ref %s, %v", ref, err)
	}
	runs := func() bool {
		b, err := os.ReadFile("/proc/" + strconv.Itoa(named.PGID) + "/cmdline")
		return err == nil && strings.HasPrefix(string(b), "sleep\x0060")
	}
	t.Cleanup(func() {
		if runs() {
			_ = syscall.Kill(-named.PGID, syscall.SIGKILL)
		}
	})
	if !runs() {
		t.Fatal("the process ended with the program that started it, so this shows nothing")
	}

	pt := Process(newWS(t, dir), 0)
	started := agenttool.Background{Phase: agenttool.BackgroundStarted, Kind: agenttool.BackgroundKindTask, ID: "task-1", Ref: ref}
	task, err := agenttool.ResumeTaskOf(context.Background(), pt, started)
	if task != nil || !errors.Is(err, agenttool.ErrTaskLost) || !strings.Contains(err.Error(), "was ended") {
		t.Fatalf("task %v, err %v: want ErrTaskLost saying the group was ended", task, err)
	}
	if runs() {
		t.Error("the process its ref names still runs")
	}
}

// TestStartAndEnd is the program that dies in the test above, and nothing in
// the suite.
func TestStartAndEnd(t *testing.T) {
	dir := os.Getenv("WORKSPACE_MCP_TEST_LOST")
	if dir == "" {
		t.Skip("TestResumingAProcessTaskEndsWhatItsRefNames runs it")
	}
	ws, err := workspace.NewLocal(dir, DefaultEnv(nil))
	if err != nil {
		t.Fatal(err)
	}
	proc, err := ws.Start(context.Background(), workspace.Command{Args: []string{"sleep", "60"}})
	if err != nil {
		t.Fatal(err)
	}
	if ref, ok := workspace.RefOf(proc); ok {
		if err := os.WriteFile(filepath.Join(dir, "ref"), ref, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	os.Exit(0)
}
