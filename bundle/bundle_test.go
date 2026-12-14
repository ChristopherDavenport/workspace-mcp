package bundle

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ChristopherDavenport/toolbundle"
)

// standard is the standard bundle over dir, with its workspace closed when
// the test ends.
func standard(t *testing.T, dir string) toolbundle.Bundle {
	t.Helper()
	b, ws, err := Standard(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ws.Close() })
	return b
}

// runCLI runs b's program with args, as toolbundle.Main runs it from the
// command line, and returns what it wrote to standard output and standard
// error, and its exit status. Main takes the process's own streams, so
// they are files for the call and restored after it. The tests that use
// it do not run in parallel.
func runCLI(t *testing.T, b toolbundle.Bundle, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	return runCLIWith(context.Background(), t, b, args...)
}

// runCLIWith is runCLI with ctx as the program's context, which a stop
// signal ends.
func runCLIWith(ctx context.Context, t *testing.T, b toolbundle.Bundle, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	dir := t.TempDir()
	in, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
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

	savedIn, savedOut, savedErr := os.Stdin, os.Stdout, os.Stderr
	os.Stdin, os.Stdout, os.Stderr = in, outF, errF
	code = toolbundle.Main(ctx, b, append([]string{Name}, args...))
	os.Stdin, os.Stdout, os.Stderr = savedIn, savedOut, savedErr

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

// writeFile makes name under dir with content, for a call to read.
func writeFile(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestCallsRunTheToolsAsCommands: each standard tool runs as a command of
// the program, with the status and the output a call gives, over a
// directory that holds notes.txt.
func TestCallsRunTheToolsAsCommands(t *testing.T) {
	for _, tc := range []struct {
		name   string
		args   []string
		code   int
		stdout string // must be in the standard output
		stderr string // must be in the standard error
	}{
		{"read a file", []string{"read", "--path", "notes.txt"}, 0, "hello", ""},
		{"search with grep", []string{"grep", "--pattern", "world"}, 0, "notes.txt:2:world", ""},
		{"list with ls", []string{"ls"}, 0, "notes.txt", ""},
		{"match with glob", []string{"glob", "--pattern", "*.txt"}, 0, "notes.txt", ""},
		{"run bash without a stamp", []string{"bash", "--command", "cat notes.txt"}, 0, "hello", ""},
		{"background is absent", []string{"background", "--command", "true"}, 2, "", `unknown command "background"`},
		{"an unknown tool", []string{"frobnicate"}, 2, "", `unknown command "frobnicate"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeFile(t, dir, "notes.txt", "hello\nworld\n")
			stdout, stderr, code := runCLI(t, standard(t, dir), tc.args...)
			if code != tc.code {
				t.Errorf("exit %d, want %d (stderr %q)", code, tc.code, stderr)
			}
			if !strings.Contains(stdout, tc.stdout) {
				t.Errorf("stdout %q, want it to hold %q", stdout, tc.stdout)
			}
			if !strings.Contains(stderr, tc.stderr) {
				t.Errorf("stderr %q, want it to hold %q", stderr, tc.stderr)
			}
		})
	}
}

// TestABashCallPrintsItsOutputOnce: a bash call's output is its result, which
// the command line writes to standard output once. The progress the call
// reports while it runs is not written to standard error as well.
func TestABashCallPrintsItsOutputOnce(t *testing.T) {
	stdout, stderr, code := runCLI(t, standard(t, t.TempDir()), "bash", "--command", "echo hi")
	if code != 0 {
		t.Fatalf("exit %d, stderr %q", code, stderr)
	}
	if n := strings.Count(stdout, "hi"); n != 1 {
		t.Errorf("stdout %q holds the output %d times, want once", stdout, n)
	}
	if strings.Contains(stderr, "hi") {
		t.Errorf("stderr %q repeats the output", stderr)
	}
}

// TestWriteAndEditChangeTheFile: write makes a file in the directory and
// edit replaces the one occurrence it is given, both through the command
// line, with what is on disk afterwards.
func TestWriteAndEditChangeTheFile(t *testing.T) {
	dir := t.TempDir()
	b := standard(t, dir)
	if _, stderr, code := runCLI(t, b, "write", "--path", "made.txt", "--content", "hello\n"); code != 0 {
		t.Fatalf("write: exit %d, stderr %q", code, stderr)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "made.txt")); err != nil || string(got) != "hello\n" {
		t.Fatalf("made.txt on disk: %q, %v", got, err)
	}
	if _, stderr, code := runCLI(t, b, "edit", "--path", "made.txt", "--old_string", "hello", "--new_string", "bye"); code != 0 {
		t.Fatalf("edit: exit %d, stderr %q", code, stderr)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "made.txt")); err != nil || string(got) != "bye\n" {
		t.Errorf("made.txt after edit: %q, %v", got, err)
	}
}

// TestHelpAndSkillNameEachToolButNoBackground: the usage names each tool
// of the standard set and not background, and so does the skill export
// writes, which pre-approves nothing.
func TestHelpAndSkillNameEachToolButNoBackground(t *testing.T) {
	tools := []string{"read", "write", "edit", "glob", "grep", "ls", "bash"}
	dir := t.TempDir()
	b := standard(t, dir)

	help, _, code := runCLI(t, b, "help")
	if code != 0 {
		t.Fatalf("help: exit %d", code)
	}
	for _, name := range tools {
		if !strings.Contains(help, name) {
			t.Errorf("help does not name %s:\n%s", name, help)
		}
	}
	if strings.Contains(help, "background") {
		t.Errorf("help names background:\n%s", help)
	}

	out := t.TempDir()
	stdout, stderr, code := runCLI(t, b, "export-skill", out)
	if code != 0 {
		t.Fatalf("export-skill: exit %d, stderr %q", code, stderr)
	}
	if !strings.Contains(stdout, "no command is pre-approved") {
		t.Errorf("export-skill did not say nothing is pre-approved: %q", stdout)
	}
	data, err := os.ReadFile(filepath.Join(out, Name, "SKILL.md"))
	if err != nil {
		t.Fatal(err)
	}
	skill := string(data)
	for _, name := range tools {
		if !strings.Contains(skill, Name+" "+name) {
			t.Errorf("the skill does not name the %s command", name)
		}
	}
	if !strings.Contains(skill, "There is no background tool") {
		t.Errorf("the skill does not say background is absent:\n%s", skill)
	}
	if strings.Contains(skill, Name+" background") {
		t.Errorf("the skill names a background command")
	}
	if strings.Contains(skill, "allowed-tools") || strings.Contains(skill, "Bash(") {
		t.Errorf("the skill pre-approves a command:\n%s", skill)
	}
}

// TestTheSkillSaysAProcessEndsWithItsCall: each call is its own process, so
// the skill says that what a bash call leaves running is killed when the call
// returns, and that a server is not started with &. The bash section shows
// the description the tool was built with.
func TestTheSkillSaysAProcessEndsWithItsCall(t *testing.T) {
	out := t.TempDir()
	if _, stderr, code := runCLI(t, standard(t, t.TempDir()), "export-skill", out); code != 0 {
		t.Fatalf("export-skill: exit %d, stderr %q", code, stderr)
	}
	data, err := os.ReadFile(filepath.Join(out, Name, "SKILL.md"))
	if err != nil {
		t.Fatal(err)
	}
	skill := string(data)
	for _, want := range []string{
		"A command's processes end when the call returns",
		"anything it leaves running, including a job started with `&`, is killed",
		"use setsid or nohup to escape that",
		"do not start servers with `&`",
	} {
		if !strings.Contains(skill, want) {
			t.Errorf("the skill does not say %q:\n%s", want, skill)
		}
	}
}

// TestFactsSayWhatACallWouldTouch: the facts command answers, as JSON and
// without running the call, what a read of a file would touch.
func TestFactsSayWhatACallWouldTouch(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "notes.txt", "hello\n")
	stdout, stderr, code := runCLI(t, standard(t, dir), "facts", "read", "--path", "notes.txt")
	if code != 0 {
		t.Fatalf("facts: exit %d, stderr %q", code, stderr)
	}
	for _, want := range []string{`"path":"notes.txt"`, `"replay"`} {
		if !strings.Contains(stdout, want) {
			t.Errorf("facts %q, want it to hold %s", stdout, want)
		}
	}
}

// TestABashCallNeedsNoStamp: a person's bash call runs as typed with no
// stamp, which the host's policy sets on a call it allowed and a person
// at the command line never has. A stamp typed there is refused, since no
// stamp this process did not make matches.
func TestABashCallNeedsNoStamp(t *testing.T) {
	dir := t.TempDir()
	b := standard(t, dir)
	stdout, stderr, code := runCLI(t, b, "bash", "--command", "echo typed")
	if code != 0 || !strings.Contains(stdout, "typed") {
		t.Errorf("bash without a stamp: exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	_, stderr, code = runCLI(t, b, "bash", "--command", "true", "--stamp", "0000")
	if code != 1 || !strings.Contains(stderr, "changed since it was allowed") {
		t.Errorf("bash with a typed stamp: exit %d, stderr %q; want exit 1 and the stamp refused", code, stderr)
	}
}

// TestAProcessACallLeftRunningEndsWithTheWorkspace: a bash call may leave a
// process running once it has exited. Closing the workspace, as the program
// does after it returns, ends that process.
func TestAProcessACallLeftRunningEndsWithTheWorkspace(t *testing.T) {
	if _, err := os.Stat("/proc/self/stat"); err != nil {
		t.Skip("no /proc to read a process's state from")
	}
	dir := t.TempDir()
	b, ws, err := Standard(dir)
	if err != nil {
		t.Fatal(err)
	}
	_, stderr, code := runCLI(t, b, "bash", "--command", "sleep 300 & echo $! > pid")
	if code != 0 {
		t.Fatalf("bash: exit %d, stderr %q", code, stderr)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "pid"))
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	if err := ws.Close(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for alive(pid) {
		if time.Now().After(deadline) {
			syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("process %d still running after the workspace closed", pid)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// runWait bounds the waits of TestCancellingACallEndsItsProcesses.
const runWait = 10 * time.Second

// TestCancellingACallEndsItsProcesses: a stop signal ends a call as the end
// of its context does. The command the call started is ended, and the call
// returns without waiting for the command's sleep.
func TestCancellingACallEndsItsProcesses(t *testing.T) {
	if _, err := os.Stat("/proc/self/stat"); err != nil {
		t.Skip("no /proc to read a process's state from")
	}
	dir := t.TempDir()
	b := standard(t, dir)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		// The stop comes once the command has written its process id, as
		// a signal would while it runs.
		deadline := time.Now().Add(runWait)
		for time.Now().Before(deadline) {
			if _, ok := processID(dir); ok {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		cancel()
	}()
	start := time.Now()
	runCLIWith(ctx, t, b, "bash", "--command", "echo $$ > pid; exec sleep 30")
	if took := time.Since(start); took > runWait {
		t.Errorf("the call took %v to end after it was stopped", took)
	}
	pid, ok := processID(dir)
	if !ok {
		t.Fatal("the command wrote no process id")
	}
	deadline := time.Now().Add(runWait)
	for alive(pid) && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if alive(pid) {
		syscall.Kill(pid, syscall.SIGKILL)
		t.Errorf("process %d still running after the call was stopped", pid)
	}
}

// processID is the process id the command wrote to the file pid in dir, and
// whether it has written one.
func processID(dir string) (int, bool) {
	raw, err := os.ReadFile(filepath.Join(dir, "pid"))
	if err != nil {
		return 0, false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	return pid, err == nil
}

// alive reports whether pid is a process that has not exited: a zombie
// has, though it still has an entry until its parent reaps it.
func alive(pid int) bool {
	if err := syscall.Kill(pid, 0); err != nil {
		return false
	}
	stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return false
	}
	// The state follows the command name, which is in parentheses.
	i := strings.LastIndexByte(string(stat), ')')
	return i < 0 || i+2 >= len(stat) || stat[i+2] != 'Z'
}
