package command

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	workspace "github.com/ChristopherDavenport/agentworkspace"

	"github.com/ChristopherDavenport/workspace-mcp/box"
	"github.com/ChristopherDavenport/workspace-mcp/toolset"
)

// shortDir is a directory of ours with a path short enough for a socket.
func shortDir(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("", "wl")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	return d
}

func TestListenAddressesAreThisMachinesOnly(t *testing.T) {
	long := "unix:/tmp/" + strings.Repeat("a", 100)
	for addr, ok := range map[string]bool{
		"127.0.0.1:0":        true,
		"[::1]:8080":         true,
		"localhost:9":        true,
		"unix:/tmp/x.sock":   true,
		"0.0.0.0:8080":       false,
		":8080":              false,
		"192.168.1.5:80":     false,
		"example.com:80":     false,
		"127.0.0.1":          false,
		"127.0.0.1:99999":    false,
		"127.0.0.1:port":     false,
		"unix:@abstract":     false,
		"unix:relative.sock": false,
		"unix:":              false,
		long:                 false,
	} {
		_, err := parseListen(addr)
		if (err == nil) != ok {
			t.Errorf("--listen %q: %v, want ok=%v", addr, err, ok)
		}
	}
}

func TestListenFlagsRefuseWhatNoRunCouldUse(t *testing.T) {
	dir := shortDir(t)
	out := shortDir(t)
	for name, tc := range map[string]struct {
		lf listenFlags
		ok bool
	}{
		"none":                {listenFlags{}, true},
		"token alone":         {listenFlags{tokenFile: filepath.Join(out, "t")}, false},
		"tcp without token":   {listenFlags{addr: "127.0.0.1:0", idle: time.Minute, maxSessions: 1}, false},
		"tcp":                 {listenFlags{addr: "127.0.0.1:0", tokenFile: filepath.Join(out, "t"), idle: time.Minute, maxSessions: 1}, true},
		"unix without token":  {listenFlags{addr: "unix:" + filepath.Join(out, "s"), idle: time.Minute, maxSessions: 1}, true},
		"token inside dir":    {listenFlags{addr: "127.0.0.1:0", tokenFile: filepath.Join(dir, "t"), idle: time.Minute, maxSessions: 1}, false},
		"socket inside dir":   {listenFlags{addr: "unix:" + filepath.Join(dir, "s"), idle: time.Minute, maxSessions: 1}, false},
		"no idle":             {listenFlags{addr: "unix:" + filepath.Join(out, "s"), maxSessions: 1}, false},
		"no sessions allowed": {listenFlags{addr: "unix:" + filepath.Join(out, "s"), idle: time.Minute}, false},
	} {
		if err := tc.lf.check(dir); (err == nil) != tc.ok {
			t.Errorf("%s: %v, want ok=%v", name, err, tc.ok)
		}
	}
}

func TestATokenFileIsMadeOrMustBeYoursAndPrivate(t *testing.T) {
	d := shortDir(t)
	path := filepath.Join(d, "token")
	tok, created, err := ensureToken(path)
	if err != nil || !created || len(tok) < 40 {
		t.Fatalf("made: %q %v %v", tok, created, err)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", fi.Mode().Perm())
	}
	if again, created, err := ensureToken(path); err != nil || created || again != tok {
		t.Errorf("read again: %q %v %v", again, created, err)
	}
	for name, mode := range map[string]os.FileMode{"group-readable": 0o640, "world-readable": 0o604, "group-writable": 0o660} {
		p := filepath.Join(d, name)
		if err := os.WriteFile(p, []byte("x\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
		if _, _, err := ensureToken(p); err == nil {
			t.Errorf("%s: taken", name)
		}
	}
	empty := filepath.Join(d, "empty")
	if err := os.WriteFile(empty, []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ensureToken(empty); err == nil {
		t.Error("an empty token file was taken")
	}
	link := filepath.Join(d, "link")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ensureToken(link); err == nil {
		t.Error("a link was taken")
	}
	if _, _, err := ensureToken(d); err == nil {
		t.Error("a directory was taken")
	}
}

func TestAUnixSocketIsPrivateAndAStaleOneIsReplaced(t *testing.T) {
	d := shortDir(t)
	path := filepath.Join(d, "s.sock")
	ln, err := listenUnix(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", fi.Mode().Perm())
	}
	if _, err := listenUnix(path); err == nil || !strings.Contains(err.Error(), "in use") {
		t.Errorf("a live socket: %v", err)
	}
	// A listener that is gone but left its file is stale.
	ul := ln.(*net.UnixListener)
	ul.SetUnlinkOnClose(false)
	ln.Close()
	if _, err := os.Lstat(path); err != nil {
		t.Fatalf("the stale socket is gone already: %v", err)
	}
	ln2, err := listenUnix(path)
	if err != nil {
		t.Fatalf("a stale socket: %v", err)
	}
	ln2.Close()
	// Anything else at the path is refused, and left.
	other := filepath.Join(d, "file")
	if err := os.WriteFile(other, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := listenUnix(other); err == nil {
		t.Error("a regular file was replaced")
	}
	if _, err := os.Stat(other); err != nil {
		t.Error("the file was removed")
	}
	// The directory must be ours and closed to others.
	open := filepath.Join(d, "open")
	if err := os.Mkdir(open, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(open, 0o777); err != nil {
		t.Fatal(err)
	}
	if _, err := listenUnix(filepath.Join(open, "s")); err == nil {
		t.Error("a world-writable directory was taken")
	}
	if _, err := listenUnix(filepath.Join(d, "missing", "s")); err == nil {
		t.Error("a missing directory was taken")
	}
}

// bareMaker builds a box server that serves sessions that make nothing.
type bareMaker struct{ workspace.Maker }

func bareServer(t *testing.T) *BoxServer {
	t.Helper()
	srv, err := box.NewServer(box.Options{
		Name: "box", Version: "test", Maker: bareMaker{},
		ExecArgv: func(context.Context, string, []string) ([]string, error) { return nil, nil },
		Request:  workspace.MakeRequest{Location: "/work/repo"},
		Offer:    func(workspace.Made) []string { return []string{"offer"} },
		Sets:     []toolset.Builder{toolset.Standard()},
	})
	if err != nil {
		t.Fatal(err)
	}
	bs := &BoxServer{Server: srv}
	t.Cleanup(func() { bs.Close() })
	return bs
}

const initializeBody = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"x","version":"1"}}}`

func initialize(t *testing.T, c *http.Client, url, token string) int {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, url, strings.NewReader(initializeBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	return resp.StatusCode
}

func TestTheListenerServesOverTCPWithTheTokenAndTellsWhereItIs(t *testing.T) {
	out, dir := shortDir(t), shortDir(t)
	bs := bareServer(t)
	var stderr bytes.Buffer
	tokenFile := filepath.Join(out, "token")
	ln, err := startListener(bs, listenFlags{addr: "localhost:0", tokenFile: tokenFile, idle: time.Minute, maxSessions: 4}, dir, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	info := ln.Info()
	if !strings.HasPrefix(info.URL, "http://127.0.0.1:") || info.TokenFile != tokenFile {
		t.Fatalf("info %+v", info)
	}
	tok, _ := os.ReadFile(tokenFile)
	token := strings.TrimSpace(string(tok))
	if s := stderr.String(); !strings.Contains(s, "listening on "+info.URL) || !strings.Contains(s, "token file "+tokenFile) || strings.Contains(s, token) {
		t.Errorf("stderr: %q", s)
	}
	if code := initialize(t, http.DefaultClient, info.URL, ""); code != http.StatusUnauthorized {
		t.Errorf("no token: %d", code)
	}
	if code := initialize(t, http.DefaultClient, info.URL, token); code != http.StatusOK {
		t.Errorf("token: %d", code)
	}
}

func TestTheListenerServesOverAUnixSocketAndRemovesItAtTheEnd(t *testing.T) {
	out, dir := shortDir(t), shortDir(t)
	bs := bareServer(t)
	sock := filepath.Join(out, "s.sock")
	var stderr bytes.Buffer
	ln, err := startListener(bs, listenFlags{addr: "unix:" + sock, idle: time.Minute, maxSessions: 4}, dir, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	if got := ln.Info(); got.Socket != sock || got.TokenFile != "" || got.URL != "" {
		t.Errorf("info %+v", got)
	}
	c := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", sock)
	}}}
	if code := initialize(t, c, "http://localhost/", ""); code != http.StatusOK {
		t.Errorf("over the socket with no token: %d", code)
	}
	if err := ln.Close(); err != nil {
		t.Error(err)
	}
	if _, err := os.Lstat(sock); !os.IsNotExist(err) {
		t.Errorf("the socket is left: %v", err)
	}
	// What a SIGTERM does: the sessions end, and the box closes clean.
	if err := bs.Close(); err != nil {
		t.Errorf("close: %v", err)
	}
}

func TestShuttingDownEndsTheSessionsAndStopsTheListener(t *testing.T) {
	out, dir := shortDir(t), shortDir(t)
	bs := bareServer(t)
	ln, err := startListener(bs, listenFlags{addr: "127.0.0.1:0", tokenFile: filepath.Join(out, "t"), idle: time.Minute, maxSessions: 4}, dir, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	tok, _ := os.ReadFile(filepath.Join(out, "t"))
	if code := initialize(t, http.DefaultClient, ln.Info().URL, strings.TrimSpace(string(tok))); code != http.StatusOK {
		t.Fatal(code)
	}
	done := make(chan error, 1)
	go func() { done <- ln.Close(); done <- bs.Close() }()
	for i := 0; i < 2; i++ {
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(30 * time.Second):
			t.Fatal("the shutdown did not finish")
		}
	}
	if _, err := net.DialTimeout("tcp", strings.TrimSuffix(strings.TrimPrefix(ln.Info().URL, "http://"), "/"), time.Second); err == nil {
		t.Error("the listener still accepts")
	}
}

func TestServeListeningEndsWithTheStdioClientOrTheContext(t *testing.T) {
	for _, tc := range []struct {
		name string
		lf   listenFlags
		end  func(cancel func(), w *io.PipeWriter)
	}{
		{"stdio hangs up", listenFlags{exitWithStdio: true}, func(_ func(), w *io.PipeWriter) { w.Close() }},
		{"context ends", listenFlags{exitWithStdio: true}, func(c func(), _ *io.PipeWriter) { c() }},
		{"stdio hangs up, listener stays", listenFlags{exitWithStdio: false}, func(c func(), w *io.PipeWriter) {
			w.Close()
			time.Sleep(200 * time.Millisecond)
			c()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, dir := shortDir(t), shortDir(t)
			bs := bareServer(t)
			lf := tc.lf
			lf.addr, lf.idle, lf.maxSessions = "unix:"+filepath.Join(out, "s"), time.Minute, 2
			ln, err := startListener(bs, lf, dir, io.Discard)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			r, w := io.Pipe()
			code := make(chan int, 1)
			go func() {
				code <- serveListening(ctx, bs, ln, lf, Stdio{In: r, Out: io.Discard, Err: io.Discard}, "box")
			}()
			time.Sleep(100 * time.Millisecond)
			tc.end(cancel, w)
			select {
			case c := <-code:
				if c != 0 {
					t.Errorf("exit %d", c)
				}
			case <-time.After(30 * time.Second):
				t.Fatal("did not end")
			}
			if _, err := os.Lstat(filepath.Join(out, "s")); !os.IsNotExist(err) {
				t.Errorf("the socket is left: %v", err)
			}
		})
	}
}

func TestTheExitLineCountsUnbroughtPeersAndNothingMore(t *testing.T) {
	if got := unbroughtLine("box", 0); got != "" {
		t.Errorf("a line for none: %q", got)
	}
	got := unbroughtLine("box", 3)
	if !strings.HasPrefix(got, "box: 3 peer place(s) held work that was not brought") || strings.Contains(got, "\n") {
		t.Errorf("the line: %q", got)
	}
}

func TestTheTokenFilesDirectoryMustBeYoursAndClosedToOthers(t *testing.T) {
	d := shortDir(t)
	open := filepath.Join(d, "open")
	if err := os.Mkdir(open, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(open, 0o770); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ensureToken(filepath.Join(open, "token")); err == nil {
		t.Error("a token was made in a group-writable directory")
	}
	if _, err := os.Lstat(filepath.Join(open, "token")); err == nil {
		t.Error("the token file was made there")
	}
	if _, _, err := ensureToken(filepath.Join(d, "missing", "token")); err == nil {
		t.Error("a token was made in a missing directory")
	}
}

func TestTheSocketAndTheTokenAreRefusedUnderAnyMountedPath(t *testing.T) {
	dir, state, lock, out := shortDir(t), shortDir(t), shortDir(t), shortDir(t)
	for name, lf := range map[string]listenFlags{
		"socket in state": {addr: "unix:" + filepath.Join(state, "s"), idle: time.Minute, maxSessions: 1},
		"socket in lock":  {addr: "unix:" + filepath.Join(lock, "s"), idle: time.Minute, maxSessions: 1},
		"token in state":  {addr: "127.0.0.1:0", tokenFile: filepath.Join(state, "t"), idle: time.Minute, maxSessions: 1},
		"token in lock":   {addr: "127.0.0.1:0", tokenFile: filepath.Join(lock, "t"), idle: time.Minute, maxSessions: 1},
	} {
		if err := lf.check(dir, state, lock); err == nil {
			t.Errorf("%s: taken", name)
		}
	}
	// A state directory that is not made yet is compared as written.
	missing := filepath.Join(out, "later")
	under := listenFlags{addr: "127.0.0.1:0", tokenFile: filepath.Join(missing, "t"), idle: time.Minute, maxSessions: 1}
	beside := listenFlags{addr: "127.0.0.1:0", tokenFile: filepath.Join(out, "t"), idle: time.Minute, maxSessions: 1}
	if err := under.check(dir, missing); err == nil {
		t.Error("a token under a state directory not made yet was taken")
	}
	if err := beside.check(dir, missing); err != nil {
		t.Errorf("a token beside a state directory not made yet: %v", err)
	}
	ok := listenFlags{addr: "unix:" + filepath.Join(out, "s"), tokenFile: filepath.Join(out, "t"), idle: time.Minute, maxSessions: 1}
	if err := ok.check(dir, state, lock, ""); err != nil {
		t.Errorf("outside every mounted path: %v", err)
	}
}

func TestASymlinkedSocketPathIsRefused(t *testing.T) {
	d := shortDir(t)
	target := filepath.Join(d, "target")
	if err := os.WriteFile(target, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(d, "s.sock")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if _, err := listenUnix(link); err == nil {
		t.Error("a link at the socket path was taken")
	}
	if b, _ := os.ReadFile(target); string(b) != "x" {
		t.Errorf("the link's target was changed: %q", b)
	}
}
