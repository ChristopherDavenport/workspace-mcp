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
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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
		r, err := connect.Connect(ctx, ct, connect.ConnectOptions{Name: "test", Version: "1"})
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
	if err := json.Unmarshal([]byte(call(parent, "derive", map[string]any{})), &d); err != nil || d.Handle == "" || d.Secret == "" {
		t.Fatalf("derive: %+v, %v", d, err)
	}

	// The peer's own session opens the derived place with the secret, works and returns.
	child := session()
	defer child.Close()
	call(child, "make", map[string]any{"secret": d.Secret})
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
	var br box.BringResult
	if err := json.Unmarshal([]byte(call(parent, "bring", map[string]string{"handle": d.Handle})), &br); err != nil || len(br.Repos) == 0 || len(br.Repos[0].Heads) == 0 {
		t.Fatalf("bring: %+v, %v", br, err)
	}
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
	if out := call(parent, "return", map[string]any{}); !strings.Contains(out, "repos") {
		t.Errorf("the parent's return: %s", out)
	}
}
