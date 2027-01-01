package connect

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agenttool"
	workspace "github.com/ChristopherDavenport/agentworkspace"

	"github.com/ChristopherDavenport/workspace-mcp/tools"
)

// selfProvision provisions this test binary, which main_test.go makes a
// workspace-mcp.
func selfProvision(t *testing.T) Provision {
	t.Helper()
	self, err := os.Executable()
	must(t, err)
	return Provision{File: self, Name: "workspace-mcp", Version: "v1.2.3"}
}

func target(t *testing.T, url string) SSHTarget {
	t.Helper()
	got, err := ParseSSH(url)
	must(t, err)
	return got
}

// dialSSH dials url on f, and closes what it gets at the test's end.
func dialSSH(t *testing.T, f *fakeRemote, url string, p Provision, o SSHOptions) (*Remote, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	r, err := Dial(ctx, SSH(target(t, url), p, o), ConnectOptions{Name: "test", Version: "v0"})
	if err == nil {
		t.Cleanup(func() { r.Close() })
	}
	return r, err
}

func callTool(t *testing.T, r *Remote, name, args string) string {
	t.Helper()
	res, err := r.Call(context.Background(), Call{Tool: name, Call: agenttool.Call{ID: name, Args: json.RawMessage(args)}})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return tools.Text(res)
}

// servePID is the process ID of the server, the parent of a process it
// started.
func servePID(t *testing.T, r *Remote) int {
	t.Helper()
	p := start(t, r, workspace.Command{Args: []string{"sh", "-c", "echo $PPID; exec sleep 1000"}})
	defer p.Close()
	return pidOf(t, p)
}

// A dial provisions the remote and serves its directory: a tool reads it, a
// process runs in it, and the end of the connection ends both ends.
func TestSSHServes(t *testing.T) {
	f := newFakeRemote(t)
	project := filepath.Join(f.home, "my project")
	must(t, os.Mkdir(project, 0o755))
	must(t, os.WriteFile(filepath.Join(project, "note.txt"), []byte("over ssh\n"), 0o644))
	o := f.options()
	o.Project, o.PassEnv = "my/project", []string{"WS_PASSED_TOKEN"}
	p := selfProvision(t)

	r, err := dialSSH(t, f, "ssh://box/~/my project", p, o)
	if err != nil {
		t.Fatal(err)
	}
	desc := r.Descriptor()
	if desc.Kind != workspace.KindLocal || desc.Host != "box" || desc.Root != project {
		t.Errorf("descriptor %+v", desc)
	}
	if r.Project() != "my/project" {
		t.Errorf("project %q", r.Project())
	}
	if got := callTool(t, r, "read", `{"path":"note.txt"}`); !strings.Contains(got, "over ssh") {
		t.Errorf("read: %q", got)
	}
	if got := callTool(t, r, "bash", `{"command":"pwd"}`); !strings.Contains(got, project) {
		t.Errorf("bash: %q", got)
	}
	pr := start(t, r, sleeper)
	pid := pidOf(t, pr)
	serve := servePID(t, r)
	calls := f.calls()
	if len(calls) != 3 {
		t.Errorf("%d ssh calls, want a probe, a copy and the server", len(calls))
	}
	checkCalls(t, calls)
	if last := calls[len(calls)-1]; !strings.Contains(last, "--host=box") || !strings.Contains(last, "--pass-env=WS_PASSED_TOKEN") {
		t.Errorf("the server's command: %s", last)
	}

	began := time.Now()
	if err := r.Close(); err != nil {
		t.Errorf("close: %v", err)
	}
	if took := time.Since(began); took > sshCloseGrace {
		t.Errorf("close took %v: the server did not end at the end of its input", took)
	}
	gone(t, pid)
	gone(t, serve)

	// A second dial copies nothing.
	f.reset()
	r2, err := dialSSH(t, f, "ssh://box/~/my project", p, o)
	if err != nil {
		t.Fatal(err)
	}
	if calls := f.calls(); len(calls) != 2 {
		t.Errorf("%d ssh calls, want a probe and the server:\n%s", len(calls), strings.Join(calls, "\n"))
	}
	r2.Close()
}

// The output of a command running on the other machine is read while it
// runs, and its result comes when it ends.
func TestSSHReadsARunningTasksOutput(t *testing.T) {
	f := newFakeRemote(t)
	project := filepath.Join(f.home, "project")
	must(t, os.Mkdir(project, 0o755))
	r, err := dialSSH(t, f, "ssh://box/~/project", selfProvision(t), f.options())
	if err != nil {
		t.Fatal(err)
	}
	readsItsOutputWhileItRuns(t, r, project)
}

// A redial runs the chosen program at once, and probes and copies again only
// when it is gone.
func TestSSHRedial(t *testing.T) {
	f := newFakeRemote(t)
	// A directory beside the home's configuration, which serve takes a
	// servers declaration for.
	must(t, os.Mkdir(filepath.Join(f.home, "project"), 0o755))
	r, err := dialSSH(t, f, "ssh://box/~/project", selfProvision(t), f.options())
	if err != nil {
		t.Fatal(err)
	}
	drop := func() {
		pid := servePID(t, r)
		f.reset()
		must(t, syscall.Kill(pid, syscall.SIGKILL))
		waitLost(t, r)
	}

	drop()
	callTool(t, r, "ls", `{}`)
	if calls := f.calls(); len(calls) != 1 || !strings.Contains(calls[0], "serve") {
		t.Errorf("a redial ran %d ssh calls, want the server alone:\n%s", len(calls), strings.Join(calls, "\n"))
	}

	drop()
	must(t, os.RemoveAll(filepath.Join(f.home, ".cache")))
	callTool(t, r, "ls", `{}`)
	calls := f.calls()
	if len(calls) != 4 {
		t.Fatalf("%d ssh calls, want the server, a probe, a copy and the server:\n%s", len(calls), strings.Join(calls, "\n"))
	}
	if names := f.cached(); len(names) != 1 {
		t.Errorf("the cache holds %v", names)
	}

	// A remote that now has a servers declaration is another executor.
	drop()
	declare(t, f, `{"servers":[{"name":"db","description":"d","command":"cat"}]}`)
	_, err = r.Facts(context.Background(), Call{Tool: "ls", Call: agenttool.Call{ID: "l", Args: json.RawMessage(`{}`)}})
	if !errors.Is(err, ErrChanged) || !strings.Contains(err.Error(), "declaration of its MCP servers changed") {
		t.Errorf("a redial that finds a servers declaration: %v", err)
	}
}

// A copy is checked before every run of it: one that changed after it was
// chosen is not run, and the next probe copies the file again.
func TestSSHChecksTheCopyAtEveryServe(t *testing.T) {
	f := newFakeRemote(t)
	ran := filepath.Join(f.dir, "ran")
	changed := []byte("#!/bin/sh\n: > '" + ran + "'\n")
	replace := func(path string) {
		// The server still running is the old file, which is not written over.
		must(t, os.Remove(path))
		must(t, os.WriteFile(path, changed, 0o700))
	}

	r, err := dialSSH(t, f, "ssh://box/~/", selfProvision(t), f.options())
	if err != nil {
		t.Fatal(err)
	}
	names := f.cached()
	if len(names) != 1 {
		t.Fatalf("the cache holds %v", names)
	}
	pid := servePID(t, r)
	replace(filepath.Join(f.cache(), names[0]))
	f.reset()
	must(t, syscall.Kill(pid, syscall.SIGKILL))
	waitLost(t, r)
	callTool(t, r, "ls", `{}`)
	if calls := f.calls(); len(calls) != 4 {
		t.Errorf("%d ssh calls, want the server, a probe, a copy and the server:\n%s", len(calls), strings.Join(calls, "\n"))
	}

	// What the serve that finds it says.
	d := dialer(f, "/~/", programFile(t, testProgram))
	c, err := d.resolve(context.Background())
	must(t, err)
	replace(c.program)
	_, err = d.serve(context.Background(), c)
	if !errors.Is(err, errProgramGone) || !strings.Contains(err.Error(), "the cached copy has changed") || !strings.Contains(err.Error(), "exit status 127") {
		t.Errorf("a serve of a changed copy: %v", err)
	}

	if _, err := os.Stat(ran); err == nil {
		t.Error("a changed copy was run")
	}
}

func declare(t *testing.T, f *fakeRemote, content string) {
	t.Helper()
	dir := filepath.Join(f.home, ".config", "workspace-mcp")
	must(t, os.MkdirAll(dir, 0o700))
	must(t, os.WriteFile(filepath.Join(dir, "servers.json"), []byte(content), 0o600))
}

// The remote's servers declaration is given to serve.
func TestSSHServersDeclaration(t *testing.T) {
	f := newFakeRemote(t)
	must(t, os.Mkdir(filepath.Join(f.home, "project"), 0o755))
	p := selfProvision(t)
	declare(t, f, `{"servers":[{"name":"db","description":"d","command":"cat"}]}`)
	r, err := dialSSH(t, f, "ssh://box/~/project", p, f.options())
	if err != nil {
		t.Fatal(err)
	}
	if r.ServersDigest() == "" {
		t.Error("no servers digest: the declaration was not given to serve")
	}
	servers, err := r.Servers(context.Background())
	if err != nil || len(servers) != 1 || servers[0].Name != "db" {
		t.Errorf("servers %v, %v", servers, err)
	}

	// serve refuses one it does not trust, and the dial says why.
	_, err = dialSSH(t, f, "ssh://box/~/", p, f.options())
	if err == nil || !strings.Contains(err.Error(), "outside the served directory") || !strings.Contains(err.Error(), "exit status 2") {
		t.Errorf("%v", err)
	}
}

// The login shell's noise before the server's first message is passed over.
func TestSSHNoise(t *testing.T) {
	f := newFakeRemote(t)
	f.set("banner", "Welcome\n{not json\n{\"a\":1}\n\nand no newline: ")
	r, err := dialSSH(t, f, "ssh://box/~/", selfProvision(t), f.options())
	if err != nil {
		t.Fatal(err)
	}
	callTool(t, r, "ls", `{}`)
}

// dialProgram dials a remote whose PATH holds a workspace-mcp that is the
// shell script body.
func dialProgram(t *testing.T, f *fakeRemote, url, body string) error {
	t.Helper()
	f.program("workspace-mcp", `[ "$1" = version ] && { echo workspace-mcp v1.2.3; exit 0; }`+"\n"+body)
	_, err := dialSSH(t, f, url, Provision{Name: "workspace-mcp", Version: "v1.2.3"}, f.options())
	return err
}

func TestSSHErrors(t *testing.T) {
	for _, tc := range []struct {
		name, refuse string
		want         []string
	}{
		{"unknown host key", "No ED25519 host key is known for box and you have requested strict checking.\nHost key verification failed.\n",
			[]string{"host key is not known", "ssh to it once (ssh -p 2222 me@box)", "Host key verification failed."}},
		{"changed host key", "@ WARNING: REMOTE HOST IDENTIFICATION HAS CHANGED! @\nHost key verification failed.\n",
			[]string{"is not the one ssh knows", "ssh-keygen -R"}},
		{"permission", "me@box: Permission denied (publickey,password).\n",
			[]string{"permission denied", "batch mode", "ssh agent", "Permission denied (publickey,password)."}},
		{"no host", "ssh: Could not resolve hostname box: Name or service not known\n",
			[]string{"host not found", "Name or service not known"}},
		{"refused", "ssh: connect to host box port 2222: Connection refused\n",
			[]string{"ssh failed", "Connection refused"}},
		{"control characters", "\x1b]0;owned\x07\x1b[31mboom\u202e\r\n",
			[]string{"standard error: ]0;owned[31mboom"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeRemote(t)
			f.set("refuse", tc.refuse)
			_, err := dialSSH(t, f, "ssh://me@box:2222/srv", selfProvision(t), f.options())
			if err == nil {
				t.Fatal("dialed")
			}
			for _, want := range append(tc.want, "ssh://me@box:2222/srv: ") {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("%v\nwant it to hold %q", err, want)
				}
			}
			if strings.ContainsAny(err.Error(), "\x1b\x07\r\u202e") {
				t.Errorf("control characters in %q", err)
			}
		})
	}

	// The same failures once the program is chosen, at a redial's serve.
	t.Run("after the probe", func(t *testing.T) {
		f := newFakeRemote(t)
		must(t, os.Mkdir(filepath.Join(f.home, "gone"), 0o755))
		dial := SSH(target(t, "ssh://box/~/gone"), selfProvision(t), f.options())
		r, err := Dial(context.Background(), dial, ConnectOptions{Name: "test", Version: "v0"})
		if err != nil {
			t.Fatal(err)
		}
		r.Close()
		check := func(want string) {
			t.Helper()
			_, err := Dial(context.Background(), dial, ConnectOptions{Name: "test", Version: "v0"})
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("%v\nwant it to hold %q", err, want)
			}
		}
		f.set("refuse", "me@box: Permission denied (publickey).\n")
		check("permission denied")
		f.unset("refuse")
		f.set("banner", strings.Repeat("noise\n", sshNoiseBound/6+1))
		check("more than 65536 bytes before answering")
		f.unset("banner")
		must(t, os.RemoveAll(filepath.Join(f.home, "gone")))
		check("there is no directory to serve")
	})

	for _, tc := range []struct{ name, body, want string }{
		{"the server fails", "echo 'workspace-mcp: it broke' >&2; exit 1", "the server ended before it answered: exit status 1; standard error: workspace-mcp: it broke"},
		{"the server says nothing", "exit 0", "the server ended before it answered: exit status 0"},
		{"too much before a message", "i=0; while [ $i -lt 7000 ]; do echo 0123456789; i=$((i+1)); done; sleep 30", "more than 65536 bytes before answering"},
		// A line that starts as a message does is read whole before it is
		// known to be none.
		{"a long line before a message", "printf '{%070000d' 0; exit 0", "more than 65536 bytes before answering"},
		{"cannot run", "exit 126", "the program is gone from the remote, or cannot be run there: ssh://box/~/: the server's program could not be run: exit status 126"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeRemote(t)
			f.grace = 200 * time.Millisecond
			err := dialProgram(t, f, "ssh://box/~/", tc.body)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("%v\nwant it to hold %q", err, tc.want)
			}
		})
	}

	t.Run("no local ssh", func(t *testing.T) {
		f := newFakeRemote(t)
		o := f.options()
		o.Program = filepath.Join(f.dir, "nothing")
		_, err := dialSSH(t, f, "ssh://box/srv", selfProvision(t), o)
		if err == nil || !strings.Contains(err.Error(), "nothing") {
			t.Errorf("%v", err)
		}
	})
}

// gatedReader gives what r holds once the gate opens.
type gatedReader struct {
	gate <-chan struct{}
	r    io.Reader
}

func (g gatedReader) Read(p []byte) (int, error) { <-g.gate; return g.r.Read(p) }

// failingWriter opens the gate some time after a write has failed.
type failingWriter struct {
	io.WriteCloser
	open func()
}

func (w failingWriter) Write(p []byte) (int, error) {
	n, err := w.WriteCloser.Write(p)
	if err != nil {
		time.AfterFunc(100*time.Millisecond, w.open)
	}
	return n, err
}

// A client that finds the server gone as it writes, before what the server said
// has been read, is told why all the same.
func TestSSHWriteFailsFirst(t *testing.T) {
	for _, tc := range []struct {
		name, body, want string
		held             bool // something else keeps the output open
	}{
		{name: "it failed", body: "echo 'it broke' >&2; exit 1", want: "the server ended before it answered: exit status 1; standard error: it broke"},
		{name: "it said too much", body: "printf '{%070000d' 0; exit 0", want: "more than 65536 bytes before answering"},
		{name: "its output is held", body: "sleep 5 2>/dev/null & echo 'it broke' >&2; exit 1", want: "exit status 1; standard error: it broke", held: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeRemote(t)
			f.grace = 200 * time.Millisecond
			f.program("workspace-mcp", `[ "$1" = version ] && { echo workspace-mcp v1.2.3; exit 0; }`+"\n"+tc.body)
			d := dialer(f, "/~/", Provision{Name: "workspace-mcp", Version: "v1.2.3"})
			tr, err := d.dial(context.Background())
			must(t, err)
			s := tr.(*sshTransport).s
			if !tc.held {
				said, err := io.ReadAll(s.r)
				must(t, err)
				gate := make(chan struct{})
				s.r = bufio.NewReader(gatedReader{gate, bytes.NewReader(said)})
				s.proc.stdin = failingWriter{s.proc.stdin, sync.OnceFunc(func() { close(gate) })}
			}
			<-s.proc.done
			_, err = Connect(context.Background(), tr, ConnectOptions{Name: "test", Version: "v0"})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("%v\nwant it to hold %q", err, tc.want)
			}
		})
	}
}

// The ssh on PATH is the one run when none is named.
func TestSSHFromThePath(t *testing.T) {
	f := newFakeRemote(t)
	t.Setenv("PATH", f.dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	o := f.options()
	o.Program = ""
	r, err := dialSSH(t, f, "ssh://box/~/", selfProvision(t), o)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.calls()) != 3 {
		t.Errorf("calls %q", f.calls())
	}
	r.Close()
}

// A dial whose context ends stops, and ends its ssh.
func TestSSHDialCanceled(t *testing.T) {
	for _, chosen := range []bool{false, true} {
		f := newFakeRemote(t)
		dial := SSH(target(t, "ssh://box/~/"), selfProvision(t), f.options())
		if chosen {
			tr, err := dial(context.Background())
			must(t, err)
			r, err := Connect(context.Background(), tr, ConnectOptions{Name: "test", Version: "v0"})
			must(t, err)
			r.Close()
		}
		// A login shell that hangs, saying where it is.
		hang := filepath.Join(f.dir, "hang")
		must(t, os.WriteFile(hang, []byte("#!/bin/sh\necho $$ > "+f.dir+"/pid\nexec sleep 100\n"), 0o700))
		f.set("shell", hang)
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		began := time.Now()
		_, err := dial(ctx)
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("chosen %v: %v", chosen, err)
		}
		if took := time.Since(began); took > 10*time.Second {
			t.Errorf("chosen %v: the dial took %v", chosen, took)
		}
		b, err := os.ReadFile(filepath.Join(f.dir, "pid"))
		must(t, err)
		pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
		must(t, err)
		gone(t, pid)
	}
}

// An ssh that does not exit at the end of its input is terminated, and one
// that ignores that is killed, with what it started.
func TestSSHCloseLadder(t *testing.T) {
	f := newFakeRemote(t)
	f.grace = 200 * time.Millisecond
	d := &sshDialer{t: target(t, "ssh://box/srv"), o: f.options()}
	for _, script := range []string{
		"sleep 100 & echo $!; wait",
		`trap "" TERM; sleep 100 & echo $!; wait`,
	} {
		p, err := d.start(script)
		must(t, err)
		var line [32]byte
		n, err := p.stdout.Read(line[:])
		must(t, err)
		pid, err := strconv.Atoi(strings.TrimSpace(string(line[:n])))
		must(t, err)
		if err := p.close(); err != nil {
			t.Error(err)
		}
		gone(t, p.cmd.Process.Pid)
		gone(t, pid)
	}
}

func TestSSHRefusesItsOptions(t *testing.T) {
	ok := SSHTarget{Host: "box", Path: "/srv"}
	p := Provision{Name: "workspace-mcp"}
	for _, tc := range []struct {
		t    SSHTarget
		p    Provision
		o    SSHOptions
		want string
	}{
		{t: SSHTarget{Host: "-box", Path: "/srv"}, p: p, want: "starts with -"},
		{t: ok, p: Provision{}, want: "the name"},
		{t: ok, p: p, o: SSHOptions{Project: "a'b"}, want: "project"},
		{t: ok, p: p, o: SSHOptions{PassEnv: []string{"A=b"}}, want: "not a variable name"},
		{t: ok, p: p, o: SSHOptions{PassEnv: []string{""}}, want: "not a variable name"},
		{t: ok, p: p, o: SSHOptions{Env: []string{"sekrit"}}, want: "not NAME=value"},
	} {
		tc.o.Program = "/nonexistent/ssh"
		_, err := SSH(tc.t, tc.p, tc.o)(context.Background())
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%v, want %q", err, tc.want)
		}
		if err != nil && strings.Contains(err.Error(), "sekrit") {
			t.Errorf("an environment entry is repeated: %v", err)
		}
	}
}

func TestSSHRefusesBadLanguageServerOptions(t *testing.T) {
	ok := SSHTarget{Host: "box", Path: "/srv"}
	p := Provision{Name: "workspace-mcp"}
	for _, tc := range []struct {
		o    SSHOptions
		want string
	}{
		{SSHOptions{LanguageServers: []string{"Go"}}, "not an ecosystem name"},
		{SSHOptions{LanguageServers: []string{"go;rm"}}, "not an ecosystem name"},
		{SSHOptions{LanguageServers: []string{"go,rust"}}, "not an ecosystem name"},
		{SSHOptions{LanguageServers: []string{""}}, "not an ecosystem name"},
		{SSHOptions{LanguageServers: []string{"go"}, LanguageServersMax: -1}, "negative"},
		{SSHOptions{LanguageServersMax: 2}, "no language server is"},
	} {
		tc.o.Program = "/nonexistent/ssh"
		_, err := SSH(ok, p, tc.o)(context.Background())
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%+v: %v, want %q", tc.o, err, tc.want)
		}
	}
}

// The serve script passes the language servers, and finds out a program that does
// not know the flag before it runs anything.
func TestSSHServeScriptLanguageServers(t *testing.T) {
	dir := t.TempDir()
	prog := func(name, help string) string {
		path := filepath.Join(dir, name)
		must(t, os.WriteFile(path, []byte("#!/bin/sh\ncase \"$*\" in\n*\"serve -h\") echo '"+help+"' >&2;;\n*) echo ran \"$@\";;\nesac\n"), 0o755))
		return path
	}
	newer := prog("new", "Usage of serve: -language-servers string -dir string")
	older := prog("old", "Usage of serve: -dir string")
	script := func(program string, o SSHOptions) (string, error) {
		d := &sshDialer{t: SSHTarget{Host: "box", Path: "/srv"}, p: Provision{Name: "workspace-mcp", Prefix: []string{"workspace-mcp"}}, o: o}
		return d.serveScript(&sshChosen{program: program, dir: dir})
	}
	run := func(s string) (string, int) {
		cmd := exec.Command("sh", "-c", s)
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir}
		out, err := cmd.CombinedOutput()
		code := 0
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		}
		return string(out), code
	}
	o := SSHOptions{LanguageServers: []string{"go", "rust"}, LanguageServersMax: 2}
	s, err := script(newer, o)
	if err != nil {
		t.Fatal(err)
	}
	if strings.ContainsAny(s, "!\\") {
		t.Errorf("the script has a ! or a backslash: %s", s)
	}
	out, code := run(s)
	if code != 0 || !strings.Contains(out, "ws-ready") || !strings.Contains(out, "--language-servers=go,rust") || !strings.Contains(out, "--language-servers-max=2") {
		t.Errorf("a program that serves language tools: exit %d, %q", code, out)
	}
	out, code = run(mustScript(t, script, older, o))
	if code != languageUnsupported || strings.Contains(out, "ws-ready") || strings.Contains(out, "ran ") || !strings.Contains(out, "does not serve language tools") {
		t.Errorf("a program that does not: exit %d, %q", code, out)
	}
	// With none asked for the older program is run as before, and told of nothing.
	s, err = script(older, SSHOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if out, code := run(s); code != 0 || strings.Contains(out, "language") || !strings.Contains(out, "ws-ready") {
		t.Errorf("no language servers: exit %d, %q", code, out)
	}
}

func mustScript(t *testing.T, script func(string, SSHOptions) (string, error), program string, o SSHOptions) string {
	t.Helper()
	s, err := script(program, o)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// A dial with language servers reaches a remote program that serves them.
func TestSSHServesLanguageTools(t *testing.T) {
	f := newFakeRemote(t)
	must(t, os.Mkdir(filepath.Join(f.home, "project"), 0o755))
	o := f.options()
	o.LanguageServers = []string{"go"}
	r, err := dialSSH(t, f, "ssh://box/~/project", selfProvision(t), o)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, s := range r.Sets() {
		if s.ID == "workspace-mcp/language" {
			found = true
		}
	}
	if !found {
		t.Errorf("the remote offers no language set: %v", r.Sets())
	}
}

func TestSSHRefusesBadChecksOptions(t *testing.T) {
	ok := SSHTarget{Host: "box", Path: "/srv"}
	p := Provision{Name: "workspace-mcp"}
	for _, tc := range []struct {
		o    SSHOptions
		want string
	}{
		{SSHOptions{EcosystemChecks: []string{"a b"}}, `"a b"`},
		{SSHOptions{EcosystemChecks: []string{"$(x)"}}, `"$(x)"`},
		{SSHOptions{EcosystemChecks: []string{"'"}}, `"'"`},
		{SSHOptions{EcosystemChecks: []string{"go;rm"}}, `"go;rm"`},
		{SSHOptions{EcosystemChecks: []string{"go\nrust"}}, `"go\nrust"`},
		{SSHOptions{EcosystemChecks: []string{"-go"}}, `"-go"`},
		{SSHOptions{EcosystemChecks: []string{"go,rust"}}, `"go,rust"`},
		{SSHOptions{EcosystemChecks: []string{""}}, `"" for checks`},
		{SSHOptions{Checks: "  "}, "must be an absolute path"},
		{SSHOptions{Checks: "-x"}, "must be an absolute path"},
		{SSHOptions{Checks: "checks.json"}, `"checks.json"`},
		{SSHOptions{Checks: "~/checks.json"}, `"~/checks.json"`},
		{SSHOptions{Checks: " /etc/x"}, `" /etc/x"`},
		{SSHOptions{Checks: "/etc/a\nb"}, "control character"},
		{SSHOptions{Checks: "/etc/a'b"}, `"/etc/a'b"`},
		{SSHOptions{Checks: "/etc/a\\b"}, `/etc/a\\b`},
		{SSHOptions{Checks: "/etc/a!b"}, `"/etc/a!b"`},
	} {
		tc.o.Program = "/nonexistent/ssh"
		_, err := SSH(ok, p, tc.o)(context.Background())
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%+v: %v, want %q", tc.o, err, tc.want)
		}
	}
}

// The serve script passes the checks flags exactly when they are set, quoted,
// and finds out a program without them only when they are asked for.
func TestSSHServeScriptChecks(t *testing.T) {
	dir := t.TempDir()
	prog := func(name, help string) string {
		path := filepath.Join(dir, name)
		must(t, os.WriteFile(path, []byte("#!/bin/sh\ncase \"$*\" in\n*\"serve -h\") echo '"+help+"' >&2;;\n*) echo ran \"$@\";;\nesac\n"), 0o755))
		return path
	}
	both := prog("both", "Usage of serve:\n  -checks string\n  -ecosystem-checks string\n  -dir string")
	onlyEco := prog("eco", "Usage of serve:\n  -ecosystem-checks string\n  -dir string")
	old := prog("old", "Usage of serve:\n  -dir string")
	script := func(program string, o SSHOptions) (string, error) {
		d := &sshDialer{t: SSHTarget{Host: "box", Path: "/srv"}, p: Provision{Name: "workspace-mcp", Prefix: []string{"workspace-mcp"}}, o: o}
		return d.serveScript(&sshChosen{program: program, dir: dir})
	}
	run := func(s string) (string, int) {
		cmd := exec.Command("sh", "-c", s)
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir}
		out, err := cmd.CombinedOutput()
		code := 0
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		}
		return string(out), code
	}
	for _, tc := range []struct {
		name     string
		program  string
		o        SSHOptions
		code     int
		contains []string
		absent   []string
	}{
		{"none, old program", old, SSHOptions{}, 0, []string{"ws-ready"}, []string{"checks"}},
		{"ecosystems", both, SSHOptions{EcosystemChecks: []string{"go", "rust"}}, 0, []string{"ws-ready", "--ecosystem-checks=go,rust"}, []string{"--checks"}},
		{"file with a space", both, SSHOptions{Checks: "/etc/my checks.json"}, 0, []string{"ws-ready", "--checks=/etc/my checks.json"}, []string{"--ecosystem-checks"}},
		{"file with shell syntax stays literal", both, SSHOptions{Checks: "/etc/$(x);y.json"}, 0, []string{"--checks=/etc/$(x);y.json"}, nil},
		{"both", both, SSHOptions{EcosystemChecks: []string{"all"}, Checks: "/etc/c.json"}, 0, []string{"--ecosystem-checks=all", "--checks=/etc/c.json"}, nil},
		{"ecosystems, old program", old, SSHOptions{EcosystemChecks: []string{"go"}}, checksUnsupported, []string{"no --ecosystem-checks flag"}, []string{"ws-ready", "ran "}},
		{"file, old program", old, SSHOptions{Checks: "/etc/c.json"}, checksUnsupported, []string{"no --checks flag"}, []string{"ws-ready", "ran "}},
		{"file, program with only ecosystem checks", onlyEco, SSHOptions{Checks: "/etc/c.json"}, checksUnsupported, []string{"no --checks flag"}, []string{"ws-ready"}},
		{"ecosystems, program with only ecosystem checks", onlyEco, SSHOptions{EcosystemChecks: []string{"go"}}, 0, []string{"ws-ready"}, nil},
		{"holds", prog("holds", "Usage of serve:\n  -holds\n  -dir string"), SSHOptions{Holds: true}, 0, []string{"ws-ready", "--holds"}, nil},
		{"holds, old program", old, SSHOptions{Holds: true}, holdsUnsupported, []string{"no --holds flag"}, []string{"ws-ready", "ran "}},
		{"no holds asked", old, SSHOptions{}, 0, []string{"ws-ready"}, []string{"--holds"}},
	} {
		s, err := script(tc.program, tc.o)
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		if strings.ContainsAny(s, "!\\") || strings.Contains(s, "\n") {
			t.Errorf("%s: the script has a !, a backslash or a newline: %s", tc.name, s)
		}
		out, code := run(s)
		if code != tc.code {
			t.Errorf("%s: exit %d, want %d: %q", tc.name, code, tc.code, out)
		}
		for _, w := range tc.contains {
			if !strings.Contains(out, w) {
				t.Errorf("%s: output lacks %q: %q", tc.name, w, out)
			}
		}
		for _, w := range tc.absent {
			if strings.Contains(out, w) {
				t.Errorf("%s: output has %q: %q", tc.name, w, out)
			}
		}
	}
}

// checkNames are the checks the remote's check_status lists.
func checkNames(t *testing.T, r *Remote) []string {
	t.Helper()
	var st struct {
		Checks []struct {
			Check string `json:"check"`
		} `json:"checks"`
	}
	text := callTool(t, r, "check_status", `{}`)
	if err := json.Unmarshal([]byte(text), &st); err != nil {
		t.Fatalf("check_status answered %q: %v", text, err)
	}
	var names []string
	for _, c := range st.Checks {
		names = append(names, c.Check)
	}
	return names
}

// A dial with ecosystem checks over a directory holding a go.mod reaches the
// remote's check set, with the Go module's derived checks.
func TestSSHServesEcosystemChecks(t *testing.T) {
	f := newFakeRemote(t)
	proj := filepath.Join(f.home, "project")
	must(t, os.Mkdir(proj, 0o755))
	for n, c := range map[string]string{"go.mod": "module example.test/x\n\ngo 1.22\n", "x.go": "package x\n", "x_test.go": "package x\n\nimport \"testing\"\n\nfunc TestX(t *testing.T) {}\n"} {
		must(t, os.WriteFile(filepath.Join(proj, n), []byte(c), 0o644))
	}
	for _, args := range [][]string{{"init", "-q"}, {"add", "."}, {"-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "-m", "i"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = proj
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	// The checks are offered only where go is on the remote's PATH; they are not run here.
	must(t, os.WriteFile(filepath.Join(f.bin, "go"), []byte("#!/bin/sh\nexit 0\n"), 0o755))
	o := f.options()
	o.EcosystemChecks = []string{"go"}
	r, err := dialSSH(t, f, "ssh://box/~/project", selfProvision(t), o)
	if err != nil {
		t.Fatal(err)
	}
	if names := checkNames(t, r); !slices.Contains(names, "go-test") {
		t.Errorf("the remote's checks are %v, want go-test among them", names)
	}
}

// A dial with a checks file of the remote's own, outside the served directory,
// reaches its check by name: the real serve -h meets the probe.
func TestSSHServesChecksFile(t *testing.T) {
	f := newFakeRemote(t)
	proj := filepath.Join(f.home, "project")
	must(t, os.Mkdir(proj, 0o755))
	file := filepath.Join(f.home, "checks.json")
	must(t, os.WriteFile(file, []byte(`{"checks":{"mine":{"description":"the remote's own","plan":{"run":[{"argv":["true"]}]}}}}`), 0o600))
	o := f.options()
	o.Checks = file
	r, err := dialSSH(t, f, "ssh://box/~/project", selfProvision(t), o)
	if err != nil {
		t.Fatal(err)
	}
	if names := checkNames(t, r); !slices.Contains(names, "mine") {
		t.Errorf("the remote's checks are %v, want mine among them", names)
	}
}
