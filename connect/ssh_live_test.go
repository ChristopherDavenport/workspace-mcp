//go:build ssh

package connect

// The live tests of the ssh dialer, against a real sshd:
//
//	WORKSPACE_MCP_SSH_TARGET=ssh://alias/~/dir go test -tags ssh -run '^TestSSHLive' -v ./connect
//
// The URL names a directory on a machine of this one's platform, reached
// with no prompt; CI runs one on itself (.github/workflows/ci.yml). The tests
// write and remove files there, and remove the copy of itself each
// provisions. TestSSHLiveHold needs Linux's ps on the remote, and kills the
// sshd process that serves its own connection.

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agenttool"
	workspace "github.com/ChristopherDavenport/agentworkspace"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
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

// A hold over a real sshd: the work is there after the connection is lost in
// each of the ways it is lost here, under the same ids, for the Remote that had
// it and for a program that has only a task's record. Ending the hold leaves no
// holder and no held process on the remote.
func TestSSHLiveHold(t *testing.T) {
	url := os.Getenv("WORKSPACE_MCP_SSH_TARGET")
	if url == "" {
		t.Skip("WORKSPACE_MCP_SSH_TARGET is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	to := target(t, url)
	p := selfProvision(t)
	p.Name, p.Version = "workspace-mcp-test", develVersion
	local, err := p.open()
	must(t, err)
	defer local.f.Close()
	program := p.remoteName(local.sum)

	// The test's own ssh, to look at the remote and to act there.
	d := &sshDialer{t: to}
	remote := func(script string) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		said, stderr, err := d.run(ctx, script, nil)
		if err != nil {
			t.Fatalf("%s: %v: %s", script, err, stderr)
		}
		return strings.TrimSpace(string(said))
	}
	alive := func(pid int) bool {
		t.Helper()
		return remote(fmt.Sprintf("kill -0 %d 2>/dev/null && echo running; exit 0", pid)) == "running"
	}
	// processes are those of the remote's user that run the test's program: its
	// connections' serves and its holder.
	type process struct {
		pid, parent int
		args        string
	}
	processes := func() []process {
		t.Helper()
		var found []process
		for _, line := range strings.Split(remote(`ps -u "$(id -u)" -o pid=,ppid=,args=`), "\n") {
			f := strings.Fields(line)
			if len(f) < 4 || !strings.HasSuffix(f[2], "/"+program) || f[3] != "serve" {
				continue
			}
			pid, err := strconv.Atoi(f[0])
			must(t, err)
			parent, err := strconv.Atoi(f[1])
			must(t, err)
			found = append(found, process{pid, parent, strings.Join(f[2:], " ")})
		}
		return found
	}
	connections := func() []process {
		t.Helper()
		var found []process
		for _, p := range processes() {
			if !strings.Contains(p.args, " --holder=") {
				found = append(found, p)
			}
		}
		return found
	}
	defer func() {
		remote(`rm -f "$HOME` + cacheDir + `/` + program + `"`)
	}()

	// The Remote's dialer: it keeps the process id of each ssh it starts, and
	// while shut starts none, as a program that is away.
	inner := SSH(to, p, SSHOptions{Holds: true, Log: func(line string) { t.Log(line) }})
	var (
		mu   sync.Mutex
		sshs []int
		shut atomic.Bool
	)
	dial := func(ctx context.Context) (sdk.Transport, error) {
		if shut.Load() {
			return nil, errors.New("the test keeps this program away")
		}
		tr, err := inner(ctx)
		if err == nil {
			mu.Lock()
			defer mu.Unlock()
			sshs = append(sshs, tr.(*sshTransport).s.proc.cmd.Process.Pid)
		}
		return tr, err
	}
	killSSH := func() {
		t.Helper()
		mu.Lock()
		defer mu.Unlock()
		must(t, syscall.Kill(sshs[len(sshs)-1], syscall.SIGKILL))
	}
	id := fmt.Sprintf("live-%d", os.Getpid())
	r, err := Dial(ctx, dial, ConnectOptions{Name: "test", Version: "v0", Hold: id})
	must(t, err)
	defer r.Close()
	if hold, ok := r.Hold(); !ok || hold.Found {
		t.Fatalf("the hold: %+v %v, want a new one", hold, ok)
	}
	root := r.Descriptor().Root
	holder := holderOf(t, r)
	// A failed run leaves no holder: its end is the end of all it holds.
	defer func() {
		if alive(holder) {
			if t.Failed() {
				t.Log(remote(`cat "$HOME` + cacheDir + `"/hold/*.log 2>&1; exit 0`))
				remote(fmt.Sprintf("kill %d", holder))
			}
		}
	}()
	// The connection's serve is a child of the connection, and the holder is
	// neither it nor in its session.
	if c := connections(); len(c) != 1 || c[0].pid == holder {
		t.Fatalf("connections %+v, holder %d", c, holder)
	}
	if got := remote(fmt.Sprintf("ps -o sid= -p %d", holder)); got != strconv.Itoa(holder) {
		t.Errorf("the holder's session is %s, not its own", got)
	}
	// Held work has none of what sshd gives the connection.
	env := "\n" + ran(t, r, "env")
	if strings.Contains(env, "\nSSH_") || !strings.Contains(env, "\nHOME=") {
		t.Errorf("the environment of held work:%s", env)
	}

	// lost waits until the Remote has noticed that c is lost, and back until
	// it has joined again after c. Each returns when it was.
	lost := func(c *conn) time.Time {
		t.Helper()
		until(t, "the connection is noticed lost", c.isLost)
		return time.Now()
	}
	back := func(c *conn) time.Time {
		t.Helper()
		until(t, "the Remote has joined again", func() bool {
			n := current(r)
			return n != nil && n != c && !n.isLost() && !down(r)
		})
		return time.Now()
	}

	const lines = 300
	// start is a background command that ends once release is called for it,
	// printing lines, and its process id on the remote.
	start := func(name string) (agenttool.Task, int) {
		t.Helper()
		file := fmt.Sprintf("wsmcp-live-%d-%s", os.Getpid(), name)
		task := startBackground(t, r, fmt.Sprintf(`echo $$ > %[1]s.pid; while [ ! -e %[1]s.go ]; do sleep 0.1; done; rm %[1]s.pid %[1]s.go; seq 1 %[2]d | sed s/^/%[3]s-line-/`, file, lines, name))
		var pid int
		until(t, name+" has written its process id", func() bool {
			pid, _ = strconv.Atoi(remote(fmt.Sprintf(`cat '%s/%s.pid' 2>/dev/null; exit 0`, root, file)))
			return pid > 1
		})
		return task, pid
	}
	release := func(name string) {
		t.Helper()
		remote(fmt.Sprintf(`touch '%s/wsmcp-live-%d-%s.go'`, root, os.Getpid(), name))
	}
	// whole reads the task's result, every line of it.
	whole := func(task agenttool.Task, name string) {
		t.Helper()
		st := finished(t, task)
		if st.Status != agenttool.TaskCompleted || st.Result == nil {
			t.Fatalf("%s ended %s (%v) %+v", name, st.Status, st.Err, st.Result)
		}
		for i := 1; i <= lines; i++ {
			if want := fmt.Sprintf("%s-line-%d\n", name, i); !strings.Contains(st.Result.Output.Text+"\n", want) {
				t.Fatalf("%s: no line %d in\n%s", name, i, st.Result.Output.Text)
			}
		}
	}
	// same says r is connected to the holder it started with, whose hold it
	// found, and that the command runs on in it.
	same := func(command int) {
		t.Helper()
		if !alive(holder) || !alive(command) {
			t.Fatalf("the holder runs %v, the command %v", alive(holder), alive(command))
		}
		if hold, ok := r.Hold(); !ok || !hold.Found {
			t.Errorf("the hold after joining again: %+v %v", hold, ok)
		}
		if got := holderOf(t, r); got != holder {
			t.Errorf("another holder, %d, not %d", got, holder)
		}
	}

	// The local ssh is killed.
	a, aPID := start("a")
	was := current(r)
	from := time.Now()
	killSSH()
	noticed := lost(was)
	joined := back(was)
	t.Logf("ssh client killed: noticed after %v, joined again after %v", noticed.Sub(from), joined.Sub(from))
	same(aPID)
	release("a")
	whole(a, "a")

	// The sshd process that serves the connection is killed on the remote.
	b, bPID := start("b")
	c := connections()
	if len(c) != 1 {
		t.Fatalf("connections %+v", c)
	}
	session := remote(fmt.Sprintf("ps -o args= -p %d", c[0].parent))
	if !strings.HasPrefix(session, "sshd") || !strings.Contains(session, "@") {
		t.Fatalf("the parent of the connection's serve is %q, not its sshd session", session)
	}
	was = current(r)
	from = time.Now()
	remote(fmt.Sprintf("kill -9 %d", c[0].parent))
	noticed = lost(was)
	joined = back(was)
	t.Logf("%q killed: noticed after %v, joined again after %v", session, noticed.Sub(from), joined.Sub(from))
	same(bPID)
	release("b")
	whole(b, "b")

	// A command ends while no program is connected.
	e, ePID := start("e")
	was = current(r)
	shut.Store(true)
	killSSH()
	lost(was)
	until(t, "no connection is left on the remote", func() bool { return len(connections()) == 0 })
	release("e")
	until(t, "the command ends with nobody connected", func() bool { return !alive(ePID) })
	time.Sleep(time.Second)
	from = time.Now()
	shut.Store(false)
	joined = back(was)
	t.Logf("away while the command ended: joined again %v after the remote could be dialed", joined.Sub(from))
	whole(e, "e")
	if e.ID() == a.ID() || e.ID() == b.ID() {
		t.Errorf("ids: %s %s %s", a.ID(), b.ID(), e.ID())
	}

	// The connection is lost for good, and another program, which has only the
	// record of a task, takes the hold.
	f, fPID := start("f")
	g, gPID := start("g") // still running when the hold is ended
	was = current(r)
	shut.Store(true)
	killSSH()
	lost(was)
	until(t, "no connection is left on the remote", func() bool { return len(connections()) == 0 })
	from = time.Now()
	next, err := Dial(ctx, SSH(to, p, SSHOptions{Holds: true}), ConnectOptions{Name: "test", Version: "v0", Hold: id})
	must(t, err)
	defer next.Close()
	t.Logf("a new program joined the hold in %v", time.Since(from))
	if hold, ok := next.Hold(); !ok || !hold.Found {
		t.Fatalf("the new program's hold: %+v %v", hold, ok)
	}
	found, err := resumeBackground(next, f)
	must(t, err)
	if found.ID() != f.ID() {
		t.Errorf("found %s, not %s", found.ID(), f.ID())
	}
	if !alive(fPID) || !alive(gPID) || holderOf(t, next) != holder {
		t.Fatalf("the commands or the holder did not stay")
	}
	release("f")
	whole(found, "f")
	// One that ended before the new program came is read by it too.
	earlier, err := resumeBackground(next, e)
	must(t, err)
	whole(earlier, "e")

	// Ending the hold ends the work and the holder.
	must(t, next.End(ctx))
	until(t, "the holder ends with its last hold", func() bool { return !alive(holder) })
	until(t, "the held command ends", func() bool { return !alive(gPID) })
	until(t, "no program of the test's is left on the remote", func() bool { return len(processes()) == 0 })
	if st, _ := g.State(ctx); st.Status == agenttool.TaskCompleted {
		t.Errorf("the task ended by End: %+v", st)
	}
	remote(fmt.Sprintf(`rm -f '%s'/wsmcp-live-%d-g.pid`, root, os.Getpid()))
}
