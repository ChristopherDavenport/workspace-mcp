package command

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// A holder takes a serve of its own program and options and no other, and says
// what differs without a value of it.
func TestHolderRefuses(t *testing.T) {
	config := func(change func(*ServeOptions)) json.RawMessage {
		c := ServeOptions{Dir: "/w", Host: "box"}
		if change != nil {
			change(&c)
		}
		b, err := json.Marshal(c)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	h := &holder{hello: holderHello{Program: "aaa", Version: "v1", Config: config(nil)}}
	for _, tc := range []struct {
		name  string
		asked holderHello
		want  string // "" is not refused
	}{
		{"the same", holderHello{Program: "aaa", Version: "v1", Config: config(nil)}, ""},
		{"another version", holderHello{Program: "bbb", Version: "v2", Config: config(nil)}, "another version of the program (v1; this one is v2)"},
		{"another build of one version", holderHello{Program: "bbb", Version: "v1", Config: config(nil)}, "another version of the program"},
		{"other options", holderHello{Program: "aaa", Version: "v1", Config: config(func(c *ServeOptions) { c.Host, c.MaxRead = "secret-name", 1 })}, "other options (Host, MaxRead)"},
		{"another directory", holderHello{Program: "aaa", Version: "v1", Config: config(func(c *ServeOptions) { c.Dir = "/other" })}, "other options (Dir)"},
		{"what cannot be read", holderHello{Program: "aaa", Version: "v1", Config: json.RawMessage(`[]`)}, "cannot be read"},
	} {
		got := h.refuses(tc.asked)
		if (got == "") != (tc.want == "") || !strings.Contains(got, tc.want) {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
		if strings.Contains(got, "secret-name") {
			t.Errorf("%s repeats a value: %q", tc.name, got)
		}
	}
}

// A holder keeps what every serve gives its commands of its starter's
// environment, the workspace's own variables among them, and nothing of the
// connection's.
func TestHolderEnv(t *testing.T) {
	kept := []string{"HOME=/h", "PATH=/bin", "LC_ALL=C", "LANG=en", "GOFLAGS=-mod=mod", "FOO=bar", "XDG_CACHE_HOME=/c"}
	dropped := []string{"A_TOKEN=x", "DB_PASSWORD=x", "SSH_CONNECTION=1 2", "SSH_AUTH_SOCK=/s", "SSH_TTY=/dev/pts/1", "DISPLAY=:0",
		"WAYLAND_DISPLAY=w", "XDG_SESSION_ID=3", "XDG_RUNTIME_DIR=/r", "DBUS_SESSION_BUS_ADDRESS=d", "TERM=xterm", "TMUX=/t"}
	if got := holderEnv(slices.Concat(kept, dropped)); !slices.Equal(got, kept) {
		t.Errorf("%q, want %q", got, kept)
	}
	if got := holderEnv(nil); got == nil {
		t.Error("nil, which a command takes as this process's whole environment")
	}
}

// Where nothing can be made under the user's cache directory, as for a
// container's user with no home, the holder's socket is under /tmp.
func TestHolderSocketWithoutACacheDirectory(t *testing.T) {
	// A short path, so that it is not for its length that it is passed over.
	f, err := os.CreateTemp("/tmp", "ws-no-home-")
	if err != nil {
		t.Fatal(err)
	}
	file := f.Name()
	t.Cleanup(func() { _ = os.Remove(file) })
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", file)
	t.Setenv("XDG_CACHE_HOME", file)
	socks, err := holderSockets(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sock, err := holderSocket(socks)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(sock)
	if !strings.HasPrefix(dir, "/tmp/workspace-mcp-hold-") {
		t.Fatalf("the socket is %s", sock)
	}
	if fi, err := os.Lstat(dir); err != nil || !fi.IsDir() || fi.Mode().Perm() != 0o700 {
		t.Errorf("%s: %v", dir, err)
	}
}
