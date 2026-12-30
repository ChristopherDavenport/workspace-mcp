package connect_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/ChristopherDavenport/agenttool"
	workspace "github.com/ChristopherDavenport/agentworkspace"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/connect"
)

// serving is a server of dir in a process of its own, and a client of it.
func serving(t *testing.T, dir string) (*connect.Remote, *exec.Cmd) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "serve", "--dir", dir)
	r, err := connect.Connect(t.Context(), &sdk.CommandTransport{Command: cmd}, connect.ConnectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	return r, cmd
}

// A process whose server was killed runs on. Its task's ref reached the client,
// and the client that gives it to the next server, as a resumed session does with
// the started record, has the process ended and is told so. While the first server
// lives the process is its own, and is let be.
func TestAnOrphanedProcessIsEndedByTheRefOfItsTask(t *testing.T) {
	dir := t.TempDir()
	first, server := serving(t, dir)
	args, _ := json.Marshal(map[string]string{"action": "start", "command": "echo $$ > pid; exec sleep 60"})
	res, err := first.Call(agenttool.ContextWithTasks(t.Context(), &agenttool.LocalTasks{}),
		connect.Call{Tool: "background", Call: agenttool.Call{ID: "b1", Args: args}})
	if err != nil || res.Task == nil {
		t.Fatalf("background = %+v, %v; want a task", res, err)
	}
	ref := agenttool.TaskRefOf(res.Task)
	if ref == nil {
		if _, err := os.Stat("/proc/sys/kernel/random/boot_id"); err != nil {
			t.Skip("this machine cannot name a process durably")
		}
		t.Fatal("the task has no ref")
	}
	started := agenttool.Background{Phase: agenttool.BackgroundStarted, Kind: agenttool.BackgroundKindTask, ID: res.Task.ID(), Ref: ref}
	pid, err := os.ReadFile(dir + "/pid")
	if err != nil {
		t.Fatal(err)
	}
	runs := func() bool {
		b, err := os.ReadFile("/proc/" + strings.TrimSpace(string(pid)) + "/cmdline")
		return err == nil && strings.HasPrefix(string(b), "sleep\x0060")
	}
	// The next server ends what the first left if the test does not get there.
	next, _ := serving(t, dir)
	t.Cleanup(func() { _, _ = next.ResumeTask(context.Background(), "background", started) })

	task, err := next.ResumeTask(t.Context(), "background", started)
	if task != nil || !errors.Is(err, agenttool.ErrTaskLost) || !strings.Contains(err.Error(), "still runs; nothing was ended") {
		t.Errorf("while the first server lives: %v, %v; want lost, and nothing ended", task, err)
	}
	if !runs() {
		t.Fatal("the process of a living server was ended")
	}

	_ = server.Process.Kill()
	<-res.Task.Done() // the connection's end: the server is gone
	if !runs() {
		t.Fatal("the process ended with its server, so this shows nothing")
	}
	task, err = next.ResumeTask(t.Context(), "background", started)
	if task != nil || !errors.Is(err, agenttool.ErrTaskLost) || !strings.Contains(err.Error(), "was ended") {
		t.Errorf("once it is killed: %v, %v; want lost, and the process ended", task, err)
	}
	if runs() {
		t.Error("the process still runs")
	}
	// A ref made up of a process no workspace started, one that this test did, is
	// refused in words, and the process runs on.
	other := exec.Command("sleep", "60")
	other.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := other.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = other.Process.Kill(); _ = other.Wait() })
	stat, err := os.ReadFile("/proc/" + strconv.Itoa(other.Process.Pid) + "/stat")
	if err != nil {
		t.Fatal(err)
	}
	var made map[string]any
	if err := json.Unmarshal(ref, &made); err != nil {
		t.Fatal(err)
	}
	made["pgid"], made["start"] = other.Process.Pid, json.RawMessage(strings.Fields(string(stat))[21])
	started.Ref, _ = json.Marshal(made)
	if _, err := next.ResumeTask(t.Context(), "background", started); !errors.Is(err, agenttool.ErrTaskLost) || !strings.Contains(err.Error(), "nothing was ended, and it may still run") {
		t.Errorf("a made-up ref: %v", err)
	}
	if b, _ := os.ReadFile("/proc/" + strconv.Itoa(other.Process.Pid) + "/cmdline"); len(b) == 0 {
		t.Error("the process no workspace started was ended")
	}
	// One that is no ref is an error, in words too.
	started.Ref = json.RawMessage(`{"kind":"` + workspace.RefKindLocalGroup + `","pgid":1}`)
	if _, err := next.ResumeTask(t.Context(), "background", started); !errors.Is(err, agenttool.ErrTaskLost) || !strings.Contains(err.Error(), "not ended") {
		t.Errorf("a malformed ref: %v", err)
	}
}
