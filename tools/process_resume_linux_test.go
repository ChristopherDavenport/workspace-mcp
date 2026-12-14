package tools

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agenttool"
	workspace "github.com/ChristopherDavenport/agentworkspace"
)

// A resumed session's started record of a process task whose group a
// a harness that died left running: the background tool's resumer ends the
// group its ref names, and the task is lost with an error saying so.
// The group is started by another workspace, as the harness that died had.
func TestResumingAProcessTaskEndsWhatItsRefNames(t *testing.T) {
	dir := t.TempDir()
	before, err := workspace.NewLocal(dir, DefaultEnv(nil))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { before.Close() })
	proc, err := before.Start(context.Background(), workspace.Command{Args: []string{"sleep", "60"}})
	if err != nil {
		t.Fatal(err)
	}
	defer proc.Close()
	ref, ok := workspace.RefOf(proc)
	if !ok {
		t.Skip("this machine cannot name a process durably")
	}
	exited := make(chan struct{})
	go func() {
		_, _ = proc.Wait()
		close(exited)
	}()

	pt := Process(newWS(t, dir), 0)
	started := agenttool.Background{Phase: agenttool.BackgroundStarted, Kind: agenttool.BackgroundKindTask, ID: "task-1", Ref: ref}
	task, err := agenttool.ResumeTaskOf(context.Background(), pt, started)
	if task != nil || !errors.Is(err, agenttool.ErrTaskLost) || !strings.Contains(err.Error(), "was ended") {
		t.Fatalf("task %v, err %v: want ErrTaskLost saying the group was ended", task, err)
	}
	select {
	case <-exited:
	case <-time.After(10 * time.Second):
		t.Fatal("the process its ref names still runs")
	}
}
