package connect

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const testProgram = "#!/bin/sh\necho test program\n"

func sumOf(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func dialer(f *fakeRemote, path string, p Provision) *sshDialer {
	t, err := ParseSSH("ssh://box" + path)
	if err != nil {
		f.t.Fatal(err)
	}
	return &sshDialer{t: t, p: p, o: f.options()}
}

// resolved is one dialer's choice on f.
func resolved(f *fakeRemote, p Provision) (*sshChosen, error) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	return dialer(f, "/srv", p).resolve(ctx)
}

// checkCalls holds every ssh command to what each login shell reads alike:
// one line, with no "!", and no backslash but in the quoting of a quote.
func checkCalls(t *testing.T, calls []string) {
	t.Helper()
	for _, call := range calls {
		_, cmd, ok := strings.Cut(call, " -- box ")
		if !ok || !strings.HasPrefix(cmd, "sh -c '") {
			t.Errorf("not a script for sh: %q", call)
			continue
		}
		if rest := strings.ReplaceAll(cmd, `'\''`, ""); strings.ContainsAny(rest, `!\`) {
			t.Errorf("a script a login shell may read otherwise: %q", cmd)
		}
	}
}

func wantCopy(t *testing.T, f *fakeRemote, p Provision, content string) string {
	t.Helper()
	got, err := resolved(f, p)
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(f.cache(), "workspace-mcp-v1.2.3-"+sumOf(content)[:12])
	if got.program != want || got.dir != "/srv" {
		t.Fatalf("chose %+v, want %s in /srv", got, want)
	}
	b, err := os.ReadFile(want)
	if err != nil || string(b) != content {
		t.Fatalf("the copy holds %q, %v; want %q", b, err, content)
	}
	for path, mode := range map[string]os.FileMode{want: 0o700, f.cache(): 0o700} {
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != mode {
			t.Errorf("%s has mode %v (%v), want %v", path, info.Mode().Perm(), err, mode)
		}
	}
	return want
}

// The first dial copies the program, after one probe; a later one, with the
// copy in the cache, only probes; a changed copy is made again.
func TestProvisionCopies(t *testing.T) {
	f := newFakeRemote(t)
	p := programFile(t, testProgram)
	t.Setenv("WS_TEST_SECRET", "secret")

	want := wantCopy(t, f, p, testProgram)
	calls := f.calls()
	if len(calls) != 2 {
		t.Fatalf("%d ssh calls, want a probe and a copy:\n%s", len(calls), strings.Join(calls, "\n"))
	}
	checkCalls(t, calls)
	if log := f.logged(); !strings.Contains(log, "copying workspace-mcp v1.2.3 (1 MiB) to box") || !strings.Contains(log, "running workspace-mcp v1.2.3 on box: "+want) {
		t.Errorf("logged %q", log)
	}
	if got := f.cached(); !slices.Equal(got, []string{filepath.Base(want)}) {
		t.Errorf("the cache holds %v", got)
	}
	env, err := os.ReadFile(filepath.Join(f.dir, "env"))
	if err != nil || strings.Contains(string(env), "WS_TEST_SECRET") || !strings.Contains(string(env), "PATH=") {
		t.Errorf("ssh's environment (%v): %s", err, env)
	}

	f.reset()
	wantCopy(t, f, p, testProgram)
	if calls := f.calls(); len(calls) != 1 {
		t.Errorf("%d ssh calls with the copy cached, want the probe alone", len(calls))
	}
	if log := f.logged(); strings.Contains(log, "copying") || !strings.Contains(log, "the cached copy") {
		t.Errorf("logged %q", log)
	}

	// One byte of the cached file changed.
	if err := os.WriteFile(want, []byte(strings.Replace(testProgram, "test", "tEst", 1)), 0o700); err != nil {
		t.Fatal(err)
	}
	f.reset()
	wantCopy(t, f, p, testProgram)
	if calls := f.calls(); len(calls) != 2 {
		t.Errorf("%d ssh calls with a changed copy, want a probe and a copy", len(calls))
	}

	// A copy that cannot be run is made again too, and a link in its place
	// is replaced rather than written through.
	if err := os.Chmod(want, 0o600); err != nil {
		t.Fatal(err)
	}
	wantCopy(t, f, p, testProgram)
	other := filepath.Join(f.dir, "other")
	if err := os.WriteFile(other, []byte(testProgram), 0o700); err != nil {
		t.Fatal(err)
	}
	os.Remove(want)
	if err := os.Symlink(other, want); err != nil {
		t.Fatal(err)
	}
	f.reset()
	wantCopy(t, f, p, testProgram)
	if info, err := os.Lstat(want); err != nil || !info.Mode().IsRegular() {
		t.Errorf("the link was not replaced: %v, %v", info, err)
	}
}

// A development build's copy is named by its checksum alone.
func TestProvisionDevelName(t *testing.T) {
	for _, version := range []string{"", "(devel)"} {
		f := newFakeRemote(t)
		f.program("workspace-mcp", "echo workspace-mcp "+version)
		p := programFile(t, testProgram)
		p.Version = version
		got, err := resolved(f, p)
		if err != nil {
			t.Fatal(err)
		}
		if want := filepath.Join(f.cache(), "workspace-mcp-"+sumOf(testProgram)[:12]); got.program != want {
			t.Errorf("version %q: chose %s, want %s", version, got.program, want)
		}
	}
}

// A cache another could write, or that is not the user's directory, is not
// used, though a program on the PATH would do.
func TestProvisionRefusesAnUnsafeCache(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		make       func(t *testing.T, f *fakeRemote)
	}{
		{"a link", "is a symbolic link", func(t *testing.T, f *fakeRemote) {
			must(t, os.MkdirAll(filepath.Join(f.home, ".cache"), 0o700))
			must(t, os.Mkdir(filepath.Join(f.dir, "elsewhere"), 0o700))
			must(t, os.Symlink(filepath.Join(f.dir, "elsewhere"), f.cache()))
		}},
		{"group writable", "is writable by its group", func(t *testing.T, f *fakeRemote) {
			must(t, os.MkdirAll(f.cache(), 0o700))
			must(t, os.Chmod(f.cache(), 0o770))
		}},
		{"world writable", "is writable by others", func(t *testing.T, f *fakeRemote) {
			must(t, os.MkdirAll(f.cache(), 0o700))
			must(t, os.Chmod(f.cache(), 0o707))
		}},
		{"a file", "is not a directory", func(t *testing.T, f *fakeRemote) {
			must(t, os.MkdirAll(filepath.Join(f.home, ".cache"), 0o700))
			must(t, os.WriteFile(f.cache(), nil, 0o600))
		}},
		{"another's", "belongs to another user", func(t *testing.T, f *fakeRemote) {
			// id says the remote's user is one who does not own the cache.
			f.program("id", "echo 1234567")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeRemote(t)
			f.program("workspace-mcp", "echo workspace-mcp v1.2.3")
			tc.make(t, f)
			got, err := resolved(f, programFile(t, testProgram))
			if err == nil {
				t.Fatalf("chose %+v", got)
			}
			if !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), f.cache()) {
				t.Errorf("%v: want it to name the cache and hold %q", err, tc.want)
			}
			if calls := f.calls(); len(calls) != 1 {
				t.Errorf("%d ssh calls, want the probe alone", len(calls))
			}
		})
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// A remote the file is not for runs the program of the same version on its
// PATH, and none other.
func TestProvisionFromThePath(t *testing.T) {
	other := "arm64"
	if runtime.GOARCH == "arm64" {
		other = "amd64"
	}
	for _, tc := range []struct {
		name, version, says string // says is the PATH program's answer to version
		prefix              []string
		want                string // of the error; empty for a program chosen
		calls               int    // the probe, and the version when it is asked
	}{
		{name: "same version", version: "v1.2.3", says: "workspace-mcp v1.2.3", calls: 2},
		{name: "with a prefix", version: "v1.2.3", says: "dax workspace-mcp v1.2.3", prefix: []string{"workspace-mcp"}, calls: 2},
		{name: "another version", version: "v1.2.3", says: "workspace-mcp v1.2.30", want: `says "workspace-mcp v1.2.30", not v1.2.3`, calls: 2},
		{name: "none", version: "v1.2.3", want: "its PATH has no workspace-mcp", calls: 1},
		{name: "a development build", version: "(devel)", says: "workspace-mcp (devel)", want: "a development build takes no program", calls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeRemote(t)
			var onPath string
			if tc.says != "" {
				onPath = f.program("workspace-mcp", `[ "$*" = '`+strings.Join(append(slices.Clone(tc.prefix), "version"), " ")+`' ] && echo '`+tc.says+`'`)
			}
			p := programFile(t, testProgram)
			p.GOARCH, p.Version, p.Prefix = other, tc.version, tc.prefix
			got, err := resolved(f, p)
			switch {
			case tc.want == "" && err != nil:
				t.Fatal(err)
			case tc.want == "":
				if got.program != onPath {
					t.Errorf("chose %s, want %s", got.program, onPath)
				}
			case err == nil:
				t.Fatalf("chose %+v", got)
			default:
				for _, want := range []string{tc.want, "the remote, which is " + runtime.GOOS + "/" + runtime.GOARCH, "is for " + runtime.GOOS + "/" + other} {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("%v: want it to hold %q", err, want)
					}
				}
			}
			calls := f.calls()
			if len(calls) != tc.calls {
				t.Errorf("%d ssh calls, want %d:\n%s", len(calls), tc.calls, strings.Join(calls, "\n"))
			}
			checkCalls(t, calls)
			if got := f.cached(); got != nil {
				t.Errorf("the cache holds %v", got)
			}
		})
	}
}

// The program on the remote's PATH is not run when a copy is used.
func TestProvisionDoesNotRunThePathProgram(t *testing.T) {
	f := newFakeRemote(t)
	ran := filepath.Join(f.dir, "ran")
	f.program("workspace-mcp", ": > '"+ran+"'; echo workspace-mcp v1.2.3")
	p := programFile(t, testProgram)
	wantCopy(t, f, p, testProgram) // copied
	wantCopy(t, f, p, testProgram) // cached
	if _, err := os.Stat(ran); err == nil {
		t.Error("the program on the PATH was run")
	}
}

// Asking the version of a program on the PATH is bounded.
func TestProvisionBoundsThePathVersion(t *testing.T) {
	defer func(d time.Duration) { versionTimeout = d }(versionTimeout)
	versionTimeout = 500 * time.Millisecond
	f := newFakeRemote(t)
	f.program("workspace-mcp", "exec sleep 100")
	_, err := resolved(f, Provision{Name: "workspace-mcp", Version: "v1.2.3"})
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "asking the version of") {
		t.Errorf("%v", err)
	}
}

// With no file to copy, the PATH program is all there is, and the refusal
// says how to install one.
func TestProvisionWithNoFile(t *testing.T) {
	f := newFakeRemote(t)
	p := Provision{Name: "workspace-mcp", Version: "v1.2.3"}
	_, err := resolved(f, p)
	if err == nil || !strings.Contains(err.Error(), "go install github.com/ChristopherDavenport/workspace-mcp/cmd/workspace-mcp@v1.2.3") || !strings.Contains(err.Error(), "ssh box command -v workspace-mcp") {
		t.Fatalf("%v", err)
	}
	onPath := f.program("workspace-mcp", "echo workspace-mcp v1.2.3")
	got, err := resolved(f, p)
	if err != nil || got.program != onPath {
		t.Fatalf("%+v, %v", got, err)
	}
	if _, err := os.Stat(f.cache()); err == nil {
		t.Error("a cache was made with nothing to copy")
	}
}

// shasum stands in for sha256sum; with neither, nothing is copied.
func TestProvisionChecksumPrograms(t *testing.T) {
	f := newFakeRemote(t)
	if _, err := os.Stat(filepath.Join(f.bin, "shasum")); err != nil {
		t.Skip("no shasum")
	}
	p := programFile(t, testProgram)
	f.remove("sha256sum")
	wantCopy(t, f, p, testProgram)
	f.reset()
	wantCopy(t, f, p, testProgram)
	if calls := f.calls(); len(calls) != 1 {
		t.Errorf("%d ssh calls with the copy cached", len(calls))
	}

	f.remove("shasum")
	_, err := resolved(f, p)
	if err == nil || !strings.Contains(err.Error(), "neither sha256sum nor shasum") {
		t.Fatalf("%v", err)
	}
	onPath := f.program("workspace-mcp", "echo workspace-mcp v1.2.3")
	got, err := resolved(f, p)
	if err != nil || got.program != onPath {
		t.Fatalf("%+v, %v", got, err)
	}
}

// What the login shell prints before the probe's answer is passed over, up to
// a bound.
func TestProvisionBanner(t *testing.T) {
	for _, banner := range []string{"Welcome to box\nuname=Plan9 mips\n\n", "no newline after this: ", strings.Repeat("x\n", sshNoiseBound/2-100)} {
		f := newFakeRemote(t)
		f.set("banner", banner)
		wantCopy(t, f, programFile(t, testProgram), testProgram)
	}
	for _, banner := range []string{"noise starts here\n" + strings.Repeat("x\n", sshNoiseBound), strings.Repeat("y", sshNoiseBound+1)} {
		f := newFakeRemote(t)
		f.set("banner", banner)
		_, err := resolved(f, programFile(t, testProgram))
		if err == nil || !strings.Contains(err.Error(), "more than 65536 bytes before answering") {
			t.Fatalf("%v", err)
		}
		if strings.Contains(banner, "noise starts") && !strings.Contains(err.Error(), "noise starts here") {
			t.Errorf("%v: want it to say what the noise was", err)
		}
	}
}

// The scripts run whatever the login shell is.
func TestProvisionLoginShells(t *testing.T) {
	for _, shell := range []string{"bash", "dash", "zsh", "fish", "csh", "tcsh"} {
		t.Run(shell, func(t *testing.T) {
			path, err := exec.LookPath(shell)
			if err != nil {
				t.Skipf("no %s", shell)
			}
			f := newFakeRemote(t)
			f.set("shell", path)
			wantCopy(t, f, programFile(t, testProgram), testProgram)
		})
	}
}

// A path under the home is resolved from what the probe says, and a HOME that
// could not be quoted is refused.
func TestProvisionHome(t *testing.T) {
	f := newFakeRemote(t)
	p := programFile(t, testProgram)
	for path, want := range map[string]string{"/~/": f.home, "/~/a b/c": f.home + "/a b/c", "/abs": "/abs"} {
		got, err := dialer(f, path, p).resolve(context.Background())
		if err != nil || got.dir != want {
			t.Errorf("%s: %+v, %v; want %s", path, got, err, want)
		}
	}
	for _, home := range []string{"relative", "/a'b", "/a!b", ""} {
		f := newFakeRemote(t)
		// The remote's HOME is set by its login shell.
		sh := filepath.Join(f.dir, "login")
		must(t, os.WriteFile(sh, []byte("#!/bin/sh\nHOME=\""+home+"\" exec sh \"$@\"\n"), 0o700))
		f.set("shell", sh)
		got, err := resolved(f, p)
		if err == nil || !strings.Contains(err.Error(), "the remote's HOME") {
			t.Errorf("HOME %q: %+v, %v", home, got, err)
		}
	}
}

// The values that come from the remote are checked.
func TestProvisionChecksWhatTheRemoteSays(t *testing.T) {
	f := newFakeRemote(t)
	f.program("uname", `echo 'Linux x86_64; id'`)
	_, err := resolved(f, programFile(t, testProgram))
	if err == nil || !strings.Contains(err.Error(), "names no platform") {
		t.Errorf("%v", err)
	}

	f = newFakeRemote(t)
	bad := filepath.Join(f.dir, "it's")
	must(t, os.Mkdir(bad, 0o700))
	must(t, os.WriteFile(filepath.Join(bad, "workspace-mcp"), []byte("#!/bin/sh\necho workspace-mcp v1.2.3\n"), 0o700))
	sh := filepath.Join(f.dir, "login")
	must(t, os.WriteFile(sh, []byte("#!/bin/sh\nPATH=\""+bad+":$PATH\" exec sh \"$@\"\n"), 0o700))
	f.set("shell", sh)
	_, err = resolved(f, Provision{Name: "workspace-mcp", Version: "v1.2.3"})
	if err == nil || !strings.Contains(err.Error(), "is not an absolute path that can be run") {
		t.Errorf("%v", err)
	}
}

// After a copy, copies of the same program unused for 30 days are removed;
// the rest stay.
func TestProvisionRemovesOldCopies(t *testing.T) {
	f := newFakeRemote(t)
	must(t, os.MkdirAll(f.cache(), 0o700))
	old := time.Now().Add(-40 * 24 * time.Hour)
	for name, when := range map[string]time.Time{
		"workspace-mcp-v1.0.0-aaaaaaaaaaaa": old,
		"workspace-mcp-tmp.abcdef":          old,
		"workspace-mcp-v1.2.2-bbbbbbbbbbbb": time.Now().Add(-20 * 24 * time.Hour),
		"dax-v0.0.1-cccccccccccc":           old,
	} {
		path := filepath.Join(f.cache(), name)
		must(t, os.WriteFile(path, nil, 0o700))
		must(t, os.Chtimes(path, when, when))
	}
	p := programFile(t, testProgram)
	want := filepath.Base(wantCopy(t, f, p, testProgram))
	all := []string{"dax-v0.0.1-cccccccccccc", "workspace-mcp-v1.2.2-bbbbbbbbbbbb", want}
	slices.Sort(all)
	if got := f.cached(); !slices.Equal(got, all) {
		t.Errorf("the cache holds %v, want %v", got, all)
	}

	// A copy that is used is touched, so that it is not removed.
	path := filepath.Join(f.cache(), want)
	must(t, os.Chtimes(path, old, old))
	wantCopy(t, f, p, testProgram)
	if info, err := os.Stat(path); err != nil || time.Since(info.ModTime()) > time.Hour {
		t.Errorf("the used copy was not touched: %v", err)
	}
}

// Two dialers that copy at the same time both end with the right file.
func TestProvisionTwoAtOnce(t *testing.T) {
	content := testProgram + strings.Repeat("# padding\n", 200_000)
	f := newFakeRemote(t)
	p := programFile(t, content)
	var wg sync.WaitGroup
	got := make([]*sshChosen, 4)
	errs := make([]error, len(got))
	for i := range got {
		wg.Go(func() { got[i], errs[i] = resolved(f, p) })
	}
	wg.Wait()
	for i := range got {
		if errs[i] != nil {
			t.Fatal(errs[i])
		}
		if got[i].program != got[0].program {
			t.Errorf("chose %s and %s", got[i].program, got[0].program)
		}
	}
	b, err := os.ReadFile(got[0].program)
	if err != nil || string(b) != content {
		t.Errorf("the copy holds %d bytes of %d, %v", len(b), len(content), err)
	}
	if names := f.cached(); len(names) != 1 {
		t.Errorf("the cache holds %v", names)
	}
}

// A file that does not arrive whole is not put in place.
func TestProvisionRefusesAShortCopy(t *testing.T) {
	f := newFakeRemote(t)
	cat, err := exec.LookPath("cat")
	must(t, err)
	f.program("cat", cat+` "$@" | `+"head -c 5")
	got, err := resolved(f, programFile(t, testProgram))
	if err == nil || !strings.Contains(err.Error(), "copying the program") || !strings.Contains(err.Error(), "did not arrive whole") {
		t.Fatalf("%+v, %v", got, err)
	}
	if names := f.cached(); names != nil {
		t.Errorf("the cache holds %v", names)
	}
}

// The platform of a file that is given none is read from its header.
func TestProvisionReadsTheHeader(t *testing.T) {
	self, err := os.Executable()
	must(t, err)
	l, err := Provision{File: self, Name: "x"}.open()
	if err != nil {
		t.Fatal(err)
	}
	l.f.Close()
	if want := []string{runtime.GOOS + "/" + runtime.GOARCH}; !slices.Equal(l.platforms, want) {
		t.Errorf("platforms %v, want %v", l.platforms, want)
	}
	p := programFile(t, testProgram)
	p.GOOS, p.GOARCH = "", ""
	if _, err := p.open(); err == nil || !strings.Contains(err.Error(), "give its GOOS and GOARCH") {
		t.Errorf("a script's platform: %v", err)
	}
}

func TestProvisionCheck(t *testing.T) {
	for _, p := range []Provision{
		{},
		{Name: "a b"},
		{Name: "-x"},
		{Name: "a/b"},
		{Name: "x", Version: "v1 2"},
		{Name: "x", Prefix: []string{""}},
		{Name: "x", Prefix: []string{"a'b"}},
	} {
		if err := p.check(); err == nil {
			t.Errorf("%+v passed the check", p)
		}
	}
	for _, p := range []Provision{
		{Name: "dax", Version: "v0.0.80", Prefix: []string{"workspace-mcp"}},
		{Name: "workspace-mcp", Version: "(devel)"},
		{Name: "workspace-mcp", Version: "v0.0.6-0.20261215000000-abcdef012345+dirty"},
	} {
		if err := p.check(); err != nil {
			t.Errorf("%+v: %v", p, err)
		}
	}
}
