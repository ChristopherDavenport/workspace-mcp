package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agenttool"
	workspace "github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/toolbundle"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/connect"
)

// wait bounds every wait a test makes on the server.
const wait = 10 * time.Second

// serving is a workspace-mcp serve running in this process over a pair of
// pipes, and a client connected to it.
type serving struct {
	ctx    context.Context // ends with the test, bounding the client's requests
	r      *connect.Remote
	stop   context.CancelFunc // ends the server's context, as a stop signal does
	hangUp func()             // closes the client's pipes, which ends its reads
	done   chan struct{}      // closed once serve has returned
	code   int                // serve's status, read after done
	stderr *bytes.Buffer      // read only after done
}

// startServer runs serve with args over pipes, and connects a client to it.
// The cleanup closes the client, which ends the server.
func startServer(t *testing.T, args ...string) *serving {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	t.Cleanup(cancel)
	serverIn, clientOut := io.Pipe()
	clientIn, serverOut := io.Pipe()
	srvCtx, stop := context.WithCancel(context.Background())
	hangUp := func() {
		clientOut.Close()
		clientIn.Close()
	}
	s := &serving{ctx: ctx, stop: stop, hangUp: hangUp, done: make(chan struct{}), stderr: &bytes.Buffer{}}
	go func() {
		s.code = serve(srvCtx, args, serverIn, serverOut, s.stderr)
		close(s.done)
	}()
	t.Cleanup(func() {
		if s.r != nil {
			s.r.Close()
		}
		hangUp()
		stop()
		select {
		case <-s.done:
		case <-time.After(wait):
			t.Error("the server did not end")
		}
	})
	r, err := connect.Connect(ctx, &sdk.IOTransport{Reader: clientIn, Writer: clientOut}, connect.ConnectOptions{Name: "test", Version: "1"})
	if err != nil {
		t.Fatal(err)
	}
	s.r = r
	return s
}

// TestServeListsTheStandardToolsInOrder: a client sees the standard set,
// in the order the set lists them.
func TestServeListsTheStandardToolsInOrder(t *testing.T) {
	s := startServer(t, "--dir", t.TempDir())
	tools, err := s.r.Tools(s.ctx)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tl := range tools {
		names = append(names, tl.Name())
	}
	want := []string{"read", "write", "edit", "glob", "grep", "ls", "bash", "background"}
	if !slices.Equal(names, want) {
		t.Errorf("tools %v, want %v", names, want)
	}
}

// TestServeWritesAndReadsInItsDirectory: a write makes the file in the
// directory, and a read of it returns what was written.
func TestServeWritesAndReadsInItsDirectory(t *testing.T) {
	dir := t.TempDir()
	s := startServer(t, "--dir", dir)
	args, err := json.Marshal(map[string]string{"path": "notes.txt", "content": "hello\n"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.r.Call(s.ctx, connect.Call{Tool: "write", Call: agenttool.Call{ID: "w", Args: args}}); err != nil {
		t.Fatalf("write: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "notes.txt")); err != nil || string(b) != "hello\n" {
		t.Errorf("the file on disk: %q, %v", b, err)
	}
	args, err = json.Marshal(map[string]string{"path": "notes.txt"})
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.r.Call(s.ctx, connect.Call{Tool: "read", Call: agenttool.Call{ID: "r", Args: args}})
	if err != nil || !strings.Contains(res.Output.String(), "hello") {
		t.Errorf("read: %q, %v", res.Output.String(), err)
	}
}

// TestServeRefusesAProcessStartWithoutProcesses: a server started without
// --processes offers no process methods, so a client's start is refused as
// unsupported.
func TestServeRefusesAProcessStartWithoutProcesses(t *testing.T) {
	s := startServer(t, "--dir", t.TempDir())
	if _, err := s.r.Start(s.ctx, workspace.Command{Args: []string{"true"}}); !errors.Is(err, errors.ErrUnsupported) {
		t.Errorf("start without --processes: %v, want an unsupported error", err)
	}
}

// TestServeOffersItsDirectoryAndItsVersion: the workspace the client is
// told of is the directory served, a local one, and the server names
// itself with the version this binary reports.
func TestServeOffersItsDirectoryAndItsVersion(t *testing.T) {
	dir := t.TempDir()
	want, err := filepath.Abs(dir)
	if err != nil {
		t.Fatal(err)
	}
	s := startServer(t, "--dir", dir)
	if d := s.r.Descriptor(); d.Kind != workspace.KindLocal || d.Root != want {
		t.Errorf("descriptor %+v, want kind %q and root %q", d, workspace.KindLocal, want)
	}
	if name, v := s.r.Server(); name != "workspace-mcp" || v != version() {
		t.Errorf("server %q %q, want workspace-mcp %q", name, v, version())
	}
}

// TestServeEndsARunningCallWhenItsContextEnds: a stop signal ends a call the
// server is running, as a client's hang-up does: the command the call started
// is ended, and serve returns with status 0, without the client hanging up.
func TestServeEndsARunningCallWhenItsContextEnds(t *testing.T) {
	dir := t.TempDir()
	s := startServer(t, "--dir", dir)
	args, err := json.Marshal(map[string]string{"command": "echo $$ > pid; exec sleep 30"})
	if err != nil {
		t.Fatal(err)
	}
	call := make(chan error, 1)
	go func() {
		_, err := s.r.Call(s.ctx, connect.Call{Tool: "bash", Call: agenttool.Call{ID: "b", Args: args}})
		call <- err
	}()
	pid := pidWritten(t, filepath.Join(dir, "pid"))
	s.stop()
	select {
	case <-s.done:
	case <-time.After(wait):
		t.Fatal("serve did not end when its context did")
	}
	if s.code != 0 {
		t.Errorf("exit %d after the context ended, want 0 (stderr %q)", s.code, s.stderr.String())
	}
	// serve's standard output stays open for the process's end, as it does
	// in the process, so the client's pending call is ended here as its
	// pipes would be by the process's exit.
	s.hangUp()
	select {
	case <-call:
	case <-time.After(wait):
		t.Error("the call did not return")
	}
	if !processEnded(t, pid) {
		t.Errorf("process %d still running after serve ended", pid)
	}
}

// pidWritten waits for the file at path to hold a process id, and returns it.
func pidWritten(t *testing.T, path string) int {
	t.Helper()
	deadline := time.Now().Add(wait)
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
// within wait. A command's wait reaps the process, so it is gone, not a
// zombie, once it has ended.
func processEnded(t *testing.T, pid int) bool {
	t.Helper()
	deadline := time.Now().Add(wait)
	for syscall.Kill(pid, 0) == nil {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
	return true
}

// TestServeEndsWhenItsContextEnds: the signal's end is a clean exit, not a
// failure, and it comes without the client hanging up.
func TestServeEndsWhenItsContextEnds(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	serverIn, clientOut := io.Pipe()
	defer clientOut.Close()
	clientIn, serverOut := io.Pipe()
	defer clientIn.Close()
	exit := make(chan int, 1)
	go func() {
		exit <- serve(ctx, []string{"--dir", t.TempDir()}, serverIn, serverOut, io.Discard)
	}()
	cancel()
	select {
	case code := <-exit:
		if code != 0 {
			t.Errorf("exit %d after the context ended, want 0", code)
		}
	case <-time.After(wait):
		t.Fatal("the server did not end when its context did")
	}
}

// TestServeCommandArgumentsAndExitStatus: the serve command, which the
// bundle runs with the words after its name, refuses bad arguments with
// the status each returns, and a missing directory is a failure to serve.
func TestServeCommandArgumentsAndExitStatus(t *testing.T) {
	for _, tc := range []struct {
		name   string
		args   []string
		code   int
		stderr string // must be in the standard error
	}{
		{"with an argument", []string{"extra"}, 2, `unexpected argument "extra"`},
		{"with a negative limit", []string{"--max-read", "-1"}, 2, "is negative"},
		{"with an unknown flag", []string{"--nope"}, 2, "flag provided but not defined"},
		{"in a missing directory", []string{"--dir", filepath.Join(t.TempDir(), "missing")}, 1, "no such file"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stderr bytes.Buffer
			p := toolbundle.Program{Stdin: strings.NewReader(""), Stdout: io.Discard, Stderr: &stderr}
			code := serveCommand().Run(context.Background(), p, tc.args)
			if code != tc.code {
				t.Errorf("exit %d, want %d (stderr %q)", code, tc.code, stderr.String())
			}
			if !strings.Contains(stderr.String(), tc.stderr) {
				t.Errorf("stderr %q, want it to hold %q", stderr.String(), tc.stderr)
			}
		})
	}
}

// TestUsageAlsoNamesServeAndExportSkill: the usage toolbundle prints lists the
// tools and not serve or export-skill, so help with no tool, and no command at
// all, add a line that names them: to standard output for help, and to
// standard error with the usage's status 2 when there is no command.
func TestUsageAlsoNamesServeAndExportSkill(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		code int
		out  bool // the line is on standard output, not standard error
	}{
		{"help", []string{"workspace-mcp", "help"}, 0, true},
		{"no arguments", []string{"workspace-mcp"}, 2, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stdout, stderr, code := captureOutput(t, func() int { return run(tc.args) })
			if code != tc.code {
				t.Errorf("exit %d, want %d (stderr %q)", code, tc.code, stderr)
			}
			got := stderr
			if tc.out {
				got = stdout
			}
			if !strings.Contains(got, commandsLine) {
				t.Errorf("the usage does not name serve and export-skill: stdout %q, stderr %q", stdout, stderr)
			}
		})
	}
}

// captureOutput runs f with the process's standard output and standard error
// as files, and returns what f wrote to each and f's result.
func captureOutput(t *testing.T, f func() int) (stdout, stderr string, code int) {
	t.Helper()
	dir := t.TempDir()
	outPath, errPath := filepath.Join(dir, "stdout"), filepath.Join(dir, "stderr")
	outF, err := os.Create(outPath)
	if err != nil {
		t.Fatal(err)
	}
	defer outF.Close()
	errF, err := os.Create(errPath)
	if err != nil {
		t.Fatal(err)
	}
	defer errF.Close()
	savedOut, savedErr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = outF, errF
	code = f()
	os.Stdout, os.Stderr = savedOut, savedErr
	if err := outF.Close(); err != nil {
		t.Fatal(err)
	}
	if err := errF.Close(); err != nil {
		t.Fatal(err)
	}
	o, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	e, err := os.ReadFile(errPath)
	if err != nil {
		t.Fatal(err)
	}
	return string(o), string(e), code
}

// TestServeCommandIsNamedServe: the bundle's command that serves is named
// serve, the word a host's configuration runs.
func TestServeCommandIsNamedServe(t *testing.T) {
	if got := serveCommand().Name; got != "serve" {
		t.Errorf("command named %q, want serve", got)
	}
}
