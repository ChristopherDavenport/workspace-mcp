package command

import (
	"bufio"
	"bytes"
	"crypto/hmac"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/ChristopherDavenport/workspace-mcp/handshake"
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

// A serve is told of a variable the servers name that has another value there,
// or that the holder was started without, and of none that the serve lacks; by
// name, with no value.
func TestHolderSaysWhichValuesDiffer(t *testing.T) {
	const name, other = "WSMCP_HELD_TOKEN", "WSMCP_HELD"
	h := &holder{vars: []string{other, name}}
	pid := strconv.Itoa(os.Getpid())
	differs := func(name string) string {
		return name + " differs from what the holder of this workspace (process " + pid + ") was started with; its server keeps the old value until the holder ends"
	}
	without := func(name string) string {
		return "the holder of this workspace (process " + pid + ") was started without " + name + ", so the server that names it does not start until the holder ends"
	}
	type values struct{ here, there *string } // the holder's, and the serve's
	same := values{new("value-one"), new("value-one")}
	for _, tc := range []struct {
		about       string
		name, other values
		want        string
	}{
		{"the same", same, same, ""},
		{"another", values{new("value-one"), new("value-two")}, same, differs(name)},
		{"the serve's alone", values{nil, new("value-one")}, same, without(name)},
		{"the holder's alone", values{new("value-one"), nil}, same, ""},
		{"set on neither", values{}, same, ""},
		{"both kinds", values{new("value-one"), new("value-two")}, values{nil, new("value-one")}, without(other) + ". " + differs(name)},
	} {
		t.Run(tc.about, func(t *testing.T) {
			asked := holderHello{Key: []byte("a key"), Values: map[string][]byte{}}
			for name, v := range map[string]values{name: tc.name, other: tc.other} {
				t.Setenv(name, "")
				if v.here == nil {
					if err := os.Unsetenv(name); err != nil {
						t.Fatal(err)
					}
				} else {
					t.Setenv(name, *v.here)
				}
				if v.there != nil {
					asked.Values[name] = valueMAC(asked.Key, *v.there)
				}
			}
			if got := h.otherValues(asked); got != tc.want {
				t.Errorf("%q, want %q", got, tc.want)
			}
		})
	}
}

// A serve's hello gives no value of a variable, and what stands for one is new
// for each hello.
func TestAHelloGivesNoValue(t *testing.T) {
	const name, value = "WSMCP_HELD_TOKEN", "value-0123456789"
	cache, err := os.MkdirTemp("", "wsh")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(cache) })
	t.Setenv("XDG_CACHE_HOME", cache)
	t.Setenv(name, value)
	dir := t.TempDir()
	socks, err := holderSockets(dir)
	if err != nil {
		t.Fatal(err)
	}
	sock, err := holderSocket(socks)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	lines := make(chan []byte, 2)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			line, _ := bufio.NewReader(c).ReadBytes('\n')
			lines <- line
			_, _ = io.WriteString(c, `{"refused":"not this one"}`+"\n")
			c.Close()
		}
	}()
	so := ServeOptions{Dir: dir, Processes: true, Servers: []handshake.DeclaredServer{{Name: "n", Command: "/bin/true", Secrets: []string{name}}}}
	var said []holderHello
	for range 2 {
		std := Stdio{In: strings.NewReader(""), Out: io.Discard, Err: io.Discard}
		if code := throughHolder(t.Context(), so, std, Options{}); code != 1 {
			t.Fatalf("exit %d, want the refusal", code)
		}
		line := <-lines
		if bytes.Contains(line, []byte(value)) || bytes.Contains(line, []byte(base64.StdEncoding.EncodeToString([]byte(value)))) {
			t.Errorf("the hello gives the value: %s", line)
		}
		var hello holderHello
		if err := json.Unmarshal(line, &hello); err != nil {
			t.Fatal(err)
		}
		if len(hello.Key) != 32 || !hmac.Equal(hello.Values[name], valueMAC(hello.Key, value)) {
			t.Errorf("the hello: %s", line)
		}
		said = append(said, hello)
	}
	if bytes.Equal(said[0].Key, said[1].Key) || bytes.Equal(said[0].Values[name], said[1].Values[name]) {
		t.Error("two hellos say the same of the value")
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
