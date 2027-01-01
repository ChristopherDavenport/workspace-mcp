package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ChristopherDavenport/toolbundle"
)

// wait bounds every wait a test makes on the server.
const wait = 10 * time.Second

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

// TestBridgeCommandIsNamedBridge: the bundle's command that relays is named bridge.
func TestBridgeCommandIsNamedBridge(t *testing.T) {
	if got := bridgeCommand().Name; got != "bridge" {
		t.Errorf("command named %q, want bridge", got)
	}
}

// TestBoxCommandIsNamedBox: the bundle's command that serves a box is named box.
func TestBoxCommandIsNamedBox(t *testing.T) {
	if got := boxCommand().Name; got != "box" {
		t.Errorf("command named %q, want box", got)
	}
}
