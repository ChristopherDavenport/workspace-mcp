//go:build unix

package command

import (
	"bytes"
	"context"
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

	workspace "github.com/ChristopherDavenport/agentworkspace"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/connect"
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
	client := sdk.NewClient(&sdk.Implementation{Name: "test", Version: "1"}, nil)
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

// TestBoxSweepsPlacesAtStart: a box runs its maker's sweep at start and says
// what it did with each place a person should know of, a line each.
func TestBoxSweepsPlacesAtStart(t *testing.T) {
	root := t.TempDir()
	lockDirOf(t, root)
	state := filepath.Join(root, "state")
	// A place whose Make stopped before its manifest, and one whose manifest
	// cannot be read.
	for _, id := range []string{"0123456789ab", "ba9876543210"} {
		if err := os.MkdirAll(filepath.Join(state, id), 0o700); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(state, id), "lock", "")
	}
	writeFile(t, filepath.Join(state, "ba9876543210"), "manifest.json", "{")
	b := startBox(t, root, "", &fakeDocker{})
	wants := []string{
		"workspace-mcp box: sweep: the place 0123456789ab was never finished being made, and was removed\n",
		"workspace-mcp box: sweep: the place ba9876543210 could not be settled: ",
	}
	for _, want := range wants {
		waitFor(t, "line "+want, func() bool { return strings.Contains(b.stderr.String(), want) })
	}
	if code := b.end(t); code != 0 {
		t.Errorf("exit %d\nstderr: %s", code, b.stderr)
	}
	if _, err := os.Stat(filepath.Join(state, "0123456789ab")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the unmade place is still there: %v", err)
	}
	if n := strings.Count(b.stderr.String(), "\n"); n != 2 {
		t.Errorf("%d lines, want one a place:\n%s", n, b.stderr)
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
			r, err := connect.Connect(ctx, transport, connect.ConnectOptions{Name: "test", Version: "1"})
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

// makerFunc is a maker whose Make is the function.
type makerFunc struct {
	workspace.Maker
	make func() (workspace.Made, error)
}

func (m makerFunc) Make(context.Context, workspace.MakeRequest) (workspace.Made, error) {
	return m.make()
}

// TestMakeWaitsForTheSweep: a make and a look for the persistent place wait
// for the sweep's end; one whose context ends, or whose box is ending, is
// refused and makes nothing.
func TestMakeWaitsForTheSweep(t *testing.T) {
	for _, tc := range []struct {
		name string
		act  func(swept, ending chan struct{}, cancel context.CancelFunc)
		err  string // "" means the maker is asked
	}{
		{"the sweep ends", func(swept, _ chan struct{}, _ context.CancelFunc) { close(swept) }, ""},
		{"the call is cancelled", func(_, _ chan struct{}, cancel context.CancelFunc) { cancel() }, "context canceled"},
		{"the box ends", func(_, ending chan struct{}, _ context.CancelFunc) { close(ending) }, "the box is ending"},
		{"the box ends the sweep", func(swept, ending chan struct{}, _ context.CancelFunc) { close(ending); close(swept) }, "the box is ending"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			swept, ending := make(chan struct{}), make(chan struct{})
			var mu sync.Mutex
			asked := 0
			ask := func() (workspace.Made, error) {
				mu.Lock()
				defer mu.Unlock()
				asked++
				return workspace.Made{}, nil
			}
			gate := afterSweep{Maker: makerFunc{make: ask}, swept: swept, ending: ending,
				persistent: func(context.Context, string) (workspace.Made, bool, error) {
					m, err := ask()
					return m, false, err
				}}
			done := make(chan error, 2)
			go func() { _, err := gate.Make(ctx, workspace.MakeRequest{}); done <- err }()
			go func() { _, _, err := gate.Persistent(ctx, "/x"); done <- err }()
			select {
			case err := <-done:
				t.Fatalf("did not wait: %v", err)
			case <-time.After(50 * time.Millisecond):
			}
			tc.act(swept, ending, cancel)
			for range 2 {
				err := <-done
				if tc.err == "" && err != nil || tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)) {
					t.Errorf("error %v, want %q", err, tc.err)
				}
			}
			if want := map[bool]int{true: 2, false: 0}[tc.err == ""]; asked != want {
				t.Errorf("the maker was asked %d times, want %d", asked, want)
			}
		})
	}
}

// TestSweptLine: what is said of each place a sweep lists.
func TestSweptLine(t *testing.T) {
	for _, tc := range []struct {
		name string
		s    workspace.Swept
		want string
	}{
		{"kept", workspace.Swept{ID: "a", Action: "kept"}, ""},
		{"busy", workspace.Swept{ID: "a", Action: "busy"}, ""},
		{"unmade", workspace.Swept{ID: "a", Action: "unmade"}, "the place a was never finished being made, and was removed"},
		{"returned", workspace.Swept{ID: "a", Action: "returned", Returned: &workspace.Returned{Repos: []workspace.ReturnedRepo{
			{Path: ".", Branch: "workspace/a/main"},
			{Path: "sub", Err: "refused", Bundle: "/s/b"},
		}}, Err: "these did not land: sub"},
			"the place a was recovered and returned: . is on branch workspace/a/main; sub has a bundle kept at /s/b; these did not land: sub"},
		{"abandoned", workspace.Swept{ID: "a", Action: "abandoned", Returned: &workspace.Returned{Repos: []workspace.ReturnedRepo{{Path: ".", Clone: "/s/c"}}}},
			"the place a had its abandon finished: . has its clone kept at /s/c"},
		{"failed", workspace.Swept{ID: "a", Action: "failed", Err: "no docker"}, "the place a could not be settled: no docker"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := sweptLine(tc.s); got != tc.want {
				t.Errorf("line %q, want %q", got, tc.want)
			}
		})
	}
}
