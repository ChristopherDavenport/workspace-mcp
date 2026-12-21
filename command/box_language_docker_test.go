//go:build docker

package command

// A real-docker run of the box's language servers: the place's own program
// runs gopls inside the place, and the box relays the language tools. It runs
// the image named by AGENTWORKSPACE_CHECKOUT_IMAGE, which must have sh, git, go
// and gopls, under AGENTWORKSPACE_CHECKOUT_RUNTIME (the box's default when
// unset). The test is skipped when the image is unset or has no gopls.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agenttool"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/connect"
)

func TestDockerBoxLanguage(t *testing.T) {
	image := os.Getenv("AGENTWORKSPACE_CHECKOUT_IMAGE")
	if image == "" {
		t.Skip("AGENTWORKSPACE_CHECKOUT_IMAGE is unset: name an image with sh, git, go and gopls to run it")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	// The box installs nothing: the image must have the server.
	if out, err := exec.CommandContext(ctx, "docker", "run", "--rm", "--entrypoint", "sh", image, "-c", "command -v gopls").CombinedOutput(); err != nil {
		t.Skipf("gopls is not in the image %s (%v: %s): the box installs no language server", image, err, strings.TrimSpace(string(out)))
	}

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

	// The location: a small Go module, committed.
	repo := filepath.Join(root, "repo")
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"go.mod": "module example.com/m\n\ngo 1.21\n",
		"m.go":   "package m\n\n// Add adds.\nfunc Add(a, b int) int { return a + b }\n\nfunc use() int { return Add(1, 2) }\n",
	} {
		if err := os.WriteFile(filepath.Join(repo, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git(repo, "init", "--quiet")
	git(repo, "add", ".")
	git(repo, "commit", "--quiet", "-m", "init")

	cfg := map[string]any{
		"image":            image,
		"state_dir":        filepath.Join(root, "state"),
		"lock_dir":         filepath.Join(root, "lock"),
		"language_servers": []string{"go"},
	}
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
	cmd := exec.CommandContext(ctx, bin, "box", "--config", cfgPath, "--dir", repo)
	cmd.Stderr = &stderr
	r, err := connect.Connect(ctx, &sdk.CommandTransport{Command: cmd}, connect.ConnectOptions{Name: "test", Version: "1", Sets: askHarness})
	if err != nil {
		t.Fatalf("connect: %v\nstderr: %s", err, stderr.String())
	}
	defer func() {
		if err := r.Close(); err != nil {
			t.Errorf("close: %v\nstderr: %s", err, stderr.String())
		}
	}()
	found := false
	for _, s := range r.Sets() {
		if s.ID == "workspace-mcp/language" {
			found = true
		}
	}
	if !found {
		t.Fatalf("the box offers no language set: %v", r.Sets())
	}
	call := func(tool string, args any) string {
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

	var made struct {
		Made struct {
			Descriptor struct{ Instance string }
		}
	}
	if err := json.Unmarshal([]byte(call("make", map[string]any{})), &made); err != nil || made.Made.Descriptor.Instance == "" {
		t.Fatalf("make did not name the place's container: %v, %+v", err, made)
	}
	container := made.Made.Descriptor.Instance
	// goplsInContainer says whether the place's container runs a gopls.
	var lastTop string
	goplsInContainer := func() bool {
		// docker top is the host's view under a sandboxed runtime; the container's own
		// processes are read from its /proc.
		out, err := exec.CommandContext(ctx, "docker", "exec", container, "sh", "-c", `for p in /proc/[0-9]*; do tr '\0' ' ' < $p/cmdline 2>/dev/null; echo; done`).CombinedOutput()
		lastTop = fmt.Sprintf("%v\n%s", err, out)
		return err == nil && strings.Contains(string(out), "gopls")
	}
	// The place's statement carries the language notes.
	if p, err := r.Place(ctx); err != nil || p == nil {
		t.Fatalf("place: %+v, %v", p, err)
	} else {
		var texts []string
		for _, n := range p.Notes {
			texts = append(texts, n.Text)
		}
		if joined := strings.Join(texts, "\n"); !strings.Contains(joined, "language server go in") || !strings.Contains(joined, "runs the project's code") {
			t.Errorf("the statement lacks the language notes: %s", joined)
		}
	}
	if st := call("language_server", map[string]any{"action": "status"}); !strings.Contains(st, "go dir=. state=off starts=0") {
		t.Errorf("status before a query: %s", st)
	}
	// gopls runs in the place and answers.
	text := call("definition", map[string]any{"file": "m.go", "line": 6, "symbol": "Add"})
	if !strings.Contains(text, "m.go:4:6:") {
		t.Errorf("definition: %q", text)
	}
	if st := call("language_server", map[string]any{"action": "status"}); !strings.Contains(st, "go dir=. state=ready starts=1") {
		t.Errorf("status after a query: %s", st)
	}
	if !goplsInContainer() {
		t.Errorf("a query ran no gopls in the place's container (%s): %s", container, lastTop)
	}
	// return succeeds with the server still running: it is ended with the place's
	// program and the maker stops what is left, so nothing holds the return.
	done := make(chan string, 1)
	go func() { done <- call("return", map[string]any{}) }()
	select {
	case out := <-done:
		if !strings.Contains(out, "repos") {
			t.Errorf("return: %s", out)
		}
		// Nothing is left: the place's container is gone, or runs no gopls.
		deadline := time.Now().Add(30 * time.Second)
		for goplsInContainer() && time.Now().Before(deadline) {
			time.Sleep(500 * time.Millisecond)
		}
		if goplsInContainer() {
			t.Error("a gopls is left running in the place's container after return")
		}
		if out, err := exec.CommandContext(ctx, "docker", "ps", "-q", "--no-trunc").Output(); err == nil && strings.Contains(string(out), container) {
			t.Error("the place's container is still running after return")
		}
	case <-time.After(3 * time.Minute):
		t.Fatal("return did not finish: a language server held it")
	}
}
