package connect

// serve --holds, as it runs: this test binary is the connection's program
// (main_test.go), which starts the holder and passes to it.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agenttool"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/handshake"
)

// holders is a cache directory of the test's own, short enough for a socket,
// in which the holders it starts listen. One still running at the test's end is
// ended.
func holders(t *testing.T) string {
	t.Helper()
	cache, err := os.MkdirTemp("", "wsh")
	must(t, err)
	t.Setenv("XDG_CACHE_HOME", cache)
	t.Cleanup(func() {
		for _, pid := range running(cache) {
			_ = syscall.Kill(pid, syscall.SIGTERM)
		}
		until(t, "the holders end", func() bool { return len(running(cache)) == 0 })
		os.RemoveAll(cache)
	})
	return cache
}

// running are the process ids of the holders that run: those whose lock is
// held.
func running(cache string) []int {
	var pids []int
	locks, _ := filepath.Glob(filepath.Join(cache, "workspace-mcp", "hold", "*.lock"))
	for _, path := range locks {
		f, err := os.Open(path)
		if err != nil {
			continue
		}
		if syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB) != nil {
			b, _ := io.ReadAll(f)
			if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && pid > 1 {
				pids = append(pids, pid)
			}
		}
		f.Close()
	}
	return pids
}

// programs runs serve --holds for each connection, and keeps each one's
// process id and what it wrote to its standard error.
type programs struct {
	mu   sync.Mutex
	pids []int
	said syncBuffer
}

type syncBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

type programTransport struct {
	p *programs
	t *sdk.CommandTransport
}

func (t programTransport) Connect(ctx context.Context) (sdk.Connection, error) {
	c, err := t.t.Connect(ctx)
	if err != nil {
		return nil, err
	}
	t.p.mu.Lock()
	defer t.p.mu.Unlock()
	t.p.pids = append(t.p.pids, t.t.Command.Process.Pid)
	return c, nil
}

// serve is a Dialer that runs serve --holds on dir with more flags, its
// environment this process's with env added.
func (p *programs) serve(dir string, env []string, more ...string) Dialer {
	return func(context.Context) (sdk.Transport, error) {
		cmd := exec.Command(os.Args[0], append([]string{"serve", "--holds", "--dir=" + dir}, more...)...)
		cmd.Env = append(os.Environ(), env...)
		cmd.Stderr = &p.said
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		return programTransport{p: p, t: &sdk.CommandTransport{Command: cmd}}, nil
	}
}

func (p *programs) started() []int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]int(nil), p.pids...)
}

func realDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	must(t, err)
	return dir
}

func dialHeld(t *testing.T, d Dialer, id string) (*Remote, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	r, err := Dial(ctx, d, ConnectOptions{Name: "test", Version: "test", Hold: id})
	if err == nil {
		t.Cleanup(func() { r.Close() })
	}
	return r, err
}

// ran is what command printed, run in the foreground on r.
func ran(t *testing.T, r *Remote, command string) string {
	t.Helper()
	return callTool(t, r, "bash", `{"command":`+strconv.Quote(command)+`}`)
}

// holderOf is the process that runs r's commands.
func holderOf(t *testing.T, r *Remote) int {
	t.Helper()
	out := ran(t, r, "echo holder=$PPID")
	_, after, _ := strings.Cut(out, "holder=")
	var pid int
	if fields := strings.Fields(after); len(fields) > 0 {
		pid, _ = strconv.Atoi(fields[0])
	}
	if pid <= 1 {
		t.Fatalf("no process id in %q", out)
	}
	return pid
}

// The whole path: a background command is started over a connection whose
// program is then killed with SIGKILL, with its process group. The command runs
// on in the holder; the Remote connects again, joins its hold and reads the
// result. A program that starts after that, with the task's record, reads it
// too. Ending the hold ends the holder.
func TestAResultIsReadAfterTheConnectionsProgramIsKilled(t *testing.T) {
	cache := holders(t)
	dir := realDir(t)
	h := &holding{t: t, dir: dir}
	p := &programs{}
	r, err := dialHeld(t, p.serve(dir, nil), "work")
	must(t, err)
	task, command := h.start(r, "job")
	holder := holderOf(t, r)
	first := p.started()[0]
	if pids := running(cache); len(pids) != 1 || pids[0] != holder || holder == first {
		t.Fatalf("holders %v, the commands' parent %d, the connection's program %d", pids, holder, first)
	}
	if group, err := syscall.Getpgid(holder); err != nil || group != holder {
		t.Errorf("the holder's process group %d %v, want its own", group, err)
	}

	must(t, syscall.Kill(-first, syscall.SIGKILL))
	until(t, "the Remote connects again", func() bool { return len(p.started()) == 2 })
	if dead(command) || dead(holder) {
		t.Fatalf("after the kill: the command ended %v, the holder %v", dead(command), dead(holder))
	}
	h.end("job")
	succeeded(t, task, "job-ended")
	if hold, ok := r.Hold(); !ok || !hold.Found {
		t.Errorf("the hold after joining again: %+v %v", hold, ok)
	}

	// Another program, as one that has only the session's record.
	must(t, r.Close())
	again, err := dialHeld(t, p.serve(dir, nil), "work")
	must(t, err)
	found, err := resumeBackground(again, task)
	must(t, err)
	succeeded(t, found, "job-ended")
	if got := holderOf(t, again); got != holder {
		t.Errorf("another holder, %d, not %d", got, holder)
	}

	must(t, again.End(context.Background()))
	until(t, "the holder ends with its last hold", func() bool { return len(running(cache)) == 0 && dead(holder) })
	if socks, _ := filepath.Glob(filepath.Join(cache, "workspace-mcp", "hold", "*.sock")); len(socks) != 0 {
		t.Errorf("sockets left: %v", socks)
	}
}

// The same over ssh (the fake one): ssh is killed, the holder and its work
// stay on the remote, and the next ssh is passed to them.
func TestSSHWithHoldsJoinsAgain(t *testing.T) {
	f := newFakeRemote(t)
	project := filepath.Join(f.home, "project")
	must(t, os.Mkdir(project, 0o755))
	o := f.options()
	o.Holds = true
	var mu sync.Mutex
	var sshs []int
	inner := SSH(target(t, "ssh://box/~/project"), selfProvision(t), o)
	dial := func(ctx context.Context) (sdk.Transport, error) {
		tr, err := inner(ctx)
		if err == nil {
			mu.Lock()
			defer mu.Unlock()
			sshs = append(sshs, tr.(*sshTransport).s.proc.cmd.Process.Pid)
		}
		return tr, err
	}
	started := func() []int {
		mu.Lock()
		defer mu.Unlock()
		return append([]int(nil), sshs...)
	}
	r, err := dialHeld(t, dial, "work")
	must(t, err)
	holder := holderOf(t, r)
	t.Cleanup(func() {
		if !dead(holder) {
			_ = syscall.Kill(holder, syscall.SIGTERM)
		}
	})
	h := &holding{t: t, dir: project}
	task, command := h.start(r, "job")
	must(t, syscall.Kill(-started()[0], syscall.SIGKILL))
	until(t, "the Remote connects again", func() bool { return len(started()) == 2 })
	if dead(command) || dead(holder) {
		t.Fatalf("after the kill: the command ended %v, the holder %v", dead(command), dead(holder))
	}
	h.end("job")
	succeeded(t, task, "job-ended")
	if got := holderOf(t, r); got != holder {
		t.Errorf("another holder, %d, not %d", got, holder)
	}
	// The holder's refusal is read over ssh as over a pipe: another name for the
	// host is another option, and r is connected.
	if _, err := dialHeld(t, SSH(target(t, "ssh://box2/~/project"), selfProvision(t), o), "other"); Reason(err) != handshake.HoldServer {
		t.Errorf("a serve of other options over ssh: %v (reason %q)", err, Reason(err))
	}
	must(t, r.End(context.Background()))
	until(t, "the holder ends with its last hold", func() bool { return dead(holder) })

	o.PassEnv = []string{"A_TOKEN"}
	if _, err := SSH(target(t, "ssh://box/~/project"), selfProvision(t), o)(context.Background()); err == nil || !strings.Contains(err.Error(), "pass-env does not go with holds") {
		t.Errorf("pass-env with holds: %v", err)
	}
}

// Held work has the environment of the serve that started the holder, as every
// serve's commands have it: a variable of the workspace is there, and none that
// looks like a credential or is a connection's, nor any of a later connection.
func TestHeldWorkHasTheWorkspacesEnvironmentAndNoConnections(t *testing.T) {
	holders(t)
	dir := realDir(t)
	p := &programs{}
	one, err := dialHeld(t, p.serve(dir, []string{"WSMCP_WORKSPACE=the-workspaces", "WSMCP_ONE_TOKEN=one-secret",
		"SSH_CONNECTION=wsmcp-ssh", "DISPLAY=wsmcp-display", "XDG_SESSION_ID=wsmcp-session", "XDG_RUNTIME_DIR=/wsmcp-runtime"}), "one")
	must(t, err)
	two, err := dialHeld(t, p.serve(dir, []string{"WSMCP_TWO=two-value"}), "two")
	must(t, err)
	if a, b := holderOf(t, one), holderOf(t, two); a != b {
		t.Fatalf("two holders, %d and %d", a, b)
	}
	for name, r := range map[string]*Remote{"the first hold": one, "the second hold": two} {
		out := ran(t, r, "env")
		for _, want := range []string{"PATH=", "HOME=", "WSMCP_WORKSPACE=the-workspaces"} {
			if !strings.Contains(out, want) {
				t.Errorf("%s has no %s:\n%s", name, want, out)
			}
		}
		for _, not := range []string{"one-secret", "wsmcp-ssh", "wsmcp-display", "wsmcp-session", "wsmcp-runtime", "two-value"} {
			if strings.Contains(out, not) {
				t.Errorf("%s sees %s:\n%s", name, not, out)
			}
		}
	}
	must(t, one.End(context.Background()))
	must(t, two.End(context.Background()))
}

// Programs that start at once end with one holder.
func TestProgramsThatStartAtOnceHaveOneHolder(t *testing.T) {
	cache := holders(t)
	dir := realDir(t)
	p := &programs{}
	const n = 8
	remotes := make([]*Remote, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			remotes[i], errs[i] = Dial(ctx, p.serve(dir, nil), ConnectOptions{Name: "test", Version: "test", Hold: strconv.Itoa(i)})
		})
	}
	wg.Wait()
	var holder int
	for i, r := range remotes {
		if errs[i] != nil {
			t.Fatalf("%d: %v\n%s", i, errs[i], p.said.String())
		}
		defer r.Close()
		got := holderOf(t, r)
		if holder == 0 {
			holder = got
		}
		if got != holder {
			t.Errorf("%d has holder %d, the first %d", i, got, holder)
		}
	}
	if pids := running(cache); len(pids) != 1 {
		t.Errorf("holders running: %v", pids)
	}
	for _, r := range remotes {
		must(t, r.End(context.Background()))
	}
}

// What serve was asked reaches the holder: with --holds it offers the tools,
// the checks, the statement and the description it offers without.
func TestAHolderServesWhatItsServeWasAsked(t *testing.T) {
	holders(t)
	dir := realDir(t)
	must(t, os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module m\n\ngo 1.25\n"), 0o644))
	checks := filepath.Join(t.TempDir(), "checks.json")
	must(t, os.WriteFile(checks, []byte(`{"checks":{"mine":{"description":"one","plan":{"run":[{"argv":["true"]}]}}},"check_kept_runs":3}`), 0o600))
	flags := []string{"--processes", "--checks=" + checks, "--ecosystem-checks=go", "--project=p", "--host=h", "--max-read=12345",
		`--place-json={"network":{"source":"made","mode":"none"}}`, "--observe"}
	p := &programs{}
	held, err := dialHeld(t, p.serve(dir, nil, flags...), "one")
	must(t, err)
	// The same without --holds.
	plain := func(context.Context) (sdk.Transport, error) {
		cmd := exec.Command(os.Args[0], append([]string{"serve", "--dir=" + dir}, flags...)...)
		cmd.Stderr = &p.said
		return &sdk.CommandTransport{Command: cmd}, nil
	}
	bare, err := dialHeld(t, plain, "")
	must(t, err)

	if got, want := held.Sets(), bare.Sets(); !reflect.DeepEqual(got, want) {
		t.Errorf("sets %v, without --holds %v", got, want)
	}
	if got, want := held.Descriptor(), bare.Descriptor(); got != want || held.Project() != bare.Project() {
		t.Errorf("descriptor %+v %q, without --holds %+v %q", got, held.Project(), want, bare.Project())
	}
	if got, want := checkNames(t, held), checkNames(t, bare); !slices.Equal(got, want) || !slices.Contains(got, "mine") {
		t.Errorf("checks %v, without --holds %v", got, want)
	}
	a, err := held.Place(context.Background())
	must(t, err)
	b, err := bare.Place(context.Background())
	must(t, err)
	if !reflect.DeepEqual(a, b) {
		t.Errorf("place %+v, without --holds %+v", a, b)
	}
	if out := ran(t, held, "true"); out == "" {
		t.Error("bash says nothing")
	}
	must(t, held.End(context.Background()))
}

// A holder in use is not passed to by a serve of other options, and says which
// differ without their values, as a refusal a client reads.
func TestAHolderOfOtherOptionsRefuses(t *testing.T) {
	holders(t)
	dir := realDir(t)
	p := &programs{}
	r, err := dialHeld(t, p.serve(dir, nil), "one")
	must(t, err)
	holder := holderOf(t, r)
	_, err = dialHeld(t, p.serve(dir, nil, "--max-read=12345", "--host=elsewhere"), "two")
	if Reason(err) != handshake.HoldServer {
		t.Fatalf("a holder of other options: %v (reason %q)", err, Reason(err))
	}
	for _, said := range []string{err.Error(), p.said.String()} {
		for _, want := range []string{"other options (Host, MaxRead)", "process " + strconv.Itoa(holder)} {
			if !strings.Contains(said, want) {
				t.Errorf("it says %q, want %q", said, want)
			}
		}
		if strings.Contains(said, "elsewhere") || strings.Contains(said, "12345") {
			t.Errorf("it repeats a value: %q", said)
		}
	}
	must(t, r.End(context.Background()))
}

// A Remote whose holder does not take the serve it dials again with stops, and
// its tasks end detached: with work running the holder does not give way, and
// a program of the first options finds the work.
func TestAJoinAHolderRefusesIsFinal(t *testing.T) {
	holders(t)
	dir := realDir(t)
	p := &programs{}
	var dials atomic.Int64
	dial := func(ctx context.Context) (sdk.Transport, error) {
		if dials.Add(1) == 1 {
			return p.serve(dir, nil)(ctx)
		}
		return p.serve(dir, nil, "--max-read=12345")(ctx)
	}
	r, err := dialHeld(t, dial, "work")
	must(t, err)
	h := &holding{t: t, dir: dir}
	task, command := h.start(r, "job")
	must(t, syscall.Kill(-p.started()[0], syscall.SIGKILL))
	st := finished(t, task)
	if !errors.Is(st.Err, agenttool.ErrTaskDetached) || Reason(st.Err) != handshake.HoldServer {
		t.Fatalf("the task: %s %v (reason %q), want detached", st.Status, st.Err, Reason(st.Err))
	}
	if n := dials.Load(); n != 2 {
		t.Errorf("dialed %d times, want 2", n)
	}
	if dead(command) {
		t.Fatal("the command ended")
	}
	again, err := dialHeld(t, p.serve(dir, nil), "work")
	must(t, err)
	found, err := resumeBackground(again, task)
	must(t, err)
	h.end("job")
	succeeded(t, found, "job-ended")
	must(t, again.End(context.Background()))
}

// A holder with no connection and no work running gives way to a serve that
// differs, as after an upgrade or a changed flag: it ends, and that serve starts
// its own.
func TestAHolderNobodyUsesGivesWay(t *testing.T) {
	cache := holders(t)
	dir := realDir(t)
	p := &programs{}
	r, err := dialHeld(t, p.serve(dir, nil), "one")
	must(t, err)
	old := holderOf(t, r)
	must(t, r.Close())
	var next *Remote
	until(t, "the serve of other options is taken", func() bool {
		next, err = dialHeld(t, p.serve(dir, nil, "--max-read=12345"), "one")
		return err == nil
	})
	if got := holderOf(t, next); got == old {
		t.Errorf("the old holder %d was passed to", old)
	}
	until(t, "the old holder ends", func() bool { return dead(old) })
	if hold, ok := next.Hold(); !ok || hold.Found {
		t.Errorf("the hold: %+v %v, want a new one", hold, ok)
	}
	if pids := running(cache); len(pids) != 1 {
		t.Errorf("holders running: %v", pids)
	}
	must(t, next.End(context.Background()))
}

// A holder that is alive and says nothing: a Remote connected to it notices,
// and what it dials then is told why it is not passed on, and tries again. Once
// the holder answers, the Remote is back with its task.
func TestAStoppedHolderIsNoticedAndSaidToBeUnreachable(t *testing.T) {
	holders(t)
	quick(t, time.Second, 2*time.Second)
	dir := realDir(t)
	p := &programs{}
	r, err := dialHeld(t, p.serve(dir, nil), "work")
	must(t, err)
	h := &holding{t: t, dir: dir}
	task, _ := h.start(r, "job")
	holder := holderOf(t, r)
	must(t, syscall.Kill(holder, syscall.SIGSTOP))
	t.Cleanup(func() { _ = syscall.Kill(holder, syscall.SIGCONT) })
	until(t, "the silence is noticed", func() bool { return down(r) })
	// Another program that comes now.
	_, err = dialHeld(t, p.serve(dir, nil), "other")
	if !errors.Is(err, ErrUnreachable) || errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "does not answer") {
		t.Errorf("a dial of a stopped holder: %v", err)
	}
	must(t, syscall.Kill(holder, syscall.SIGCONT))
	h.end("job")
	succeeded(t, task, "job-ended")
	until(t, "the Remote is back", func() bool { return !down(r) })
	must(t, r.End(context.Background()))
}

// A holder that is killed leaves what it ran running. The Remote that joins its
// hold again finds it new, asks the new holder for the task by its record, which
// ends the process, and the task says so.
func TestWhatAKilledHolderLeftRunningIsEnded(t *testing.T) {
	holders(t)
	dir := realDir(t)
	p := &programs{}
	r, err := dialHeld(t, p.serve(dir, nil), "work")
	must(t, err)
	task, command := (&holding{t: t, dir: dir}).start(r, "job")
	must(t, syscall.Kill(holderOf(t, r), syscall.SIGKILL))
	st := finished(t, task)
	if !errors.Is(st.Err, agenttool.ErrTaskLost) || !errors.Is(st.Err, errTaskGone) ||
		!strings.HasPrefix(st.Message, goneText+"; ") || strings.Contains(st.Message, "may still be running") {
		t.Fatalf("the task: %s %v", st.Status, st.Err)
	}
	until(t, "the command is ended", func() bool { return dead(command) })
	t.Log(st.Message)
	must(t, r.End(context.Background()))
}

// A holder that runs is passed to wherever this serve would have started one:
// here the first serve can make nothing in its cache directory, so its holder
// listens under /tmp, and the second can.
func TestARunningHolderIsFoundAtEitherPlace(t *testing.T) {
	cache := holders(t)
	dir := realDir(t)
	file := filepath.Join(t.TempDir(), "file")
	must(t, os.WriteFile(file, nil, 0o600))
	// The lock and log left under /tmp, which is not the test's own.
	sum := sha256.Sum256([]byte(dir))
	left := filepath.Join("/tmp", "workspace-mcp-hold-"+strconv.Itoa(os.Geteuid()), hex.EncodeToString(sum[:8])+".sock")
	t.Cleanup(func() {
		_ = os.Remove(left + ".lock")
		_ = os.Remove(left + ".log")
	})
	p := &programs{}
	one, err := dialHeld(t, p.serve(dir, []string{"XDG_CACHE_HOME=" + file}), "one")
	must(t, err)
	holder := holderOf(t, one)
	t.Cleanup(func() {
		if !dead(holder) {
			_ = syscall.Kill(holder, syscall.SIGTERM)
			until(t, "the holder ends", func() bool { return dead(holder) })
		}
	})
	if _, err := os.Stat(left); err != nil {
		t.Fatalf("the first's holder is not under /tmp: %v", err)
	}
	two, err := dialHeld(t, p.serve(dir, nil), "two")
	must(t, err)
	if got := holderOf(t, two); got != holder {
		t.Errorf("a second holder, %d, while %d runs", got, holder)
	}
	if pids := running(cache); len(pids) != 0 {
		t.Errorf("holders in the cache directory: %v", pids)
	}
	must(t, one.End(context.Background()))
	must(t, two.End(context.Background()))
	until(t, "the holder ends", func() bool { return dead(holder) })
}

// A holder that cannot start says why in the error of the dial, not on standard
// error alone.
func TestAHolderThatCannotStartSaysWhy(t *testing.T) {
	cache := holders(t)
	dir := realDir(t)
	p := &programs{}
	r, err := dialHeld(t, p.serve(dir, nil), "one")
	must(t, err)
	must(t, r.End(context.Background()))
	until(t, "the holder ends", func() bool { return len(running(cache)) == 0 })
	// Its lock cannot be opened.
	locks, err := filepath.Glob(filepath.Join(cache, "workspace-mcp", "hold", "*.lock"))
	must(t, err)
	if len(locks) != 1 {
		t.Fatalf("locks: %v", locks)
	}
	must(t, os.Remove(locks[0]))
	must(t, os.Mkdir(locks[0], 0o700))
	_, err = dialHeld(t, p.serve(dir, nil), "one")
	if !errors.Is(err, ErrUnreachable) || errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "is a directory") {
		t.Errorf("a dial of a holder that cannot start: %v", err)
	}
}

// A directory has one holder, however it is spelled.
func TestADirectoryThroughALinkHasTheSameHolder(t *testing.T) {
	holders(t)
	dir := realDir(t)
	link := filepath.Join(realDir(t), "link")
	must(t, os.Symlink(dir, link))
	p := &programs{}
	one, err := dialHeld(t, p.serve(link, nil), "one")
	must(t, err)
	two, err := dialHeld(t, p.serve(dir, nil), "two")
	must(t, err)
	if a, b := holderOf(t, one), holderOf(t, two); a != b {
		t.Errorf("two holders, %d and %d", a, b)
	}
	must(t, one.End(context.Background()))
	must(t, two.End(context.Background()))
}

// The holder has no descriptor of the program that started it: one that program
// was itself given is closed once the program is gone.
func TestTheHolderInheritsNoDescriptor(t *testing.T) {
	holders(t)
	dir := realDir(t)
	read, write, err := os.Pipe()
	must(t, err)
	defer read.Close()
	p := &programs{}
	var given bool
	inner := p.serve(dir, nil)
	dial := func(ctx context.Context) (sdk.Transport, error) {
		tr, err := inner(ctx)
		if err == nil && !given {
			given = true
			// At 5: the holder is started with its own at 3.
			tr.(programTransport).t.Command.ExtraFiles = []*os.File{write, write, write}
		}
		return tr, err
	}
	r, err := dialHeld(t, dial, "one")
	must(t, err)
	must(t, write.Close())
	task, _ := startAnd(t, r, dir)
	must(t, r.Close())
	must(t, read.SetReadDeadline(time.Now().Add(waitFor)))
	if _, err := read.Read(make([]byte, 1)); err != io.EOF {
		t.Errorf("the pipe the connection's program was given: %v, want closed", err)
	}
	again, err := dialHeld(t, p.serve(dir, nil), "one")
	must(t, err)
	found, err := resumeBackground(again, task)
	must(t, err)
	(&holding{t: t, dir: dir}).end("held")
	succeeded(t, found, "held-ended")
	must(t, again.End(context.Background()))
}

// startAnd starts the command "held" in the background on r.
func startAnd(t *testing.T, r *Remote, dir string) (agenttool.Task, int) {
	t.Helper()
	return (&holding{t: t, dir: dir}).start(r, "held")
}
