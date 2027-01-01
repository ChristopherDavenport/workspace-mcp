//go:build unix

package main

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// asProgramEnv, set in the environment of a child process the tests start,
// makes the test binary run the program rather than its tests, so a test can
// start workspace-mcp as a process of its own and send it signals.
const asProgramEnv = "WORKSPACE_MCP_RUN_AS_PROGRAM"

func TestMain(m *testing.M) {
	// A holder (serve --holds) has no variable of the process that started it but
	// the user's own, so it is known by its words.
	holder := len(os.Args) == 3 && os.Args[1] == "serve" && strings.HasPrefix(os.Args[2], "--holder=")
	if os.Getenv(asProgramEnv) != "" || holder {
		os.Exit(run(os.Args))
	}
	os.Exit(m.Run())
}

// programWait bounds how long a signal test waits for the program to end.
// A stop ends a call's command on the ladder (SIGINT, SIGTERM, SIGKILL, two
// seconds apart) and the workspace then waits up to two seconds more on its
// output, so a program ends well inside this bound when it is not stuck.
const programWait = 10 * time.Second

// program is workspace-mcp running as a process of the test.
type program struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser // held open by the test; serve reads it until it is closed
	stdout bytes.Buffer
	stderr bytes.Buffer
	done   chan struct{} // closed once Wait has returned, after which err is set
	err    error         // Wait's result
}

// startProgram runs the program with args in dir, in a process group of its
// own. The cleanup ends that group and waits for the program, so a test that
// fails leaves no process behind.
func startProgram(t *testing.T, dir string, args ...string) *program {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	p := &program{done: make(chan struct{})}
	p.cmd = exec.Command(self, args...)
	p.cmd.Dir = dir
	p.cmd.Env = append(os.Environ(), asProgramEnv+"=1")
	p.cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	p.cmd.Stdout = &p.stdout
	p.cmd.Stderr = &p.stderr
	if p.stdin, err = p.cmd.StdinPipe(); err != nil {
		t.Fatal(err)
	}
	if err := p.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		p.err = p.cmd.Wait()
		close(p.done)
	}()
	t.Cleanup(func() {
		p.stdin.Close()
		syscall.Kill(-p.cmd.Process.Pid, syscall.SIGKILL)
		select {
		case <-p.done:
		case <-time.After(programWait):
			t.Error("the program did not end after it was killed")
		}
	})
	return p
}

// send sends the signals one after another, gap apart, to the program.
func (p *program) send(t *testing.T, gap time.Duration, sigs ...os.Signal) {
	t.Helper()
	for i, sig := range sigs {
		if i > 0 {
			time.Sleep(gap)
		}
		if err := p.cmd.Process.Signal(sig); err != nil {
			t.Fatalf("sending %v: %v", sig, err)
		}
	}
}

// waitExit waits for the program to end and returns Wait's result. The test
// fails if the program has not ended within programWait.
func (p *program) waitExit(t *testing.T) error {
	t.Helper()
	select {
	case <-p.done:
		return p.err
	case <-time.After(programWait):
		t.Fatalf("the program did not end within %v of the signal", programWait)
		return nil
	}
}

// killAtEnd ends process pid when the test ends, if it is still running, so
// that a command the test left behind does not outlive it.
func killAtEnd(t *testing.T, pid int) {
	t.Cleanup(func() { syscall.Kill(pid, syscall.SIGKILL) })
}

// TestASignalEndsACallAndTheCommandItStarted: a stop signal to the command
// line ends the bash call it runs, and the command ends with it, even when
// the command ignores SIGINT and SIGTERM. The ladder reaches SIGKILL, so a
// second SIGTERM sent while the ladder is climbing must not end the program
// before the command is gone.
func TestASignalEndsACallAndTheCommandItStarted(t *testing.T) {
	ignores := "trap '' INT TERM; echo $$ > pid; sleep 30"
	plain := "echo $$ > pid; exec sleep 30"
	for _, tc := range []struct {
		name    string
		command string
		gap     time.Duration // between the signals
		sigs    []os.Signal
	}{
		{"SIGTERM once, the command ignores INT and TERM", ignores, 0, []os.Signal{syscall.SIGTERM}},
		{"SIGTERM, then a second SIGTERM 0.3s later", ignores, 300 * time.Millisecond, []os.Signal{syscall.SIGTERM, syscall.SIGTERM}},
		{"SIGHUP once", plain, 0, []os.Signal{syscall.SIGHUP}},
		{"SIGQUIT once", plain, 0, []os.Signal{syscall.SIGQUIT}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			p := startProgram(t, dir, "bash", "--command", tc.command)
			pid := pidWritten(t, filepath.Join(dir, "pid"))
			killAtEnd(t, pid)
			p.send(t, tc.gap, tc.sigs...)
			p.waitExit(t)
			if !processEnded(t, pid) {
				t.Errorf("process %d still running after the program ended", pid)
			}
		})
	}
}

// TestANohupIgnoredSighupDoesNotStopTheProgram: a program started with SIGHUP
// ignored, as nohup starts one, keeps its call running when SIGHUP comes, and
// a stop signal still ends it. The test ignores SIGHUP itself while it starts
// the program, so the child inherits the ignore, and resets it after.
func TestANohupIgnoredSighupDoesNotStopTheProgram(t *testing.T) {
	dir := t.TempDir()
	signal.Ignore(syscall.SIGHUP)
	p := startProgram(t, dir, "bash", "--command", "echo $$ > pid; exec sleep 30")
	signal.Reset(syscall.SIGHUP)
	pid := pidWritten(t, filepath.Join(dir, "pid"))
	killAtEnd(t, pid)
	p.send(t, 0, syscall.SIGHUP)
	select {
	case <-p.done:
		t.Fatalf("the program ended on SIGHUP although it was started with SIGHUP ignored (stderr %q)", p.stderr.String())
	case <-time.After(time.Second):
	}
	p.send(t, 0, syscall.SIGTERM)
	p.waitExit(t)
	if !processEnded(t, pid) {
		t.Errorf("process %d still running after the program ended", pid)
	}
}

// TestServeEndsItsCallsOnTwoSigterms: serve, given an MCP initialize and a
// bash call on its standard input, ends the call's command when it gets two
// SIGTERMs 0.3s apart, and exits with status 0 with the command gone.
func TestServeEndsItsCallsOnTwoSigterms(t *testing.T) {
	dir := t.TempDir()
	p := startProgram(t, dir, "serve", "--dir", dir)
	const command = "trap '' INT TERM; echo $$ > pid; sleep 30"
	for _, line := range []string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"bash","arguments":{"command":"` + command + `"}}}`,
	} {
		if _, err := io.WriteString(p.stdin, line+"\n"); err != nil {
			t.Fatal(err)
		}
	}
	pid := pidWritten(t, filepath.Join(dir, "pid"))
	killAtEnd(t, pid)
	p.send(t, 300*time.Millisecond, syscall.SIGTERM, syscall.SIGTERM)
	if err := p.waitExit(t); err != nil {
		t.Errorf("serve exited with %v, want status 0 (stderr %q)", err, p.stderr.String())
	}
	if !processEnded(t, pid) {
		t.Errorf("process %d still running after serve ended", pid)
	}
}
