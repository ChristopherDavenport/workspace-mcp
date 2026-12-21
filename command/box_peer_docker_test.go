//go:build docker

package command

// A real-docker run of the box's peers' places (machine 2): a parent's session
// derives a place, a second session of the same server opens it with the redeem
// secret, writes and commits a file there and returns; the parent sees it held,
// brings it, reads the commit under the handle, and could not read the file before.
//
// The two sessions are two Server.Connect calls on one box server made in this
// process (NewBoxServer): a secret opens a derived place at the server that made it,
// because a place has one holder, a process. The box command serves one session over
// standard input and output, so a client in another process that wants a second
// session needs a listener on the same server (not built); a harness in the same
// process as the server, as dax is, connects each peer in memory as here.
//
// It runs the image named by AGENTWORKSPACE_CHECKOUT_IMAGE (sh and git), under
// AGENTWORKSPACE_CHECKOUT_RUNTIME when set, and is skipped without it.

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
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

func TestDockerBoxPeer(t *testing.T) {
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

	var stderr bytes.Buffer
	bs, err := Options{}.NewBoxServer(ctx, BoxServerOptions{Config: cfgPath, Dir: repo, Self: bin, Stderr: &stderr})
	if err != nil {
		t.Fatalf("the box server: %v", err)
	}
	defer func() {
		if err := bs.Close(); err != nil {
			t.Errorf("close: %v\nstderr: %s", err, stderr.String())
		}
	}()
	// session is one more client of the one server, in memory.
	session := func() *connect.Remote {
		t.Helper()
		st, ct := sdk.NewInMemoryTransports()
		if _, err := bs.Server.Connect(ctx, st); err != nil {
			t.Fatal(err)
		}
		r, err := connect.Connect(ctx, ct, connect.ConnectOptions{Name: "test", Version: "1", Sets: askHarness})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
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
	// bash runs a command as the host allowed it: its stamped arguments are the ones it runs.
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

	parent := session()
	defer parent.Close()
	call(parent, "make", map[string]any{})
	var d box.DeriveResult
	token, verifier := dockerMintToken(t)
	if err := json.Unmarshal([]byte(call(parent, "derive", map[string]any{"verifier": verifier})), &d); err != nil || d.Handle == "" {
		t.Fatalf("derive: %+v, %v", d, err)
	}

	// The peer's own session opens the derived place with the token, works and returns.
	child := derivedSession(t, ctx, bs, token)
	defer child.Close()
	call(child, "write", map[string]string{"path": "child.txt", "content": "from the peer\n"})
	if out, err := bash(child, "git add child.txt && git commit -q -m 'child work'"); err != nil {
		t.Fatalf("the child's commit: %v\n%s", err, out)
	}

	// The parent cannot read the child's file: no call reads a derived place.
	if out, err := bash(parent, "test ! -e child.txt && echo absent"); err != nil || !strings.Contains(out, "absent") {
		t.Errorf("the parent sees the child's file: %v, %q", err, out)
	}
	if out := call(parent, "derived", map[string]any{}); !strings.Contains(out, `"working"`) {
		t.Errorf("derived while the peer works: %s", out)
	}
	call(child, "return", map[string]any{})
	if out := call(parent, "derived", map[string]any{}); !strings.Contains(out, `"held"`) {
		t.Errorf("derived after the peer returned: %s", out)
	}

	// bring writes the peer's heads under the handle, and the parent reads the commit.
	// While it runs the parent's refs are sampled: checkout writes them under the handle
	// itself, so no ref of the parent ever shows a place id.
	var (
		mu      sync.Mutex
		sampled []string
	)
	stop := make(chan struct{})
	sampling := make(chan struct{})
	go func() {
		defer close(sampling)
		for {
			select {
			case <-stop:
				return
			default:
			}
			if out, err := bash(parent, "git for-each-ref --format='%(refname)'"); err == nil {
				mu.Lock()
				sampled = append(sampled, out)
				mu.Unlock()
			}
		}
	}()
	var br box.BringResult
	if err := json.Unmarshal([]byte(call(parent, "bring", map[string]string{"handle": d.Handle})), &br); err != nil || len(br.Repos) == 0 || len(br.Repos[0].Heads) == 0 {
		t.Fatalf("bring: %+v, %v", br, err)
	}
	close(stop)
	<-sampling
	hex12 := regexp.MustCompile(`[0-9a-f]{12}`)
	mu.Lock()
	for _, out := range sampled {
		if hex12.MatchString(out) {
			t.Errorf("a sample of the parent's refs shows a place id: %q", out)
		}
	}
	mu.Unlock()
	t.Logf("%d samples of the parent's refs during bring", len(sampled))
	ref := br.Repos[0].Heads[0].Name
	if !strings.HasPrefix(ref, "refs/remotes/derived/"+d.Handle+"/") {
		t.Errorf("the brought ref is %q; want it under the handle", ref)
	}
	if out, err := bash(parent, "git log -1 --format=%s "+ref); err != nil || !strings.Contains(out, "child work") {
		t.Errorf("the parent cannot read the brought commit: %v, %q", err, out)
	}
	out, err := bash(parent, "git for-each-ref --format='%(refname)' refs/remotes/derived")
	if err != nil || strings.TrimSpace(out) == "" {
		t.Fatalf("the refs under derived/: %v, %q", err, out)
	}
	for _, line := range strings.Fields(out) {
		// bash's result ends with its own "[exit 0]" line, which is no ref.
		if !strings.HasPrefix(line, "refs/") {
			continue
		}
		if !strings.HasPrefix(line, "refs/remotes/derived/"+d.Handle+"/") {
			t.Errorf("a ref is not under the handle: %q", line)
		}
	}
	// A repeated bring answers from checkout's record and finds the refs in place.
	if again := call(parent, "bring", map[string]string{"handle": d.Handle}); strings.Contains(again, `"missing"`) {
		t.Errorf("a second bring says refs are missing: %s", again)
	}

	// A second peer is working: the parent's return is refused, naming it, and goes
	// through with drop_peers.
	var d2 box.DeriveResult
	token2, verifier2 := dockerMintToken(t)
	if err := json.Unmarshal([]byte(call(parent, "derive", map[string]any{"verifier": verifier2})), &d2); err != nil || d2.Handle == "" {
		t.Fatalf("a second derive: %+v, %v", d2, err)
	}
	second := derivedSession(t, ctx, bs, token2)
	defer second.Close()
	refusal, err := parent.Call(ctx, connect.Call{Tool: "return", Call: agenttool.Call{ID: "return", Args: json.RawMessage(`{}`)}})
	if err == nil || !strings.Contains(err.Error()+refusal.Output.String(), d2.Handle+" is working") {
		t.Errorf("the parent's return with a working peer: %v, %q", err, refusal.Output.String())
	}
	if out := call(parent, "return", map[string]any{"drop_peers": true}); !strings.Contains(out, "repos") || !strings.Contains(out, `"handle":"`+d2.Handle+`"`) {
		t.Errorf("the parent's return with drop_peers: %s", out)
	}
}

// dockerMintToken makes a token as a harness does, and its verifier (the lowercase hex
// SHA-256 of the token).
func dockerMintToken(t *testing.T) (token, verifier string) {
	t.Helper()
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		t.Fatal(err)
	}
	token = base64.RawURLEncoding.EncodeToString(raw[:])
	sum := sha256.Sum256([]byte(token))
	return token, hex.EncodeToString(sum[:])
}

// derivedSession connects a client to the derived place the token opens, in memory.
func derivedSession(t *testing.T, ctx context.Context, bs *BoxServer, token string) *connect.Remote {
	t.Helper()
	st, ct := sdk.NewInMemoryTransports()
	if _, err := bs.Server.ConnectDerived(ctx, st, token); err != nil {
		t.Fatal(err)
	}
	r, err := connect.Connect(ctx, ct, connect.ConnectOptions{Name: "test", Version: "1", Sets: askHarness})
	if err != nil {
		t.Fatal(err)
	}
	return r
}
