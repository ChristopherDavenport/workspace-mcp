//go:build docker

package command

// A real-docker run of the box over HTTP: the box command is a process of its own,
// served over its standard input and output to a parent session and over a loopback
// listener to others. The parent makes its place and writes a file and derives; a
// second client, with the token and the redeem header, is opened in the derived place,
// sees the parent's file as it stood, writes its own and returns; the parent brings it.
// A third client with only the token makes a place of its own from the same location
// and sees neither's uncommitted file. Everything ends clean.
//
// It runs the image named by AGENTWORKSPACE_CHECKOUT_IMAGE (sh and git), under
// AGENTWORKSPACE_CHECKOUT_RUNTIME when set, and is skipped without it.

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agenttool"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/box"
	"github.com/ChristopherDavenport/workspace-mcp/connect"
)

// listenLog is a buffer a process writes and a test reads.
type listenLog struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *listenLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *listenLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// headerRoundTripper adds headers to every request.
type headerRoundTripper struct{ h http.Header }

func (t headerRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	for k, v := range t.h {
		r.Header[k] = v
	}
	return http.DefaultTransport.RoundTrip(r)
}

func TestDockerBoxListen(t *testing.T) {
	image := os.Getenv("AGENTWORKSPACE_CHECKOUT_IMAGE")
	if image == "" {
		t.Skip("AGENTWORKSPACE_CHECKOUT_IMAGE is unset: name an image with sh and git to run it")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	git := func(dir string, args ...string) string {
		t.Helper()
		full := append([]string{"-C", dir, "-c", "user.name=dax", "-c", "user.email=dax@example.com"}, args...)
		out, err := exec.CommandContext(ctx, "git", full...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return string(out)
	}
	// The containers there are before the test: whatever else is listed after it ends is its own.
	listed := func() map[string]bool {
		t.Helper()
		out, err := exec.CommandContext(ctx, "docker", "ps", "-a", "--filter", "name=agentworkspace-checkout-", "--format", "{{.Names}}").Output()
		if err != nil {
			t.Fatalf("docker ps: %v", err)
		}
		m := map[string]bool{}
		for _, n := range strings.Fields(string(out)) {
			m[n] = true
		}
		return m
	}
	before := listed()
	root := t.TempDir()
	bin := filepath.Join(root, "workspace-mcp")
	build := exec.CommandContext(ctx, "go", "build", "-o", bin, "./cmd/workspace-mcp")
	build.Dir = ".." // the module root
	build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build workspace-mcp: %v\n%s", err, out)
	}
	repo := filepath.Join(root, "repo")
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("the location\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(repo, "init", "--quiet")
	git(repo, "add", ".")
	git(repo, "commit", "--quiet", "-m", "init")

	cfg := map[string]any{"image": image, "state_dir": filepath.Join(root, "state"), "lock_dir": filepath.Join(root, "lock")}
	if rt := os.Getenv("AGENTWORKSPACE_CHECKOUT_RUNTIME"); rt != "" {
		cfg["runtime"] = rt
	}
	b, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(root, "box.json")
	if err := os.WriteFile(cfgPath, b, 0o644); err != nil {
		t.Fatal(err)
	}

	// The box command, with the parent on its standard input and output.
	tokenFile := filepath.Join(root, "token")
	var stderr listenLog
	cmd := exec.Command(bin, "box", "--config", cfgPath, "--dir", repo, "--listen", "127.0.0.1:0", "--token-file", tokenFile)
	cmd.Stderr = &stderr
	call := func(r *connect.Remote, tool string, args any) string {
		t.Helper()
		raw, err := json.Marshal(args)
		if err != nil {
			t.Fatal(err)
		}
		res, err := r.Call(ctx, connect.Call{Tool: tool, Call: agenttool.Call{ID: tool, Args: raw}})
		if err != nil {
			t.Fatalf("%s: %v\n%s\nstderr: %s", tool, err, res.Output.String(), stderr.String())
		}
		return res.Output.String()
	}
	bash := func(r *connect.Remote, command string) (string, error) {
		t.Helper()
		args, _ := json.Marshal(map[string]string{"command": command})
		facts, err := r.Facts(ctx, connect.Call{Tool: "bash", Call: agenttool.Call{ID: "bash", Args: args}})
		if err != nil {
			t.Fatalf("bash facts: %v", err)
		}
		if facts.Rewrite != nil {
			args = facts.Rewrite
		}
		res, err := r.Call(ctx, connect.Call{Tool: "bash", Call: agenttool.Call{ID: "bash", Args: args}})
		return res.Output.String(), err
	}
	parent, err := connect.Connect(ctx, &sdk.CommandTransport{Command: cmd}, connect.ConnectOptions{Name: "parent", Version: "1", Sets: askHarness})
	if err != nil {
		t.Fatalf("the parent: %v\nstderr: %s", err, stderr.String())
	}
	parentOpen := true
	defer func() {
		if parentOpen {
			parent.Close()
		}
	}()
	listening := regexp.MustCompile(`box: listening on (http://127\.0\.0\.1:\d+/)`).FindStringSubmatch(stderr.String())
	if listening == nil {
		t.Fatalf("the box did not say where it listens: %q", stderr.String())
	}
	url := listening[1]
	if st, err := os.Stat(tokenFile); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("the token file: %v %v", st, err)
	}
	tokenBytes, _ := os.ReadFile(tokenFile)
	token := strings.TrimSpace(string(tokenBytes))
	if strings.Contains(stderr.String(), token) {
		t.Error("the token is on stderr")
	}
	// dial connects with the listener's token, or, given a derived place's token, with
	// that as the bearer.
	dial := func(placeToken string) *connect.Remote {
		t.Helper()
		bearer := token
		if placeToken != "" {
			bearer = placeToken
		}
		hdr := http.Header{"Authorization": {"Bearer " + bearer}}
		r, err := connect.Connect(ctx, &sdk.StreamableClientTransport{
			Endpoint:   url,
			HTTPClient: &http.Client{Transport: headerRoundTripper{hdr}},
		}, connect.ConnectOptions{Name: "http", Version: "1", Sets: askHarness})
		if err != nil {
			t.Fatalf("dial: %v\nstderr: %s", err, stderr.String())
		}
		return r
	}

	// Without the token nothing is served.
	if resp, err := http.Post(url, "application/json", strings.NewReader("{}")); err != nil || resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("no token: %v %v", resp, err)
	}

	call(parent, "make", map[string]any{})
	call(parent, "write", map[string]string{"path": "parent.txt", "content": "from the parent\n"})
	var d box.DeriveResult
	placeToken, verifier := dockerMintToken(t)
	deriveOut := call(parent, "derive", map[string]any{"verifier": verifier})
	if err := json.Unmarshal([]byte(deriveOut), &d); err != nil || d.Handle == "" {
		t.Fatalf("derive: %+v, %v", d, err)
	}
	if strings.Contains(deriveOut, tokenFile) || strings.Contains(deriveOut, token) || strings.Contains(deriveOut, placeToken) || strings.Contains(deriveOut, verifier) {
		t.Errorf("derive's result holds a credential, its hash or a path: %s", deriveOut)
	}
	if d.Connect == nil || d.Connect.URL != url {
		t.Errorf("derive says it connects at %+v, want %s", d.Connect, url)
	}

	// The peer: another client of the process, opened in the derived place at once.
	child := dial(placeToken)
	defer child.Close()
	if out, err := bash(child, "cat parent.txt"); err != nil || !strings.Contains(out, "from the parent") {
		t.Errorf("the child does not see the parent's file as it stood: %v, %q", err, out)
	}
	call(child, "write", map[string]string{"path": "child.txt", "content": "from the peer\n"})
	if out, err := bash(child, "git add child.txt && git commit -q -m 'child work'"); err != nil {
		t.Fatalf("the child's commit: %v\n%s", err, out)
	}
	if res, err := child.Call(ctx, connect.Call{Tool: "make", Call: agenttool.Call{ID: "make", Args: json.RawMessage(`{}`)}}); err == nil || !strings.Contains(err.Error()+res.Output.String(), "this connection was opened for a place") {
		t.Errorf("make in the child's connection: %v, %q", err, res.Output.String())
	}
	if out, err := bash(parent, "test ! -e child.txt && echo absent"); err != nil || !strings.Contains(out, "absent") {
		t.Errorf("the parent sees the child's file: %v, %q", err, out)
	}
	call(child, "return", map[string]any{})
	if out := call(parent, "derived", map[string]any{}); !strings.Contains(out, `"held"`) {
		t.Errorf("derived after the peer returned: %s", out)
	}
	var br box.BringResult
	if err := json.Unmarshal([]byte(call(parent, "bring", map[string]string{"handle": d.Handle})), &br); err != nil || len(br.Repos) == 0 || len(br.Repos[0].Heads) == 0 {
		t.Fatalf("bring: %+v, %v", br, err)
	}
	ref := br.Repos[0].Heads[0].Name
	if out, err := bash(parent, "git log -1 --format=%s "+ref); err != nil || !strings.Contains(out, "child work") {
		t.Errorf("the parent cannot read the brought commit: %v, %q", err, out)
	}

	// A third client with only the token makes a place of its own, from the location.
	third := dial("")
	defer third.Close()
	call(third, "make", map[string]any{})
	if out, err := bash(third, "test ! -e parent.txt && test ! -e child.txt && cat README.md"); err != nil || !strings.Contains(out, "the location") {
		t.Errorf("the third place is not the location as committed: %v, %q", err, out)
	}
	call(third, "write", map[string]string{"path": "third.txt", "content": "mine\n"})
	if out, err := bash(parent, "test ! -e third.txt && echo absent"); err != nil || !strings.Contains(out, "absent") {
		t.Errorf("the parent sees the third's file: %v, %q", err, out)
	}

	// Everything ends: the HTTP clients first (each returns its place), then the parent,
	// whose end ends the process.
	third.Close()
	child.Close()
	parentOpen = false
	if err := parent.Close(); err != nil {
		t.Logf("closing the parent: %v", err)
	}
	// Closing the parent closed the box's standard input and waited for it (the SDK's
	// transport kills a process that has not exited after a few seconds): the box must
	// have exited by itself, with its places settled, not been killed part way.
	if ps := cmd.ProcessState; ps == nil {
		_ = cmd.Process.Kill()
		t.Error("the box had not exited when the parent closed")
	} else if !ps.Success() {
		t.Errorf("the box did not exit cleanly: %v\nstderr: %s", ps, stderr.String())
	}
	if strings.Contains(stderr.String(), "left") {
		t.Errorf("a place was left behind:\n%s", stderr.String())
	}
	t.Logf("box stderr:\n%s", stderr.String())
	for n := range listed() {
		if !before[n] {
			t.Errorf("the test left the container %s", n)
		}
	}
}
