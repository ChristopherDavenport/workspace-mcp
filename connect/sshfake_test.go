package connect

// A fake ssh, for the tests of the ssh dialer: it drops the options and runs
// the command with a shell as sshd would, on this machine, with a home and a
// PATH of its own. Nothing here reaches another machine.

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeRemote is a remote of the fake ssh.
type fakeRemote struct {
	t *testing.T
	// dir holds the fake ssh and what drives it: "refuse" (ssh's own
	// failure, its standard error), "banner" (what the login shell prints
	// first) and "shell" (the login shell).
	dir, home, bin, ssh string
	// grace is the options', the default when zero.
	grace time.Duration

	mu   sync.Mutex
	logs []string
}

// remoteTools are the programs on the fake remote's PATH.
var remoteTools = []string{
	"sh", "bash", "uname", "mkdir", "ls", "id", "mktemp", "cat", "chmod", "mv",
	"find", "rm", "touch", "sha256sum", "shasum", "env", "head", "sleep", "git",
}

func newFakeRemote(t *testing.T) *fakeRemote {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeRemote{t: t, dir: dir, home: filepath.Join(dir, "home"), bin: filepath.Join(dir, "bin"), ssh: filepath.Join(dir, "ssh")}
	for _, d := range []string{f.home, f.bin} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range remoteTools {
		path, err := exec.LookPath(name)
		if err != nil {
			continue
		}
		if err := os.Symlink(path, filepath.Join(f.bin, name)); err != nil {
			t.Fatal(err)
		}
	}
	script := strings.ReplaceAll(`#!/bin/sh
d='@DIR@'
env > "$d/env"
# One line for each call: a script is one line.
printf '%s\n' "$*" >> "$d/calls"
if [ -f "$d/refuse" ]; then cat "$d/refuse" >&2; exit 255; fi
while [ $# -gt 0 ]; do
  case $1 in
    --) shift; break;;
    -o|-p) shift 2;;
    *) shift;;
  esac
done
shift
cmd=$1
shell="$d/bin/sh"
[ -f "$d/shell" ] && shell=$(cat "$d/shell")
[ -f "$d/banner" ] && cat "$d/banner"
cd "$d/home" || exit 255
HOME="$d/home" PATH="$d/bin" exec "$shell" -c "$cmd"
`, "@DIR@", dir)
	if err := os.WriteFile(f.ssh, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return f
}

// set writes the file name that drives the fake ssh.
func (f *fakeRemote) set(name, content string) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.dir, name), []byte(content), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fakeRemote) unset(name string) { os.Remove(filepath.Join(f.dir, name)) }

// remove takes a program off the remote's PATH.
func (f *fakeRemote) remove(names ...string) {
	for _, name := range names {
		os.Remove(filepath.Join(f.bin, name))
	}
}

// program puts a script on the remote's PATH.
func (f *fakeRemote) program(name, body string) string {
	f.t.Helper()
	path := filepath.Join(f.bin, name)
	os.Remove(path)
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil {
		f.t.Fatal(err)
	}
	return path
}

// calls are the arguments of each ssh run so far, one line each, and reset
// forgets them.
func (f *fakeRemote) calls() []string {
	b, err := os.ReadFile(filepath.Join(f.dir, "calls"))
	if err != nil {
		return nil
	}
	return strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
}

func (f *fakeRemote) reset() { f.unset("calls"); f.mu.Lock(); f.logs = nil; f.mu.Unlock() }

func (f *fakeRemote) log(line string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.logs = append(f.logs, line)
}

func (f *fakeRemote) logged() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(f.logs, "\n")
}

func (f *fakeRemote) cache() string { return filepath.Join(f.home, ".cache", "workspace-mcp") }

// cached are the names of the files in the remote's cache.
func (f *fakeRemote) cached() []string {
	entries, err := os.ReadDir(f.cache())
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

func (f *fakeRemote) options() SSHOptions {
	return SSHOptions{Program: f.ssh, Log: f.log, grace: f.grace}
}

// programFile is a local program file to copy, of this machine's platform,
// and the provision of it.
func programFile(t *testing.T, content string) Provision {
	t.Helper()
	path := filepath.Join(t.TempDir(), "program")
	if err := os.WriteFile(path, []byte(content), 0o700); err != nil {
		t.Fatal(err)
	}
	return Provision{File: path, GOOS: runtime.GOOS, GOARCH: runtime.GOARCH, Name: "workspace-mcp", Version: "v1.2.3"}
}
