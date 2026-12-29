package tools

import (
	"context"
	"encoding/json"
	"github.com/ChristopherDavenport/agenttool"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	workspace "github.com/ChristopherDavenport/agentworkspace"
)

// The background tool starts a command that outlives the call, lists it,
// reads what it printed since the last read, and stops it; closing
// the tool stops what is still running. The same on this machine,
// served over remote and through a tunnel (#153).
func TestTheProcessToolStartsListsReadsAndStops(t *testing.T) {
	dir := t.TempDir()
	local, err := workspace.NewLocal(dir, DefaultEnv(nil))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { local.Close() })
	for _, tc := range []struct {
		name string
		ws   workspace.Workspace
	}{{"local", local}, {"remote", served(t, local)}, {"tunnel", tunneled(t, local)}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			pt := Process(NewFiles(tc.ws), 0)
			out, err := call(ctx, pt, `{"action":"start","command":"echo up; while :; do sleep 0.05; done"}`)
			if err != nil || !strings.Contains(out, "[1] running") || !strings.Contains(out, "up") {
				t.Fatalf("start = %q, %v", out, err)
			}
			if out, err := call(ctx, pt, `{"action":"list"}`); err != nil || !strings.Contains(out, "[1] running") {
				t.Errorf("list = %q, %v", out, err)
			}
			// Read once, it says so the next time.
			if out, err := call(ctx, pt, `{"action":"output","id":1}`); err != nil || !strings.Contains(out, "[no new output]") {
				t.Errorf("output = %q, %v", out, err)
			}
			if out, err := call(ctx, pt, `{"action":"stop","id":1}`); err != nil || !strings.Contains(out, "[1] exited") {
				t.Errorf("stop = %q, %v", out, err)
			}
			if _, err := call(ctx, pt, `{"action":"output","id":9}`); err == nil {
				t.Error("output of no process")
			}
			// One left running ends with the tool.
			if _, err := call(ctx, pt, `{"action":"start","command":"while :; do sleep 0.05; done"}`); err != nil {
				t.Fatal(err)
			}
			done := make(chan struct{})
			go func() { pt.(interface{ Close() error }).Close(); close(done) }()
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("closing the tool did not end its process")
			}
			if out, _ := call(ctx, pt, `{"action":"list"}`); !strings.Contains(out, "[2] exited") {
				t.Errorf("after close: %q", out)
			}
		})
	}
}

// stuck is a workspace whose processes never say they ended.
type stuck struct{ *workspace.Local }

func (s stuck) Start(ctx context.Context, cmd workspace.Command) (workspace.Process, error) {
	p, err := s.Local.Start(ctx, cmd)
	if err != nil {
		return nil, err
	}
	return stuckProc{Process: p, never: make(chan struct{})}, nil
}

type stuckProc struct {
	workspace.Process
	never chan struct{}
}

func (p stuckProc) Wait() (int, error) { <-p.never; return 0, nil }

// stop is bounded, as the tool's close is: a process whose end the
// workspace never reports does not hold the call (review, #153 low).
func TestStopIsBounded(t *testing.T) {
	defer func(d time.Duration) { stopWait = d }(stopWait)
	stopWait = 300 * time.Millisecond
	local, err := workspace.NewLocal(t.TempDir(), DefaultEnv(nil))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { local.Close() })
	pt := Process(NewFiles(stuck{local}), 0)
	if _, err := call(context.Background(), pt, `{"action":"start","command":"sleep 30"}`); err != nil {
		t.Fatal(err)
	}
	done := make(chan string, 1)
	go func() { out, _ := call(context.Background(), pt, `{"action":"stop","id":1}`); done <- out }()
	select {
	case out := <-done:
		if !strings.Contains(out, "did not say it ended") {
			t.Errorf("stop = %q", out)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("stop waited on a process whose end never came")
	}
}

// held is a workspace whose processes' Close does not return until let.
type held struct {
	*workspace.Local
	let chan struct{}
}

func (h held) Start(ctx context.Context, cmd workspace.Command) (workspace.Process, error) {
	p, err := h.Local.Start(ctx, cmd)
	if err != nil {
		return nil, err
	}
	return heldProc{Process: p, let: h.let}, nil
}

type heldProc struct {
	workspace.Process
	let chan struct{}
}

func (p heldProc) Close() error { <-p.let; return p.Process.Close() }

// The tool's close is bounded, and names the process whose end the workspace
// does not come back from.
func TestCloseNamesWhatItLeaves(t *testing.T) {
	defer func(d time.Duration) { closeWait = d }(closeWait)
	closeWait = 300 * time.Millisecond
	defer func(d time.Duration) { startSettle = d }(startSettle)
	startSettle = 50 * time.Millisecond
	local, err := workspace.NewLocal(t.TempDir(), DefaultEnv(nil))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { local.Close() })
	let := make(chan struct{})
	t.Cleanup(func() { close(let) })
	pt := Process(NewFiles(held{local, let}), 0)
	if _, err := call(context.Background(), pt, `{"action":"start","command":"sleep 30"}`); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- pt.(interface{ Close() error }).Close() }()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "[1] was not ended and may still run: sleep 30") {
			t.Errorf("close: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the close waited on a process whose Close never returned")
	}
}

// An auto-allowed start's output loses a URL's credentials, as bash's
// does (review, #153 low).
func TestAnAutoAllowedStartsOutputIsRedacted(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_SYSTEM", "/dev/null")
	for _, args := range [][]string{{"init", "-q"}, {"remote", "add", "origin", "https://user:ghp_SECRETTOKEN@github.com/o/r.git"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	pt := Process(newWS(t, dir), 0)
	out, err := call(context.Background(), pt, stampedBy(t, pt, `{"action":"start","command":"git remote -v"}`))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "SECRETTOKEN") || !strings.Contains(out, "https://***@github.com/o/r.git") {
		t.Errorf("start = %q", out)
	}
}

// exitNotices runs commands under a background tool that reports each
// process that ends on its own, and returns the notices as they come.
func exitNotices(t *testing.T) (agenttool.Tool, <-chan ExitNotice) {
	t.Helper()
	old := startSettle
	t.Cleanup(func() { startSettle = old })
	startSettle = 200 * time.Millisecond
	ch := make(chan ExitNotice, 8)
	pt := Process(newWS(t, t.TempDir()), 0, WithExitNotice(func(n ExitNotice) { ch <- n }))
	t.Cleanup(func() { pt.(interface{ Close() error }).Close() })
	return pt, ch
}

func noticeWithin(t *testing.T, ch <-chan ExitNotice, d time.Duration) (ExitNotice, bool) {
	t.Helper()
	select {
	case n := <-ch:
		return n, true
	case <-time.After(d):
		return ExitNotice{}, false
	}
}

// A process that ends on its own after the start call returned is
// reported once: its status, how long it ran and the unread tail of its
// output.
func TestAProcessThatEndsOnItsOwnIsReported(t *testing.T) {
	for _, tc := range []struct {
		name    string
		command string
		status  int
		check   func(*testing.T, ExitNotice)
	}{
		{"exit status and output", "echo up; sleep 0.6; echo bye; exit 3", 3, func(t *testing.T, n ExitNotice) {
			// What the start call showed is read; only the rest is the tail.
			if n.Tail != "bye\n" || n.Cut != 0 || n.Command == "" || n.Duration < 500*time.Millisecond {
				t.Errorf("notice = %+v", n)
			}
		}},
		{"a long tail is cut to its bound", "sleep 0.6; head -c 20000 /dev/zero | tr '\\0' x", 0, func(t *testing.T, n ExitNotice) {
			if len(n.Tail) != NoticeTail || n.Cut != 20000-NoticeTail {
				t.Errorf("tail %d bytes, cut %d", len(n.Tail), n.Cut)
			}
		}},
		{"no output", "sleep 0.6", 0, func(t *testing.T, n ExitNotice) {
			if n.Tail != "" || n.Cut != 0 {
				t.Errorf("notice = %+v", n)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pt, ch := exitNotices(t)
			if _, err := call(t.Context(), pt, `{"action":"start","command":`+jsonString(tc.command)+`}`); err != nil {
				t.Fatal(err)
			}
			n, ok := noticeWithin(t, ch, 10*time.Second)
			if !ok {
				t.Fatal("no notice")
			}
			if n.ID != 1 || n.Status != tc.status || n.Err != nil {
				t.Errorf("notice = %+v", n)
			}
			tc.check(t, n)
			if n2, ok := noticeWithin(t, ch, 300*time.Millisecond); ok {
				t.Errorf("a second notice: %+v", n2)
			}
		})
	}
}

// A process whose end a call told the model of, or the model ended or
// the session's close did, is not reported again.
func TestAProcessWhoseEndWasToldIsNotReported(t *testing.T) {
	t.Run("ended while start waited", func(t *testing.T) {
		pt, ch := exitNotices(t)
		out, err := call(t.Context(), pt, `{"action":"start","command":"echo quick"}`)
		if err != nil || !strings.Contains(out, "exited 0") {
			t.Fatalf("start = %q, %v", out, err)
		}
		if n, ok := noticeWithin(t, ch, 500*time.Millisecond); ok {
			t.Errorf("notice for an end the start call reported: %+v", n)
		}
	})
	t.Run("stopped by the model", func(t *testing.T) {
		pt, ch := exitNotices(t)
		if _, err := call(t.Context(), pt, `{"action":"start","command":"sleep 30"}`); err != nil {
			t.Fatal(err)
		}
		if out, err := call(t.Context(), pt, `{"action":"stop","id":1}`); err != nil || !strings.Contains(out, "exited") {
			t.Fatalf("stop = %q, %v", out, err)
		}
		if n, ok := noticeWithin(t, ch, 500*time.Millisecond); ok {
			t.Errorf("notice for a stop: %+v", n)
		}
	})
	t.Run("ended with the tool", func(t *testing.T) {
		pt, ch := exitNotices(t)
		if _, err := call(t.Context(), pt, `{"action":"start","command":"sleep 30"}`); err != nil {
			t.Fatal(err)
		}
		pt.(interface{ Close() error }).Close()
		if n, ok := noticeWithin(t, ch, 500*time.Millisecond); ok {
			t.Errorf("notice for the close: %+v", n)
		}
	})
}

// A wait returns the end it sees, which is then not told again; one
// whose time passes says the process still runs, and the notice comes.
func TestAProcessWaitReturnsItsEnd(t *testing.T) {
	t.Run("ends while waited on", func(t *testing.T) {
		pt, ch := exitNotices(t)
		if _, err := call(t.Context(), pt, `{"action":"start","command":"sleep 0.6; echo done; exit 4"}`); err != nil {
			t.Fatal(err)
		}
		out, err := call(t.Context(), pt, `{"action":"wait","id":1,"timeout_seconds":10}`)
		if err != nil || !strings.Contains(out, "[1] exited 4") || !strings.Contains(out, "done") {
			t.Fatalf("wait = %q, %v", out, err)
		}
		if n, ok := noticeWithin(t, ch, 500*time.Millisecond); ok {
			t.Errorf("notice for an end the wait reported: %+v", n)
		}
	})
	t.Run("time passes first", func(t *testing.T) {
		pt, ch := exitNotices(t)
		if _, err := call(t.Context(), pt, `{"action":"start","command":"sleep 1.5; echo late"}`); err != nil {
			t.Fatal(err)
		}
		out, err := call(t.Context(), pt, `{"action":"wait","id":1,"timeout_seconds":1}`)
		if err != nil || !strings.Contains(out, "running for") || !strings.Contains(out, "[still running after 1s;") {
			t.Fatalf("wait = %q, %v", out, err)
		}
		n, ok := noticeWithin(t, ch, 10*time.Second)
		if !ok || n.ID != 1 || n.Tail != "late\n" {
			t.Errorf("notice = %+v, %v", n, ok)
		}
	})
	t.Run("already ended", func(t *testing.T) {
		pt, _ := exitNotices(t)
		if _, err := call(t.Context(), pt, `{"action":"start","command":"echo quick"}`); err != nil {
			t.Fatal(err)
		}
		out, err := call(t.Context(), pt, `{"action":"wait","id":1}`)
		if err != nil || !strings.Contains(out, "[1] exited 0") {
			t.Fatalf("wait = %q, %v", out, err)
		}
	})
	for _, args := range []string{
		`{"action":"wait","id":1,"timeout_seconds":121}`,
		`{"action":"wait","id":1,"timeout_seconds":-1}`,
		`{"action":"wait","id":9}`,
	} {
		t.Run("refused "+args, func(t *testing.T) {
			pt, _ := exitNotices(t)
			if _, err := call(t.Context(), pt, `{"action":"start","command":"sleep 5"}`); err != nil {
				t.Fatal(err)
			}
			if out, err := call(t.Context(), pt, args); err == nil {
				t.Errorf("wait %s = %q, want an error", args, out)
			}
		})
	}
}

func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// A process's exit notice names the call that started it, so a front can
// link the delivered result to that call; a start with no call says "".
func TestAProcessNoticeNamesItsStartCall(t *testing.T) {
	for _, tc := range []struct {
		name string
		call agenttool.Call
		want string
	}{
		{"the start call", agenttool.Call{ID: "call_7", Args: json.RawMessage(`{"action":"start","command":"sleep 0.6"}`)}, "call_7"},
		{"no call on the context", agenttool.Call{}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pt, ch := exitNotices(t)
			ctx := t.Context()
			if tc.call.ID == "" {
				ctx = context.Background()
			}
			if _, err := pt.Execute(ctx, agenttool.Call{ID: tc.call.ID, Args: json.RawMessage(`{"action":"start","command":"sleep 0.6"}`)}); err != nil {
				t.Fatal(err)
			}
			n, ok := noticeWithin(t, ch, 10*time.Second)
			if !ok {
				t.Fatal("no notice")
			}
			if n.Call != tc.want {
				t.Errorf("notice names call %q, want %q", n.Call, tc.want)
			}
		})
	}
}

// A ProcessList gives the processes still running, by id, and drops one
// that ended on its own or was stopped; unattached, it lists none.
func TestAProcessListGivesTheRunningProcesses(t *testing.T) {
	var none *ProcessList
	if got := none.Running(); got != nil {
		t.Errorf("nil list = %v", got)
	}
	var l ProcessList
	if got := l.Running(); got != nil {
		t.Errorf("unattached list = %v", got)
	}
	old := startSettle
	t.Cleanup(func() { startSettle = old })
	startSettle = 100 * time.Millisecond
	pt := Process(newWS(t, t.TempDir()), 0, WithList(&l))
	t.Cleanup(func() { pt.(interface{ Close() error }).Close() })
	before := time.Now()
	for _, c := range []string{"sleep 30", "sleep 0.5", "sleep 30"} {
		if _, err := call(t.Context(), pt, `{"action":"start","command":`+jsonString(c)+`}`); err != nil {
			t.Fatal(err)
		}
	}
	got := l.Running()
	if len(got) != 3 || got[0].ID != 1 || got[1].ID != 2 || got[2].ID != 3 || got[0].Command != "sleep 30" || got[0].Started.Before(before) {
		t.Fatalf("running = %+v", got)
	}
	if _, err := call(t.Context(), pt, `{"action":"stop","id":3}`); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for len(l.Running()) != 1 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if got := l.Running(); len(got) != 1 || got[0].ID != 1 {
		t.Errorf("after one ended and one stopped, running = %+v", got)
	}
}

// bgRecords is a recorder that keeps the background records written
// through it, each with the call on the context it was written under.
type bgRecords struct {
	mu   sync.Mutex
	recs []bgRecord
}

type bgRecord struct {
	call string
	agenttool.Background
}

func (b *bgRecords) fn(ctx context.Context, rec *agenttool.Record) error {
	if rec.NS != agenttool.BackgroundNS {
		return nil
	}
	var bg agenttool.Background
	if err := json.Unmarshal(rec.Data, &bg); err != nil {
		return err
	}
	c, _ := agenttool.CallFrom(ctx)
	b.mu.Lock()
	b.recs = append(b.recs, bgRecord{call: c.ID, Background: bg})
	b.mu.Unlock()
	return nil
}

func (b *bgRecords) all() []bgRecord {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.recs)
}

// waitEnded waits for an ended record, and returns the records then.
func (b *bgRecords) waitEnded(t *testing.T) []bgRecord {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		recs := b.all()
		for _, r := range recs {
			if r.Phase == agenttool.BackgroundEnded {
				return recs
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("no ended record: %+v", b.all())
	return nil
}

// A started process writes a started record under its start call before
// the call returns, and an ended record beside that call however it
// ends: on its own, stopped by the model, or with the tool's close, a
// workspace that never says it ended included.
func TestAProcessWritesItsBackgroundRecords(t *testing.T) {
	defer func(d time.Duration) { stopWait = d }(stopWait)
	stopWait = 300 * time.Millisecond
	old := startSettle
	t.Cleanup(func() { startSettle = old })
	startSettle = 100 * time.Millisecond
	closeTool := func(pt agenttool.Tool) { pt.(interface{ Close() error }).Close() }
	for _, tc := range []struct {
		name    string
		stuck   bool
		command string
		end     func(t *testing.T, pt agenttool.Tool)
		reason  string
	}{
		{"exits on its own", false, "sleep 0.3; exit 3", func(*testing.T, agenttool.Tool) {}, "exited 3"},
		{"ends within start's wait", false, "true", func(*testing.T, agenttool.Tool) {}, "exited 0"},
		{"stopped", false, "sleep 30", func(t *testing.T, pt agenttool.Tool) {
			if _, err := call(t.Context(), pt, `{"action":"stop","id":1}`); err != nil {
				t.Fatal(err)
			}
		}, "stopped"},
		{"session closed", false, "sleep 30", func(t *testing.T, pt agenttool.Tool) { closeTool(pt) }, "session closed"},
		{"stopped, the end never said", true, "sleep 30", func(t *testing.T, pt agenttool.Tool) {
			if _, err := call(t.Context(), pt, `{"action":"stop","id":1}`); err != nil {
				t.Fatal(err)
			}
		}, "stopped"},
		{"closed, the end never said", true, "sleep 30", func(t *testing.T, pt agenttool.Tool) { closeTool(pt) }, "session closed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			local, err := workspace.NewLocal(t.TempDir(), DefaultEnv(nil))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { local.Close() })
			var ws workspace.Workspace = local
			if tc.stuck {
				ws = stuck{local}
			}
			pt := Process(NewFiles(ws), 0)
			t.Cleanup(func() { closeTool(pt) })
			var b bgRecords
			ctx, cancel := context.WithCancel(agenttool.ContextWithRecorder(t.Context(), b.fn))
			if _, err := pt.Execute(ctx, agenttool.Call{ID: "call_1", Args: json.RawMessage(`{"action":"start","command":` + jsonString(tc.command) + `}`)}); err != nil {
				t.Fatal(err)
			}
			// The call's context ends with the call; the ended record
			// is written all the same.
			cancel()
			if recs := b.all(); len(recs) == 0 || recs[0].Phase != agenttool.BackgroundStarted || recs[0].call != "call_1" || recs[0].Kind != "process" || recs[0].ID != "1" {
				t.Fatalf("records when start returned = %+v", recs)
			}
			tc.end(t, pt)
			b.waitEnded(t)
			time.Sleep(50 * time.Millisecond)
			recs := b.all()
			if len(recs) != 2 {
				t.Fatalf("records = %+v", recs)
			}
			if e := recs[1]; e.Phase != agenttool.BackgroundEnded || e.call != "call_1" || e.ID != "1" || e.Kind != "process" || e.Reason != tc.reason {
				t.Errorf("ended record = %+v, want reason %q", e, tc.reason)
			}
		})
	}
}
