//go:build unix

package command

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/connect"
	"github.com/ChristopherDavenport/workspace-mcp/handshake"
)

// fakeDocker is a container.EnvDocker with no docker: it records every command
// and answers each with handle's, or with nothing when handle is nil.
type fakeDocker struct {
	handle func(ctx context.Context, args []string, stdout, stderr io.Writer) (int, error)

	mu    sync.Mutex
	calls [][]string
}

func (f *fakeDocker) Run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	return f.RunEnv(ctx, nil, args, stdin, stdout, stderr)
}

func (f *fakeDocker) RunEnv(ctx context.Context, _, args []string, _ io.Reader, stdout, stderr io.Writer) (int, error) {
	f.mu.Lock()
	f.calls = append(f.calls, slices.Clone(args))
	f.mu.Unlock()
	if f.handle == nil {
		return 0, nil
	}
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}
	return f.handle(ctx, args, stdout, stderr)
}

func (f *fakeDocker) recorded() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.calls))
	for i, c := range f.calls {
		out[i] = strings.Join(c, " ")
	}
	return out
}

// lockedBuffer is a buffer the box and its sweep may write while a test reads.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// waitFor waits until ok, and fails the test when it does not come.
func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for range 1000 {
		if ok() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("no %s", what)
}

// runningBox is a box served over pipes to a client that has initialized.
type runningBox struct {
	session *sdk.ClientSession // set by startBox
	in      *io.PipeWriter     // the box's standard input
	cancel  context.CancelFunc // ends the box's context, as a signal does
	stderr  *lockedBuffer
	code    chan int
}

// startBox is serveBox with a client that has initialized.
func startBox(t *testing.T, root, more string, f *fakeDocker) *runningBox {
	t.Helper()
	b, transport := serveBox(t, root, more, f)
	// The sweep tool is for the harness: the client asks for its set by ID.
	client := sdk.NewClient(&sdk.Implementation{Name: "test", Version: "1"}, &sdk.ClientOptions{
		Capabilities: &sdk.ClientCapabilities{Experimental: handshake.WithAsked(nil, handshake.Asked{Sets: askHarness})},
	})
	session, err := client.Connect(context.Background(), transport, nil)
	if err != nil {
		t.Fatalf("initialize: %v\nstderr: %s", err, b.stderr)
	}
	b.session = session
	return b
}

// serveBox runs Box with a config in root's state and lock directories, plus
// the config's members more, over a docker that is f. It returns the client's
// transport to it.
func serveBox(t *testing.T, root, more string, f *fakeDocker) (*runningBox, sdk.Transport) {
	t.Helper()
	cfg := writeFile(t, t.TempDir(), "box.json", fmt.Sprintf(`{"image": "i", "state_dir": %q, "lock_dir": %q%s}`,
		filepath.Join(root, "state"), filepath.Join(root, "lock"), more))
	dir := t.TempDir()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	t.Cleanup(cancel)
	b := &runningBox{in: inW, cancel: cancel, stderr: &lockedBuffer{}, code: make(chan int, 1)}
	go func() {
		b.code <- Box(ctx, []string{"--config", cfg, "--dir", dir}, Stdio{In: inR, Out: outW, Err: b.stderr}, Options{docker: f})
		outW.Close()
	}()
	t.Cleanup(func() { inW.Close() })
	return b, &sdk.IOTransport{Reader: outR, Writer: inW}
}

// end ends the box's input, as a client that hangs up does, and returns Box's
// exit status, which must come soon.
func (b *runningBox) end(t *testing.T) int {
	t.Helper()
	b.in.Close()
	return b.wait(t)
}

// wait returns Box's exit status, which must come soon.
func (b *runningBox) wait(t *testing.T) int {
	t.Helper()
	select {
	case code := <-b.code:
		return code
	case <-time.After(20 * time.Second):
		t.Fatalf("Box did not return\nstderr: %s", b.stderr)
		return -1
	}
}

const testOwner = "0123456789abcdef"

// lockDirOf is root's lock directory, its owner written, so that a test can
// say which containers are its own.
func lockDirOf(t *testing.T, root string) string {
	t.Helper()
	dir := filepath.Join(root, "lock")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, dir, "owner", testOwner+"\n")
	return dir
}

// TestBoxSweepsDeadUnitContainersAtStart: a box removes at start the container
// a dead box's unit left, and leaves one a live process holds, one without the
// unit label (a place's, or another program's) and one another owner made.
func TestBoxSweepsDeadUnitContainersAtStart(t *testing.T) {
	root := t.TempDir()
	lockDir := lockDirOf(t, root)
	const pkg = "io.github.christopherdavenport.agentworkspace.container"
	mine := fmt.Sprintf("%q:%q", unitLabel, defaultName)
	containers := []struct {
		id, name, labels, owner string
		held                    bool
	}{
		{"c1", "agentworkspace-proc-dead", mine, testOwner, false},
		{"c2", "agentworkspace-proc-live", mine, testOwner, true},
		{"c3", "agentworkspace-proc-unlabelled", `"other":"x"`, testOwner, false},
		{"c4", "agentworkspace-proc-program", fmt.Sprintf("%q:%q", unitLabel, "another"), testOwner, false},
		{"c5", "agentworkspace-proc-owner", mine, "fedcba9876543210", false},
	}
	for _, c := range containers {
		lock := filepath.Join(lockDir, c.name+".lock")
		file, err := os.OpenFile(lock, os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { file.Close() })
		if c.held {
			if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
				t.Fatal(err)
			}
		} else {
			file.Close()
		}
	}
	f := &fakeDocker{handle: func(_ context.Context, args []string, stdout, _ io.Writer) (int, error) {
		line := strings.Join(args, " ")
		for _, c := range containers {
			switch {
			case args[0] == "inspect" && args[len(args)-1] == c.id:
				fmt.Fprintf(stdout, "/%s\t%s\tfalse\t{%s,\"%s\":\"1\",\"%s.owner\":%q}\n", c.name, c.id, c.labels, pkg, pkg, c.owner)
				return 0, nil
			case args[0] == "ps" && strings.Contains(line, "name=^"+c.name+"$"):
				fmt.Fprintf(stdout, "%s\t%s\texited\t1\t%s\n", c.name, c.id, c.owner)
				return 0, nil
			}
		}
		if args[0] == "ps" && strings.Contains(line, "label="+pkg+"=1") {
			for _, c := range containers {
				fmt.Fprintln(stdout, c.id)
			}
		}
		return 0, nil
	}}
	b := startBox(t, root, "", f)
	want := "workspace-mcp box: sweep: removed the unit containers a box left: agentworkspace-proc-dead\n"
	waitFor(t, "line about the removed container", func() bool { return strings.Contains(b.stderr.String(), want) })
	if code := b.end(t); code != 0 {
		t.Errorf("exit %d\nstderr: %s", code, b.stderr)
	}
	var removed []string
	for _, c := range f.recorded() {
		if strings.HasPrefix(c, "rm ") {
			removed = append(removed, c)
		}
	}
	if !slices.Equal(removed, []string{"rm -f -v c1"}) {
		t.Errorf("removed %q, want c1 alone\nstderr: %s", removed, b.stderr)
	}
}

// TestBoxLeavesPlacesToTheSweepTool: a box's sweep at start does not sweep the
// maker's places. A client's call of the sweep tool finds what a dead make
// left, still there, and removes it.
func TestBoxLeavesPlacesToTheSweepTool(t *testing.T) {
	root := t.TempDir()
	lockDirOf(t, root)
	// A place whose Make stopped before its manifest.
	place := filepath.Join(root, "state", "0123456789ab")
	if err := os.MkdirAll(place, 0o700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, place, "lock", "")
	f := &fakeDocker{}
	b := startBox(t, root, "", f)
	waitFor(t, "docker command of the sweep", func() bool { return len(f.recorded()) > 0 })
	res, err := b.session.CallTool(context.Background(), &sdk.CallToolParams{Name: "sweep", Arguments: map[string]any{}})
	if err != nil {
		t.Fatalf("sweep: %v\nstderr: %s", err, b.stderr)
	}
	answer, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError || !strings.Contains(string(answer), "0123456789ab") {
		t.Errorf("the sweep tool did not find the place: %s\nstderr: %s", answer, b.stderr)
	}
	if code := b.end(t); code != 0 {
		t.Errorf("exit %d\nstderr: %s", code, b.stderr)
	}
	if _, err := os.Stat(place); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the unmade place is still there after the sweep tool: %v", err)
	}
	if got := b.stderr.String(); strings.Contains(got, "the place") {
		t.Errorf("the box's sweep at start spoke of a place: %q", got)
	}
}

// TestBoxServesWhenTheSweepFails: a docker that fails the sweep is said on one
// line, and the box serves.
func TestBoxServesWhenTheSweepFails(t *testing.T) {
	f := &fakeDocker{handle: func(_ context.Context, _ []string, _, stderr io.Writer) (int, error) {
		io.WriteString(stderr, "Cannot connect to the Docker daemon.\nIs it running?\n")
		return 1, nil
	}}
	b := startBox(t, t.TempDir(), "", f)
	waitFor(t, "line about the units", func() bool {
		return strings.Contains(b.stderr.String(), "workspace-mcp box: sweep: the units: ")
	})
	if _, err := b.session.ListTools(context.Background(), nil); err != nil {
		t.Errorf("the box does not serve: %v", err)
	}
	if code := b.end(t); code != 0 {
		t.Errorf("exit %d\nstderr: %s", code, b.stderr)
	}
	if n := strings.Count(b.stderr.String(), "\n"); n != 1 {
		t.Errorf("%d lines, want one:\n%s", n, b.stderr)
	}
}

// TestBoxDoesNotWaitForTheSweep: a client initializes while the sweep's docker
// command does not answer, and the box's end cuts the sweep short.
func TestBoxDoesNotWaitForTheSweep(t *testing.T) {
	f := &fakeDocker{handle: func(ctx context.Context, _ []string, _, _ io.Writer) (int, error) {
		<-ctx.Done()
		return -1, ctx.Err()
	}}
	b := startBox(t, t.TempDir(), "", f)
	waitFor(t, "docker command", func() bool { return len(f.recorded()) > 0 })
	if code := b.end(t); code != 0 {
		t.Errorf("exit %d\nstderr: %s", code, b.stderr)
	}
	want := "workspace-mcp box: sweep: cut short (context canceled); the next start sweeps again\n"
	if got := b.stderr.String(); got != want {
		t.Errorf("standard error %q, want %q", got, want)
	}
}

// TestBoxEndsWhileAUnitStarts: a docker command that does not answer in a
// unit's start is cancelled when the box's input ends, or its context, and Box
// returns.
func TestBoxEndsWhileAUnitStarts(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("running as root, which a unit refuses")
	}
	for _, tc := range []struct {
		name string
		end  func(*runningBox)
	}{
		{"the input ends", func(b *runningBox) { b.in.Close() }},
		{"the context ends", func(b *runningBox) { b.cancel() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			creating := make(chan struct{})
			var once sync.Once
			f := &fakeDocker{handle: func(ctx context.Context, args []string, stdout, stderr io.Writer) (int, error) {
				switch args[0] {
				case "context":
					fmt.Fprintln(stdout, "unix:///var/run/docker.sock")
				case "image":
					if slices.Contains(args, "{{.Id}}") {
						fmt.Fprintln(stdout, "sha256:"+strings.Repeat("a", 64))
					} else {
						fmt.Fprintln(stdout, "[]")
					}
				case "create":
					once.Do(func() { close(creating) })
					<-ctx.Done()
					return -1, ctx.Err()
				case "rm":
					io.WriteString(stderr, "Error response from daemon: No such container\n")
					return 1, nil
				}
				return 0, nil
			}}
			b, transport := serveBox(t, t.TempDir(), `, "servers": [{"name": "slow", "image": "i", "command": ["serve"]}]`, f)
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			r, err := connect.Connect(ctx, transport, connect.ConnectOptions{Name: "test", Version: "1", Sets: askHarness})
			if err != nil {
				t.Fatalf("connect: %v\nstderr: %s", err, b.stderr)
			}
			t.Cleanup(func() { r.Close() })
			go r.StartServer(ctx, "slow", nil)
			select {
			case <-creating:
			case <-ctx.Done():
				t.Fatalf("no docker create: %q\nstderr: %s", f.recorded(), b.stderr)
			}
			tc.end(b)
			if code := b.wait(t); code != 0 {
				t.Errorf("exit %d\nstderr: %s", code, b.stderr)
			}
		})
	}
}

// A config that still names place_argument or place_idle_seconds loads and serves, and the
// box says once on standard error that the members are gone; one that names nothing of the
// kind says nothing, and a member that never existed is refused.
func TestABoxWhoseConfigNamesAGoneMemberServesAndSaysSo(t *testing.T) {
	for _, tc := range []struct {
		name, more string
		said       bool
	}{
		{"place_argument", `, "place_argument": true`, true},
		{"place_idle_seconds", `, "place_idle_seconds": 30`, true},
		{"neither", ``, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			lockDirOf(t, root)
			b := startBox(t, root, tc.more, &fakeDocker{})
			waitFor(t, "the box to serve", func() bool { return b.session != nil })
			got := strings.Count(b.stderr.String(), goneMemberNote)
			if (got == 1) != tc.said || got > 1 {
				t.Errorf("the sentence was printed %d times; stderr: %s", got, b.stderr)
			}
			if tc.said && !strings.Contains(b.stderr.String(), "a derived place is reached through a session of its own") {
				t.Errorf("stderr: %s", b.stderr)
			}
			b.session.Close()
		})
	}
}
