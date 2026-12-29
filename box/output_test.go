package box

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agenttool"
	tasktools "github.com/ChristopherDavenport/agentturn/tools/tasks"
	workspace "github.com/ChristopherDavenport/agentworkspace"

	"github.com/ChristopherDavenport/workspace-mcp/offer"
	"github.com/ChristopherDavenport/workspace-mcp/tools"
	"github.com/ChristopherDavenport/workspace-mcp/toolset"
)

// held is a workspace whose processes start once the file start is there and
// end once the file end is, so that a command that is done at once still runs
// while a test reads it.
type held struct{ *workspace.Local }

func (h held) Start(ctx context.Context, cmd workspace.Command) (workspace.Process, error) {
	cmd.Args = slices.Clone(cmd.Args)
	last := len(cmd.Args) - 1
	cmd.Args[last] = "while [ ! -e start ]; do sleep 0.05; done\n" + cmd.Args[last] + "\nwhile [ ! -e end ]; do sleep 0.05; done"
	return h.Local.Start(ctx, cmd)
}

// newHeldMaker is newFakeMaker whose place's processes are held.
func newHeldMaker(t *testing.T) *fakeMaker {
	t.Helper()
	dir := t.TempDir()
	local, err := workspace.NewLocal(dir, tools.DefaultEnv(nil))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { local.Close() })
	ws := held{local}
	inner, err := offer.NewServer(offer.ServeOptions{Name: "place", Version: "test", Processes: true},
		toolset.Env{Workspace: ws, Files: tools.NewFiles(ws)}, toolset.Standard())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { inner.Close() })
	return &fakeMaker{dir: dir, inner: inner}
}

// The output of a command running in a box's place is read through the box:
// the place's server keeps it, and the box's server reads it from there, its
// URLs' credentials taken out where the command runs.
func TestARunningTasksOutputIsReadThroughTheBox(t *testing.T) {
	// start makes a box over m's place and starts command there as a
	// background task.
	start := func(t *testing.T, m *fakeMaker, command string) agenttool.Result {
		t.Helper()
		r := client(t, newBox(t, testOptions(m)))
		if _, err := mk(t, r, `{}`); err != nil {
			t.Fatal(err)
		}
		args, err := json.Marshal(map[string]string{"action": "start", "command": command})
		if err != nil {
			t.Fatal(err)
		}
		ctx := agenttool.ContextWithTasks(bounded(t), &agenttool.LocalTasks{})
		res, err := r.Call(ctx, stamped(t, r, call("background", string(args))))
		if err != nil || res.Task == nil {
			t.Fatalf("background = %q, %v; want a task", res.Output.String(), err)
		}
		if about := agenttool.AboutOf(res.Task); about == "" || !strings.HasPrefix(command, strings.TrimSuffix(about, "…")) {
			t.Errorf("the relayed task is about %q, want its command", about)
		}
		return res
	}
	// printed reads the task's output from since until it has n bytes.
	printed := func(t *testing.T, task agenttool.Task, since int64, n int) (string, int64) {
		t.Helper()
		out, ok := task.(agenttool.TaskOutput)
		if !ok {
			t.Fatalf("the relayed task %T keeps no output", task)
		}
		for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			text, next, err := out.Output(context.Background(), since)
			if err != nil {
				t.Fatal(err)
			}
			if len(text) >= n {
				return string(text), next
			}
			if time.Now().After(deadline) {
				t.Fatalf("output from %d: %d bytes, want %d", since, len(text), n)
			}
		}
	}
	// ended waits for the task's end and returns its result's text after the
	// state line.
	ended := func(t *testing.T, task agenttool.Task) string {
		t.Helper()
		select {
		case <-task.Done():
		case <-time.After(30 * time.Second):
			t.Fatal("the task did not end")
		}
		st, err := task.State(context.Background())
		if err != nil || st.Status != agenttool.TaskCompleted || st.Result == nil {
			t.Fatalf("end %+v, %v", st, err)
		}
		_, after, _ := strings.Cut(st.Result.Output.String(), "\n")
		if out, ok := task.(agenttool.TaskOutput); ok {
			if text, _, err := out.Output(context.Background(), 0); err != nil || len(text) != 0 {
				t.Errorf("once ended: %q, %v", text, err)
			}
		}
		return after
	}
	release := func(t *testing.T, dir, name string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("read on while it runs", func(t *testing.T) {
		m := newFakeMaker(t)
		dir, res := m.dir, start(t, m, "while [ ! -e start ]; do sleep 0.05; done; echo one; while [ ! -e go ]; do sleep 0.05; done; echo two; while [ ! -e end ]; do sleep 0.05; done")
		if !strings.Contains(res.Output.String(), tasktools.OutputTool) {
			t.Errorf("the first result names no %s: %q", tasktools.OutputTool, res.Output.String())
		}
		release(t, dir, "start")
		first, next := printed(t, res.Task, 0, 1)
		if first != "one\n" || next != 4 {
			t.Fatalf("while running: %q, %d", first, next)
		}
		release(t, dir, "go")
		second, next := printed(t, res.Task, next, 1)
		if second != "two\n" || next != 8 {
			t.Fatalf("from the offset: %q, %d", second, next)
		}
		release(t, dir, "end")
		if got := ended(t, res.Task); got != "one\ntwo" {
			t.Errorf("the result carries %q", got)
		}
	})

	// An auto-allowed command loses a URL's credentials. It reads a file
	// and ends at once, so the place holds its processes open.
	t.Run("without a URL's credentials", func(t *testing.T) {
		m := newHeldMaker(t)
		if err := os.WriteFile(filepath.Join(m.dir, "creds.txt"), []byte("clone https://user:secret@host/repo\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		res := start(t, m, "cat creds.txt")
		release(t, m.dir, "start")
		const line = "clone https://***@host/repo\n"
		if got, _ := printed(t, res.Task, 0, len(line)); got != line {
			t.Fatalf("while running: %q, want %q", got, line)
		}
		release(t, m.dir, "end")
		if got := ended(t, res.Task); got != strings.TrimSuffix(line, "\n") {
			t.Errorf("the result carries %q", got)
		}
	})

	// All of a long output is read while it runs, and its last 16 KiB is
	// delivered at the end: nothing on the way cuts either.
	t.Run("a long output", func(t *testing.T) {
		m := newFakeMaker(t)
		dir, res := m.dir, start(t, m, `while [ ! -e start ]; do sleep 0.05; done; head -c 40000 /dev/zero | tr '\0' x; while [ ! -e end ]; do sleep 0.05; done`)
		release(t, dir, "start")
		if got, next := printed(t, res.Task, 0, 40000); got != strings.Repeat("x", 40000) || next != 40000 {
			t.Fatalf("while running: %d bytes, next %d", len(got), next)
		}
		release(t, dir, "end")
		want := "[23616 bytes of unread output left out; the last 16384 follow]\n" + strings.Repeat("x", 16384)
		if got := ended(t, res.Task); got != want {
			t.Errorf("the result carries %d bytes: %.200q", len(got), got)
		}
	})
}
