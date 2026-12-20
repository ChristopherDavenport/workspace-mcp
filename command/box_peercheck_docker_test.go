//go:build docker

package command

// A real-docker run of a check in a peer's own session: a second session of the box opens a
// derived place with the redeem secret and runs the derived go-test over it; the result is
// definitive and passed. The image needs sh, git and go.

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
	"github.com/ChristopherDavenport/workspace-mcp/check"
	"github.com/ChristopherDavenport/workspace-mcp/connect"
)

func TestDockerBoxPeerCheck(t *testing.T) {
	image := os.Getenv("AGENTWORKSPACE_CHECKOUT_IMAGE")
	if image == "" {
		t.Skip("AGENTWORKSPACE_CHECKOUT_IMAGE is unset: name an image with sh, git and go to run it")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	git := func(dir string, args ...string) {
		t.Helper()
		full := append([]string{"-C", dir, "-c", "user.name=dax", "-c", "user.email=dax@example.com"}, args...)
		if out, err := exec.CommandContext(ctx, "git", full...).CombinedOutput(); err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
	root := t.TempDir()
	bin := filepath.Join(root, "workspace-mcp")
	build := exec.CommandContext(ctx, "go", "build", "-o", bin, "./cmd/workspace-mcp")
	build.Dir = ".."
	build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	repo := filepath.Join(root, "repo")
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"go.mod":    "module example.com/x\n\ngo 1.21\n",
		"a.go":      "package x\n\nfunc Add(a, b int) int { return a + b }\n",
		"a_test.go": "package x\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) {\n\tif Add(2, 3) != 5 {\n\t\tt.Fatal(\"Add(2, 3) is not 5\")\n\t}\n}\n",
	}
	for n, c := range files {
		if err := os.WriteFile(filepath.Join(repo, n), []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git(repo, "init", "--quiet")
	git(repo, "add", ".")
	git(repo, "commit", "--quiet", "-m", "init")

	cfg := map[string]any{"image": image, "state_dir": filepath.Join(root, "state"), "lock_dir": filepath.Join(root, "lock")}
	if rt := os.Getenv("AGENTWORKSPACE_CHECKOUT_RUNTIME"); rt != "" {
		cfg["runtime"] = rt
	}
	b, _ := json.Marshal(cfg)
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
		raw, _ := json.Marshal(args)
		res, err := r.Call(ctx, connect.Call{Tool: tool, Call: agenttool.Call{ID: tool, Args: raw}})
		if err != nil {
			t.Fatalf("%s: %v\n%s\nstderr: %s", tool, err, res.Output.String(), stderr.String())
		}
		return res.Output.String()
	}
	parent := session()
	defer parent.Close()
	call(parent, "make", map[string]any{})
	var d box.DeriveResult
	token, verifier := dockerMintToken(t)
	if err := json.Unmarshal([]byte(call(parent, "derive", map[string]any{"verifier": verifier})), &d); err != nil || d.Handle == "" {
		t.Fatalf("derive: %+v, %v", d, err)
	}
	child := derivedSession(t, ctx, bs, token)
	defer child.Close()
	var rep check.Report
	if err := json.Unmarshal([]byte(call(child, "check", map[string]string{"name": "go-test"})), &rep); err != nil {
		t.Fatal(err)
	}
	if rep.State != check.StatePassed || !rep.Definitive {
		t.Fatalf("go-test in the peer's own place: %+v", rep)
	}
	call(child, "return", map[string]any{})
}
