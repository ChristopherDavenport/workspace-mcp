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
	"strings"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agenttool"
	workspace "github.com/ChristopherDavenport/agentworkspace"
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
	exit   chan int      // the status run returned, once it has
	stderr *bytes.Buffer // read only after exit
}

// startServer runs run with serve and args over pipes, and connects a
// client to it. The cleanup closes the client, which ends the server.
func startServer(t *testing.T, args ...string) *serving {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	t.Cleanup(cancel)
	serverIn, clientOut := io.Pipe()
	clientIn, serverOut := io.Pipe()
	srvCtx, stop := context.WithCancel(context.Background())
	s := &serving{ctx: ctx, exit: make(chan int, 1), stderr: &bytes.Buffer{}}
	go func() {
		s.exit <- run(srvCtx, append([]string{"serve"}, args...), serverIn, serverOut, s.stderr)
	}()
	t.Cleanup(func() {
		if s.r != nil {
			s.r.Close()
		}
		clientOut.Close()
		clientIn.Close()
		stop()
		select {
		case <-s.exit:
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
		exit <- run(ctx, []string{"serve", "--dir", t.TempDir()}, serverIn, serverOut, io.Discard)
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

// TestRunUsageAndExitStatus: the usage, the version and the refusals of
// the arguments, with the status each returns.
func TestRunUsageAndExitStatus(t *testing.T) {
	for _, tc := range []struct {
		name   string
		args   []string
		code   int
		stdout string // must equal the standard output
		stderr string // must be in the standard error
	}{
		{"no arguments", nil, 2, "", "usage: workspace-mcp"},
		{"unknown command", []string{"frobnicate"}, 2, "", `unknown command "frobnicate"`},
		{"help", []string{"help"}, 0, "", "usage: workspace-mcp"},
		{"version", []string{"version"}, 0, version() + "\n", ""},
		{"version with an argument", []string{"version", "x"}, 2, "", "takes no arguments"},
		{"serve with an argument", []string{"serve", "extra"}, 2, "", `unexpected argument "extra"`},
		{"serve with a negative limit", []string{"serve", "--max-read", "-1"}, 2, "", "is negative"},
		{"serve with an unknown flag", []string{"serve", "--nope"}, 2, "", "flag provided but not defined"},
		{"serve in a missing directory", []string{"serve", "--dir", filepath.Join(t.TempDir(), "missing")}, 1, "", "no such file"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := run(context.Background(), tc.args, strings.NewReader(""), &stdout, &stderr)
			if code != tc.code {
				t.Errorf("exit %d, want %d (stderr %q)", code, tc.code, stderr.String())
			}
			if stdout.String() != tc.stdout {
				t.Errorf("stdout %q, want %q", stdout.String(), tc.stdout)
			}
			if !strings.Contains(stderr.String(), tc.stderr) {
				t.Errorf("stderr %q, want it to hold %q", stderr.String(), tc.stderr)
			}
		})
	}
}
