package unit

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	workspace "github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/container"
)

// secretValue is a value with a character a JSON encoder escapes, so that a
// JSON spelling of it differs from the raw one.
const secretValue = `s3cr3t-"tok"/en`

// options are the Set's for a test: the fake docker, a lock directory of its
// own and a sidecar program that exists.
func options(t *testing.T, f *fakeDocker) Options {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "proxy")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return Options{
		Docker:  f,
		LockDir: filepath.Join(dir, "lock"),
		Proxy:   &container.ProxySidecar{Binary: bin, Args: []string{"box", "egress"}},
		Labels:  map[string]string{"test": "unit"},
	}
}

// plain is a unit with no secret and no network.
func plain(name string) Unit {
	return Unit{Name: name, Image: "example/serve:1", Command: []string{"serve"}, User: "1000:1000"}
}

// pinned is an image named by what it is, as a unit with secrets needs.
var pinned = "example/serve@sha256:" + strings.Repeat("a", 64)

// secretive is a unit that holds a secret, with a host to use it on.
func secretive(name, host string) Unit {
	u := plain(name)
	u.Image = pinned
	u.Secrets = map[string]Secret{"TOKEN": Value(secretValue)}
	u.Hosts = []string{host}
	return u
}

func newSet(t *testing.T, o Options, units ...Unit) *Set {
	t.Helper()
	s, err := New(units, o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
	})
	return s
}

// syncBuffer is a buffer written by the process's standard error.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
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

func ctxT(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// after returns the words that follow flag in args.
func after(args []string, flag string) []string {
	var out []string
	for i := 0; i+1 < len(args); i++ {
		if args[i] == flag {
			out = append(out, args[i+1])
		}
	}
	return out
}

func TestASecretIsInOneDockerProcessAloneAndFilteredFromOutput(t *testing.T) {
	f := newFake(t)
	f.program = func(env map[string]string, stdin io.Reader, stdout, stderr io.Writer) {
		quoted, _ := json.Marshal(env["TOKEN"])
		fmt.Fprintf(stdout, "raw %s json %s\n", env["TOKEN"], quoted)
		fmt.Fprintf(stderr, "raw %s json %s\n", env["TOKEN"], quoted)
		// A control character inside the value, which cleaning would join up.
		fmt.Fprintf(stderr, "split %s\a%s\n", env["TOKEN"][:3], env["TOKEN"][3:])
		fmt.Fprintf(stdout, "home %s over %s path %s\n", env["HOME"], env["OVER"], env["PATH"])
		io.Copy(io.Discard, stdin)
	}
	// An image that names a proxy of its own does not stop a unit that goes
	// through the sidecar.
	f.imageEnv = append(f.imageEnv, "no_proxy=image")
	u := secretive("api", "api.example.com")
	u.Env = map[string]string{"OVER": "unit"}
	s := newSet(t, options(t, f), u)

	var stderr syncBuffer
	p, err := s.StartServer(ctxT(t), "api", &stderr)
	if err != nil {
		t.Fatal(err)
	}
	r := bufio.NewReader(p.Stdout())
	var got []string
	for range 2 {
		line, err := r.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, line)
	}
	p.Stdin().Close()
	if _, err := p.Wait(); err != nil {
		t.Fatal(err)
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}

	want := "raw [REDACTED TOKEN] json \"[REDACTED TOKEN]\"\n"
	if got[0] != want {
		t.Errorf("standard output %q, want %q", got[0], want)
	}
	if want += "split [REDACTED TOKEN]\n"; stderr.String() != want {
		t.Errorf("standard error %q, want %q", stderr.String(), want)
	}
	// The program was given the image's environment, HOME over it, and the
	// unit's own over both.
	if want := "home /home/unit over unit path /usr/local/bin:/usr/bin\n"; got[1] != want {
		t.Errorf("environment line %q, want %q", got[1], want)
	}

	var held []fakeCall
	for _, c := range f.recorded() {
		for _, a := range c.args {
			if strings.Contains(a, "s3cr3t") {
				t.Errorf("a secret is in the command line %q", c.args)
			}
		}
		if slices.ContainsFunc(c.env, func(e string) bool { return strings.Contains(e, "s3cr3t") }) {
			held = append(held, c)
		}
	}
	if len(held) != 1 || held[0].args[0] != "create" {
		t.Fatalf("the secret is in the environment of %d docker processes, want the create alone: %q", len(held), held)
	}
	if !slices.Equal(held[0].env, []string{"TOKEN=" + secretValue}) {
		t.Errorf("create's environment %q", held[0].env)
	}
	create := held[0].args
	if !slices.Contains(after(create, "-e"), "TOKEN") {
		t.Errorf("create does not name TOKEN by -e: %q", create)
	}
	for _, flag := range []string{"-v", "--volume", "--mount"} {
		if slices.Contains(create, flag) {
			t.Errorf("a unit's create has %s: %q", flag, create)
		}
	}
	tmpfs := strings.Join(after(create, "--tmpfs"), " ")
	for _, dir := range []string{"/tmp", "/home/unit"} {
		if !strings.Contains(tmpfs, dir) {
			t.Errorf("no tmpfs at %s: %q", dir, create)
		}
	}
	if w := after(create, "-w"); !slices.Equal(w, []string{"/tmp"}) {
		t.Errorf("work directory %q", w)
	}
}

func TestNoErrorHoldsASecret(t *testing.T) {
	f := newFake(t)
	f.failCreate = "Error response from daemon: cannot pass " + secretValue
	s := newSet(t, options(t, f), secretive("api", "api.example.com"))
	_, err := s.StartServer(ctxT(t), "api", io.Discard)
	if err == nil {
		t.Fatal("start succeeded with a create that fails")
	}
	if strings.Contains(err.Error(), "s3cr3t") || !strings.Contains(err.Error(), "cannot pass [REDACTED TOKEN]") {
		t.Errorf("the error holds the secret, or not docker's words: %v", err)
	}
	// The value is not reached under the text either.
	for e := err; e != nil; e = errors.Unwrap(e) {
		if strings.Contains(e.Error(), "s3cr3t") {
			t.Errorf("under the error: %v", e)
		}
	}
	// Docker's words come without the white space a value has around it.
	u := secretive("api", "api.example.com")
	u.Secrets["TOKEN"] = Value(" " + secretValue + " \n")
	if _, err := newSet(t, options(t, f), u).StartServer(ctxT(t), "api", io.Discard); err == nil || strings.Contains(err.Error(), "s3cr3t") {
		t.Errorf("the error of a padded value: %v", err)
	}
}

// A secret is read at each start and not before, into the create alone. The value of
// an earlier start is kept out of what that start's process writes, after a later
// start was given another.
func TestASecretIsReadAtEachStart(t *testing.T) {
	f := newFake(t)
	f.program = func(env map[string]string, stdin io.Reader, stdout, stderr io.Writer) {
		in := bufio.NewScanner(stdin)
		for in.Scan() {
			fmt.Fprintf(stdout, "%s out %s\n", in.Text(), env["TOKEN"])
			fmt.Fprintf(stderr, "%s err %s\n", in.Text(), env["TOKEN"])
		}
	}
	var reads int
	u := secretive("api", "api.example.com")
	u.Secrets["TOKEN"] = func(context.Context) (string, error) {
		reads++
		return fmt.Sprintf("the-value-%d", reads), nil
	}
	s := newSet(t, options(t, f), u)
	s.Digest()
	s.Place("api")
	if _, err := s.Servers(ctxT(t)); err != nil || reads != 0 {
		t.Fatalf("a secret was read %d times before a start (%v)", reads, err)
	}
	type running struct {
		p      workspace.Process
		out    *bufio.Reader
		stderr syncBuffer
	}
	var procs [2]running
	for i := range procs {
		r := &procs[i]
		var err error
		if r.p, err = s.StartServer(ctxT(t), "api", &r.stderr); err != nil {
			t.Fatal(err)
		}
		r.out = bufio.NewReader(r.p.Stdout())
	}
	// Both write only now, the later one first.
	for i := range slices.Backward(procs[:]) {
		r := &procs[i]
		io.WriteString(r.p.Stdin(), "late\n")
		if line, err := r.out.ReadString('\n'); err != nil || line != "late out [REDACTED TOKEN]\n" {
			t.Errorf("process %d: standard output %q, %v", i, line, err)
		}
		r.p.Stdin().Close()
		if _, err := r.p.Wait(); err != nil {
			t.Error(err)
		}
		if got := r.stderr.String(); got != "late err [REDACTED TOKEN]\n" {
			t.Errorf("process %d: standard error %q", i, got)
		}
	}
	var given []string
	for _, c := range f.recorded() {
		if len(c.env) > 0 {
			given = append(given, c.args[0]+" "+strings.Join(c.env, " "))
		}
		if strings.Contains(strings.Join(c.args, " "), "the-value") {
			t.Errorf("a value is in the command line %q", c.args)
		}
	}
	if want := []string{"create TOKEN=the-value-1", "create TOKEN=the-value-2"}; !slices.Equal(given, want) {
		t.Errorf("docker was given %q, want %q", given, want)
	}
	// The starter is kept, whatever the values are.
	if n := len(f.callsOf("image", "inspect", "--format", "{{json .Config.Env}}")); n != 1 {
		t.Errorf("the image's environment was read %d times, want 1", n)
	}
}

// A secret with no value fails the start, naming it, and nothing is made. A read
// that waits ends when the set closes, and none begins after that.
func TestASecretThatCannotBeRead(t *testing.T) {
	f := newFake(t)
	u := secretive("api", "api.example.com")
	why := errors.New("the vault is locked")
	reading := make(chan struct{})
	var read Secret
	u.Secrets["TOKEN"] = func(ctx context.Context) (string, error) { return read(ctx) }
	s := newSet(t, options(t, f), u)
	start := func() error {
		_, err := s.StartServer(ctxT(t), "api", nil)
		return err
	}
	read = func(context.Context) (string, error) { return "", why }
	if err := start(); !errors.Is(err, why) || err.Error() != `unit "api": secret TOKEN: the vault is locked` {
		t.Errorf("a read that fails: %v", err)
	}
	read = Value("")
	if err := start(); err == nil || err.Error() != `unit "api": secret TOKEN: it is empty` {
		t.Errorf("an empty value: %v", err)
	}
	for _, short := range []string{"s3cr3t", "s3cr3t\nabc", "  s3cr3t  "} {
		read = Value(short)
		if err := start(); err == nil || !strings.Contains(err.Error(), "secret TOKEN is shorter than 8 bytes") || strings.Contains(err.Error(), "s3cr3t") {
			t.Errorf("a value too short to redact, %q: %v", short, err)
		}
	}
	read = func(context.Context) (string, error) { return "s3cr3t", fmt.Errorf("not s3cr3t: %w", why) }
	if err := start(); !errors.Is(err, why) || !strings.HasSuffix(err.Error(), "secret TOKEN: not [REDACTED TOKEN]: the vault is locked") {
		t.Errorf("a read that fails with what it read: %v", err)
	}
	read = func(context.Context) (string, error) { panic("s3cr3t") }
	if err := start(); err == nil || !strings.HasSuffix(err.Error(), "secret TOKEN: reading it panicked (string)") {
		t.Errorf("a read that panics: %v", err)
	}
	read = func(ctx context.Context) (string, error) {
		close(reading)
		<-ctx.Done()
		return "", ctx.Err()
	}
	done := make(chan error, 1)
	go func() { done <- start() }()
	<-reading
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("a read cut by Close: %v", err)
	}
	read = func(context.Context) (string, error) { t.Error("read after Close"); return "x", nil }
	if err := start(); !errors.Is(err, fs.ErrClosed) {
		t.Errorf("a start after Close: %v", err)
	}
	if calls := f.recorded(); len(calls) != 0 {
		t.Errorf("docker ran: %q", calls)
	}
}

// A sweep says on one line what failed, and nothing when it is cancelled.
func TestSweep(t *testing.T) {
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	late, stop := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer stop()
	for _, tc := range []struct {
		name     string
		ctx      context.Context
		fail     string
		noLabels bool
		want     string // the start of the one line, "" for none
	}{
		{name: "nothing left", ctx: context.Background()},
		{name: "docker fails", ctx: context.Background(), fail: "cannot connect\nto docker", want: "the units: "},
		{name: "cancelled", ctx: ended, fail: "cancelled"},
		{name: "too long", ctx: late, fail: "late", want: "the units' containers were not all swept in 2m0s; "},
		{name: "no label", ctx: context.Background(), noLabels: true, want: "nothing is swept"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFake(t)
			f.failList = tc.fail
			o := options(t, f)
			if tc.noLabels {
				o.Labels = nil
			}
			var said []string
			Sweep(tc.ctx, o, func(line string) { said = append(said, line) })
			got := strings.Join(said, "|")
			if (got == "") != (tc.want == "") || !strings.HasPrefix(got, tc.want) || strings.Contains(got, "\n") {
				t.Errorf("said %q, want %q", got, tc.want)
			}
			if tc.noLabels && len(f.recorded()) != 0 {
				t.Errorf("docker ran: %q", f.recorded())
			}
			Sweep(tc.ctx, o, nil)
		})
	}
}

func TestEachUnitHasANetworkOfItsOwn(t *testing.T) {
	f := newFake(t)
	s := newSet(t, options(t, f), secretive("one", "one.example.com"), secretive("two", "two.example.com"), plain("three"))
	var procs []workspace.Process
	for _, name := range []string{"one", "two", "three"} {
		p, err := s.StartServer(ctxT(t), name, nil)
		if err != nil {
			t.Fatal(err)
		}
		procs = append(procs, p)
	}
	var networks []string
	for _, c := range f.callsOf("create") {
		networks = append(networks, after(c.args, "--network")...)
		name := after(c.args, "--name")
		if net := after(c.args, "--network"); len(net) != 1 || (net[0] != "none" && net[0] != name[0]+"-net") {
			t.Errorf("container %q is on %q, want none or its own network", name, net)
		}
	}
	slices.Sort(networks)
	if len(networks) != 3 || len(slices.Compact(slices.Clone(networks))) != 3 {
		t.Errorf("networks %q, want none and two of their own", networks)
	}
	for _, p := range procs {
		if err := p.Close(); err != nil {
			t.Error(err)
		}
	}
	if n := f.count(); n != 0 {
		t.Errorf("%d containers left", n)
	}
}

func TestCloseEndsTheProcessesAndRefusesAStart(t *testing.T) {
	f := newFake(t)
	s := newSet(t, options(t, f), plain("echo"))
	p, err := s.StartServer(ctxT(t), "echo", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Wait(); err != nil {
		t.Errorf("wait: %v", err)
	}
	if n := f.count(); n != 0 {
		t.Errorf("%d containers left", n)
	}
	if _, err := s.StartServer(ctxT(t), "echo", nil); !errors.Is(err, fs.ErrClosed) {
		t.Errorf("start after close: %v, want fs.ErrClosed", err)
	}
}

// stalled is a standard error nobody reads.
type stalled struct {
	once         sync.Once
	entered, let chan struct{}
}

func (s *stalled) Write(p []byte) (int, error) {
	s.once.Do(func() { close(s.entered) })
	<-s.let
	return len(p), nil
}

// A unit's end does not wait for whoever reads its standard error.
func TestAUnitEndsThoughItsStandardErrorStalls(t *testing.T) {
	f := newFake(t)
	f.program = func(_ map[string]string, stdin io.Reader, _, stderr io.Writer) {
		io.WriteString(stderr, "hello\n")
		io.WriteString(stderr, "more\n")
		io.Copy(io.Discard, stdin)
	}
	s := newSet(t, options(t, f), plain("echo"), secretive("api", "api.example.com"))
	for _, name := range []string{"echo", "api"} {
		sink := &stalled{entered: make(chan struct{}), let: make(chan struct{})}
		defer close(sink.let)
		p, err := s.StartServer(ctxT(t), name, sink)
		if err != nil {
			t.Fatal(err)
		}
		<-sink.entered
		ended := make(chan struct{})
		go func() { defer close(ended); p.Close(); p.Wait() }()
		select {
		case <-ended:
		case <-time.After(15 * time.Second):
			t.Fatalf("%s: Close or Wait has not returned", name)
		}
	}
}

// TestAProcessTheSetClosedClosesAgain: a box closes its units and then ends its
// sessions, which close the same processes: neither close is an error, so the
// box exits 0 with a unit left running.
func TestAProcessTheSetClosedClosesAgain(t *testing.T) {
	f := newFake(t)
	s := newSet(t, options(t, f), plain("echo"), secretive("api", "api.example.com"))
	var procs []workspace.Process
	for _, name := range []string{"echo", "api"} {
		p, err := s.StartServer(ctxT(t), name, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		procs = append(procs, p)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("the set's close: %v", err)
	}
	for _, p := range procs {
		for range 2 {
			if err := p.Close(); err != nil {
				t.Errorf("a close after the set's: %v", err)
			}
		}
	}
	if err := s.Close(); err != nil {
		t.Errorf("the set's second close: %v", err)
	}
}

func TestAFailedFirstStartIsTriedAgain(t *testing.T) {
	f := newFake(t)
	f.noImage = 1
	s := newSet(t, options(t, f), plain("echo"))
	_, err := s.StartServer(ctxT(t), "echo", nil)
	if err == nil || !strings.Contains(err.Error(), "nothing is pulled") {
		t.Fatalf("start with no image: %v", err)
	}
	if n := len(f.callsOf("create")); n != 0 {
		t.Fatalf("%d containers made with no image", n)
	}
	for range 2 {
		p, err := s.StartServer(ctxT(t), "echo", nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := p.Close(); err != nil {
			t.Fatal(err)
		}
	}
	// The starter is made once: the image's environment is read by the start
	// that made it alone.
	if n := len(f.callsOf("image", "inspect", "--format", "{{json .Config.Env}}")); n != 1 {
		t.Errorf("the image's environment was read %d times, want 1", n)
	}
}

// TestTheImageIsResolvedOnce: the tag is looked up once, and the environment
// and the containers are taken from the content id it named then.
func TestTheImageIsResolvedOnce(t *testing.T) {
	f := newFake(t)
	s := newSet(t, options(t, f), plain("echo"))
	p, err := s.StartServer(ctxT(t), "echo", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	var named []string
	for _, c := range f.callsOf("image", "inspect") {
		named = append(named, c.args[len(c.args)-1])
	}
	if len(named) < 2 || named[0] != "example/serve:1" {
		t.Fatalf("images inspected %q, want the tag first and then the id", named)
	}
	for _, ref := range named[1:] {
		if ref != testImageID {
			t.Errorf("images inspected %q, want the tag once", named)
		}
	}
	for _, c := range f.callsOf("create") {
		if !slices.Contains(c.args, testImageID) || slices.Contains(c.args, "example/serve:1") {
			t.Errorf("create is not from the id: %q", c.args)
		}
	}
}

// TestAnImageInspectsOwnErrorIsKept: a failure that is not a missing image says
// what docker said, and nothing about pulling.
func TestAnImageInspectsOwnErrorIsKept(t *testing.T) {
	f := newFake(t)
	f.failImage = "permission denied while trying to connect to the Docker daemon socket"
	s := newSet(t, options(t, f), plain("echo"))
	_, err := s.StartServer(ctxT(t), "echo", nil)
	if err == nil || !strings.Contains(err.Error(), f.failImage) || strings.Contains(err.Error(), "pulled") {
		t.Errorf("start: %v", err)
	}
}

func TestAnUnknownServerIsNoServer(t *testing.T) {
	f := newFake(t)
	s := newSet(t, options(t, f), plain("echo"))
	if _, err := s.StartServer(ctxT(t), "other", nil); !errors.Is(err, workspace.ErrNoServer) {
		t.Errorf("got %v", err)
	}
	if _, ok := s.Place("other"); ok {
		t.Error("a place of a server the set does not hold")
	}
}

func TestNewRefuses(t *testing.T) {
	with := func(f func(*Unit)) []Unit {
		u := secretive("api", "api.example.com")
		f(&u)
		return []Unit{u}
	}
	tests := []struct {
		name  string
		units []Unit
		proxy bool
		want  string
	}{
		{"name", with(func(u *Unit) { u.Name = "A_b" }), true, "want 1 to 32"},
		{"twice", []Unit{plain("a"), plain("a")}, true, "given twice"},
		{"no command", with(func(u *Unit) { u.Command = nil }), true, "no command"},
		{"empty program", with(func(u *Unit) { u.Command = []string{""} }), true, "no command"},
		{"env name", with(func(u *Unit) { u.Env = map[string]string{"A=B": "x"} }), true, "not a variable name"},
		{"secret name", with(func(u *Unit) { u.Secrets = map[string]Secret{secretValue: Value("x")} }), true, "a secret's name is not"},
		{"both", with(func(u *Unit) { u.Env = map[string]string{"TOKEN": "x"} }), true, "TOKEN is given both"},
		{"no way to read a secret", with(func(u *Unit) { u.Secrets = map[string]Secret{"TOKEN": nil} }), true, "secret TOKEN has nothing"},
		{"no hosts", with(func(u *Unit) { u.Hosts = nil }), true, "no network"},
		{"any host", with(func(u *Unit) { u.Hosts = []string{"api.example.com", "*"} }), true, `the host "*"`},
		{"no proxy", with(func(u *Unit) {}), false, "Options.Proxy"},
		{"root", with(func(u *Unit) { u.User = "0:0" }), true, "root"},
		{"no image", with(func(u *Unit) { u.Image = "" }), true, "image is required"},
		{"host", with(func(u *Unit) { u.Hosts = []string{"https://a.example.com"} }), true, "network host"},
		{"runtime", with(func(u *Unit) { u.Runtime = "vm" }), true, "not runsc, kata or runc"},
		{"limits", with(func(u *Unit) { u.Limits.PIDs = -1 }), true, "pids"},
		{"reserved", with(func(u *Unit) { u.Secrets = map[string]Secret{"PATH": Value(secretValue)} }), true, "cannot be a secret"},
		{"a secret and a tag", with(func(u *Unit) { u.Image = "example/serve:1" }), true, "must be named by digest"},
		{"a secret and a short digest", with(func(u *Unit) { u.Image = "serve@sha256:abc" }), true, "must be named by digest"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFake(t)
			o := options(t, f)
			if !tt.proxy {
				o.Proxy = nil
			}
			_, err := New(tt.units, o)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("got %v, want an error holding %q", err, tt.want)
			}
			if strings.Contains(err.Error(), "s3cr3t") {
				t.Errorf("the error holds a secret: %v", err)
			}
			if calls := f.recorded(); len(calls) != 0 {
				t.Errorf("New ran docker: %q", calls)
			}
		})
	}
}

func TestServersSayWhichHoldSecrets(t *testing.T) {
	f := newFake(t)
	b := secretive("b", "b.example.com")
	b.Description = "the b"
	s := newSet(t, options(t, f), b, plain("a"))
	got, err := s.Servers(ctxT(t))
	if err != nil {
		t.Fatal(err)
	}
	want := []workspace.Server{{Name: "a"}, {Name: "b", Description: "the b", Secrets: true}}
	if !slices.Equal(got, want) {
		t.Errorf("got %+v", got)
	}
	if calls := f.recorded(); len(calls) != 0 {
		t.Errorf("listing ran docker: %q", calls)
	}
}

func TestPlace(t *testing.T) {
	f := newFake(t)
	a := secretive("a", "a.example.com")
	s := newSet(t, options(t, f), a, plain("b"))
	p, ok := s.Place("a")
	if !ok {
		t.Fatal("no place")
	}
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	if p.Isolation.Runtime != workspace.RuntimeRunsc || p.Isolation.User != "1000:1000" || p.Isolation.Reach != workspace.ReachAll {
		t.Errorf("isolation %+v", p.Isolation)
	}
	if p.Network.Mode != workspace.NetworkAllow || !slices.Equal(p.Network.Hosts, []string{"a.example.com"}) {
		t.Errorf("network %+v", p.Network)
	}
	for _, m := range p.Files.Mounts {
		if m.Role != workspace.RoleTmp {
			t.Errorf("a mount that is no tmpfs: %+v", m)
		}
	}
	if len(p.Files.Mounts) != 2 {
		t.Errorf("mounts %+v", p.Files.Mounts)
	}
	if p.Secrets == nil || p.Secrets.Source != workspace.SourceMade || !slices.Equal(p.Secrets.Names, []string{"TOKEN"}) {
		t.Errorf("secrets %+v", p.Secrets)
	}
	if p.Limits.CPUs != DefaultCPUs || p.Limits.MemoryBytes != DefaultMemoryBytes || p.Limits.PIDs != int(DefaultPIDs) {
		t.Errorf("limits %+v", p.Limits)
	}
	data, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "s3cr3t") {
		t.Errorf("the statement holds the secret: %s", data)
	}
	b, _ := s.Place("b")
	if b.Network.Mode != workspace.NetworkNone || b.Secrets != nil {
		t.Errorf("b: %+v %+v", b.Network, b.Secrets)
	}
	if calls := f.recorded(); len(calls) != 0 {
		t.Errorf("Place ran docker: %q", calls)
	}
}

func TestTheDefaultUserIsThisProcess(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("running as root, which a unit refuses")
	}
	u := plain("a")
	u.User = ""
	s := newSet(t, options(t, newFake(t)), u)
	p, _ := s.Place("a")
	if want := fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()); p.Isolation.User != want {
		t.Errorf("user %q, want %q", p.Isolation.User, want)
	}
}

func TestDigest(t *testing.T) {
	f := newFake(t)
	digest := func(units ...Unit) string {
		t.Helper()
		return newSet(t, options(t, f), units...).Digest()
	}
	base := func() Unit {
		u := secretive("api", "api.example.com")
		u.Description = "d"
		u.Env = map[string]string{"A": "1", "B": "2"}
		return u
	}
	first := digest(base())

	// The documented canonical form.
	canon := `[{"name":"api","description":"d","image":"` + pinned + `","command":["serve"],"env":[["A","1"],["B","2"]],"secrets":["TOKEN"],"hosts":["api.example.com"],"runtime":"runsc","runtime_name":"","user":"1000:1000","cpus":1,"memory_bytes":1073741824,"pids":256}]`
	sum := sha256.Sum256([]byte(canon))
	if want := "sha256:" + hex.EncodeToString(sum[:]); first != want {
		t.Errorf("digest %s, want that of %s", first, canon)
	}

	other := base()
	other.Secrets = map[string]Secret{"TOKEN": Value("another value")}
	if digest(other) != first {
		t.Error("a secret's value is in the digest")
	}
	a, b := plain("a"), plain("b")
	if digest(a, b) != digest(b, a) {
		t.Error("the order of the units changes the digest")
	}
	changes := map[string]func(*Unit){
		"name":        func(u *Unit) { u.Name = "api2" },
		"description": func(u *Unit) { u.Description = "e" },
		"image":       func(u *Unit) { u.Image = "sha256:" + strings.Repeat("b", 64) },
		"command":     func(u *Unit) { u.Command = []string{"serve", "-x"} },
		"env":         func(u *Unit) { u.Env["A"] = "3" },
		"secret name": func(u *Unit) { u.Secrets = map[string]Secret{"KEY": Value(secretValue)} },
		"hosts":       func(u *Unit) { u.Hosts = []string{"other.example.com"} },
		"runtime":     func(u *Unit) { u.Runtime = container.RuntimeRunc },
		"runtimeName": func(u *Unit) { u.RuntimeName = "runsc-x" },
		"user":        func(u *Unit) { u.User = "1001:1001" },
		"cpus":        func(u *Unit) { u.Limits.CPUs = 2 },
		"memory":      func(u *Unit) { u.Limits.MemoryBytes = 1 << 29 },
		"pids":        func(u *Unit) { u.Limits.PIDs = 8 },
	}
	for name, change := range changes {
		u := base()
		change(&u)
		if digest(u) == first {
			t.Errorf("a change of %s leaves the digest", name)
		}
	}
	if digest(base(), plain("b")) == first {
		t.Error("an added unit leaves the digest")
	}
}
