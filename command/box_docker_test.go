//go:build docker

package command

// A real-docker run of workspace-mcp box: the box makes a clone place over a
// git repository, a write and a commit land in it, and return carries the
// commit back as a branch in the repository. It runs the image named by
// AGENTWORKSPACE_CHECKOUT_IMAGE, which must have sh and git, under the runtime
// AGENTWORKSPACE_CHECKOUT_RUNTIME (the box's default, runsc, when unset). The
// test is skipped when the image is unset, as agentworkspace's docker tests are.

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

	"github.com/ChristopherDavenport/workspace-mcp/connect"
)

// TestDockerBox runs the box on real docker: make, write, a commit through
// bash, then return, and checks the repository's host branch holds the file.
func TestDockerBox(t *testing.T) {
	image := os.Getenv("AGENTWORKSPACE_CHECKOUT_IMAGE")
	if image == "" {
		t.Skip("AGENTWORKSPACE_CHECKOUT_IMAGE is unset: name an image with sh and git to run it")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	// git runs in dir with the given arguments and returns its output. The
	// repository's identity is set on the command, not in its configuration.
	git := func(dir string, args ...string) string {
		t.Helper()
		full := append([]string{"-C", dir, "-c", "user.name=dax", "-c", "user.email=dax@example.com"}, args...)
		out, err := exec.CommandContext(ctx, "git", full...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return string(out)
	}

	// The binary is this command for linux, built with cgo off, as the place's
	// offering is mounted into the container.
	root := t.TempDir()
	bin := filepath.Join(root, "workspace-mcp")
	build := exec.CommandContext(ctx, "go", "build", "-o", bin, "./cmd/workspace-mcp")
	build.Dir = ".." // the module root
	build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build workspace-mcp: %v\n%s", err, out)
	}

	// The location: a repository with one commit.
	repo := filepath.Join(root, "repo")
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	git(repo, "init", "--quiet")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("the location\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(repo, "add", "README.md")
	git(repo, "commit", "--quiet", "-m", "init")

	// The config: the image, the runtime when the environment names one, and
	// the state and lock directories in the test's own root.
	cfg := map[string]any{
		"image":     image,
		"state_dir": filepath.Join(root, "state"),
		"lock_dir":  filepath.Join(root, "lock"),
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

	// call runs a tool of the box with its arguments, as JSON.
	call := func(tool string, args any) (agenttool.Result, error) {
		t.Helper()
		raw, err := json.Marshal(args)
		if err != nil {
			t.Fatal(err)
		}
		return r.Call(ctx, connect.Call{Tool: tool, Call: agenttool.Call{ID: tool, Args: raw}})
	}

	if res, err := call("make", map[string]any{}); err != nil {
		t.Fatalf("make: %v\n%s\nstderr: %s", err, res.Output.String(), stderr.String())
	}
	if res, err := call("write", map[string]string{"path": "hello.txt", "content": "hello\n"}); err != nil {
		t.Fatalf("write: %v\n%s", err, res.Output.String())
	}

	// bash's claim is decided by the host: its stamped arguments (Rewrite) are
	// the ones it runs, so the call runs as the host allowed it.
	commit := json.RawMessage(`{"command":"git add hello.txt && git commit -q -m hi"}`)
	facts, err := r.Facts(ctx, connect.Call{Tool: "bash", Call: agenttool.Call{ID: "commit", Args: commit}})
	if err != nil {
		t.Fatalf("bash facts: %v", err)
	}
	if facts.Rewrite != nil {
		commit = facts.Rewrite
	}
	if res, err := r.Call(ctx, connect.Call{Tool: "bash", Call: agenttool.Call{ID: "commit", Args: commit}}); err != nil {
		t.Fatalf("bash commit: %v\n%s", err, res.Output.String())
	}

	// return runs as a task; the call returns its result when the task ends.
	if res, err := call("return", map[string]any{}); err != nil {
		t.Fatalf("return: %v\n%s", err, res.Output.String())
	}

	// The host repository holds a branch workspace/<id>/<branch> with the file.
	refs := git(repo, "for-each-ref", "--format=%(refname)", "refs/heads/workspace/")
	var found string
	for _, ref := range strings.Fields(refs) {
		if strings.Count(strings.TrimPrefix(ref, "refs/heads/"), "/") >= 2 {
			if out, err := exec.CommandContext(ctx, "git", "-C", repo, "show", ref+":hello.txt").Output(); err == nil && string(out) == "hello\n" {
				found = ref
				break
			}
		}
	}
	if found == "" {
		t.Fatalf("no branch workspace/<id>/<branch> holds hello.txt; branches:\n%s\nstderr: %s", refs, stderr.String())
	}
	t.Logf("returned to %s", found)
}

// TestDockerBoxTaskOutput runs a command in a real box that prints and
// waits: its first line is read while it runs, what follows from there, and
// its result comes when it ends, with no output left to read.
func TestDockerBoxTaskOutput(t *testing.T) {
	image := os.Getenv("AGENTWORKSPACE_CHECKOUT_IMAGE")
	if image == "" {
		t.Skip("AGENTWORKSPACE_CHECKOUT_IMAGE is unset: name an image with sh and git to run it")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	root := t.TempDir()
	cfg := writeConfig(t, root, os.Getenv("AGENTWORKSPACE_CHECKOUT_RUNTIME"), map[string]any{"image": image})
	b := runBox(ctx, t, buildBox(ctx, t, root), cfg, gitRepo(ctx, t, root))
	b.call("make", map[string]any{})

	res, err := b.r.Call(agenttool.ContextWithTasks(ctx, &agenttool.LocalTasks{}), connect.Call{Tool: "background", Call: agenttool.Call{
		ID:   "background",
		Args: json.RawMessage(`{"action":"start","command":"while [ ! -e start ]; do sleep 0.1; done; echo one; while [ ! -e go ]; do sleep 0.1; done; echo two; while [ ! -e end ]; do sleep 0.1; done"}`),
	}})
	if err != nil || res.Task == nil {
		t.Fatalf("background = %q, %v; want a task", res.Output.String(), err)
	}
	out, ok := res.Task.(agenttool.TaskOutput)
	if !ok {
		t.Fatalf("the box's task %T keeps no output", res.Task)
	}
	// read reads from since until there is some output.
	read := func(since int64) (string, int64) {
		t.Helper()
		for deadline := time.Now().Add(time.Minute); ; time.Sleep(50 * time.Millisecond) {
			text, next, err := out.Output(ctx, since)
			if err != nil {
				t.Fatal(err)
			}
			if len(text) > 0 {
				return string(text), next
			}
			if time.Now().After(deadline) {
				t.Fatalf("no output from %d", since)
			}
		}
	}
	b.call("write", map[string]string{"path": "start", "content": ""})
	first, next := read(0)
	if first != "one\n" || next != 4 {
		t.Fatalf("while running: %q, %d", first, next)
	}
	b.call("write", map[string]string{"path": "go", "content": ""})
	second, next := read(next)
	if second != "two\n" || next != 8 {
		t.Fatalf("from the offset: %q, %d", second, next)
	}
	b.call("write", map[string]string{"path": "end", "content": ""})
	select {
	case <-res.Task.Done():
	case <-ctx.Done():
		t.Fatal("the task did not end")
	}
	st, err := res.Task.State(ctx)
	if err != nil || st.Status != agenttool.TaskCompleted || st.Result == nil {
		t.Fatalf("end %+v, %v", st, err)
	}
	if _, unread, _ := strings.Cut(st.Result.Output.String(), "\n"); unread != "one\ntwo" {
		t.Errorf("the result carries %q: %q", unread, st.Result.Output.String())
	}
	if text, after, err := out.Output(ctx, 0); err != nil || len(text) != 0 || after != 8 {
		t.Errorf("once ended: %q, %d, %v", text, after, err)
	}
	b.call("return", map[string]any{})
	b.end()
}

// TestDockerBoxFetch runs the box on real docker over a Go module that needs one
// download. The config allows example.com through the egress proxy. The test
// checks that make answers the place's network (allow, example.com), that fetch
// brings the module into the place, that the place builds offline with it, and
// that the place reaches the allowed host and not another. It returns the place
// at the end. Its image needs sh, git and go; the network step needs curl too,
// and is skipped without it.
func TestDockerBoxFetch(t *testing.T) {
	image := os.Getenv("AGENTWORKSPACE_CHECKOUT_IMAGE")
	if image == "" {
		t.Skip("AGENTWORKSPACE_CHECKOUT_IMAGE is unset: name an image with sh, git and go to run it")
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

	// The location: a Go module that requires rsc.io/quote, with its go.sum
	// generated on the host. A host that cannot reach the module proxy skips.
	repo := filepath.Join(root, "repo")
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"go.mod":  "module example.com/fetchtest\n\ngo 1.21\n\nrequire rsc.io/quote v1.5.2\n",
		"main.go": "package command\n\nimport (\n\t\"fmt\"\n\n\t\"rsc.io/quote\"\n)\n\nfunc main() {\n\tfmt.Println(quote.Hello())\n}\n",
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(repo, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	tidy := exec.CommandContext(ctx, "go", "mod", "tidy")
	tidy.Dir = repo
	tidy.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=-mod=mod")
	if out, err := tidy.CombinedOutput(); err != nil {
		t.Skipf("the host cannot reach the module proxy (go mod tidy): %v\n%s", err, out)
	}
	git(repo, "init", "--quiet")
	git(repo, "add", "go.mod", "go.sum", "main.go")
	git(repo, "commit", "--quiet", "-m", "init")

	cfg := map[string]any{
		"image":     image,
		"state_dir": filepath.Join(root, "state"),
		"lock_dir":  filepath.Join(root, "lock"),
		"network":   map[string]any{"internet": "allow", "allow": []string{"example.com"}},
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

	call := func(tool string, args any) (agenttool.Result, error) {
		t.Helper()
		raw, err := json.Marshal(args)
		if err != nil {
			t.Fatal(err)
		}
		return r.Call(ctx, connect.Call{Tool: tool, Call: agenttool.Call{ID: tool, Args: raw}})
	}

	// bash runs command in the place as the host allows it: its stamped
	// arguments (Rewrite) are the ones it runs, as TestDockerBox does.
	bash := func(command string) string {
		t.Helper()
		raw, err := json.Marshal(map[string]string{"command": command})
		if err != nil {
			t.Fatal(err)
		}
		args := json.RawMessage(raw)
		facts, err := r.Facts(ctx, connect.Call{Tool: "bash", Call: agenttool.Call{ID: "bash", Args: args}})
		if err != nil {
			t.Fatalf("bash facts %q: %v", command, err)
		}
		if facts.Rewrite != nil {
			args = facts.Rewrite
		}
		res, err := r.Call(ctx, connect.Call{Tool: "bash", Call: agenttool.Call{ID: "bash", Args: args}})
		if err != nil {
			t.Fatalf("bash %q: %v\n%s", command, err, res.Output.String())
		}
		return res.Output.String()
	}

	// make answers the place with its network, which the config's allow names.
	res, err := call("make", map[string]any{})
	if err != nil {
		t.Fatalf("make: %v\n%s\nstderr: %s", err, res.Output.String(), stderr.String())
	}
	var ans struct {
		Found bool `json:"found"`
		Made  struct {
			Place struct {
				Network *struct {
					Mode  string   `json:"mode"`
					Hosts []string `json:"hosts"`
				} `json:"network"`
			} `json:"place"`
		} `json:"made"`
	}
	if err := json.Unmarshal([]byte(res.Output.String()), &ans); err != nil {
		t.Fatalf("make answer: %v\n%s", err, res.Output.String())
	}
	if ans.Found {
		t.Errorf("make found a place; a plain make makes one")
	}
	nw := ans.Made.Place.Network
	if nw == nil || nw.Mode != "allow" || len(nw.Hosts) != 1 || nw.Hosts[0] != "example.com" {
		t.Fatalf("made place network = %+v; want mode allow with hosts [example.com]\n%s", nw, res.Output.String())
	}

	// fetch brings the go module into the place through the fetch proxy.
	if res, err := call("fetch", map[string]string{"ecosystem": "go"}); err != nil {
		t.Fatalf("fetch: %v\n%s\nstderr: %s", err, res.Output.String(), stderr.String())
	} else {
		t.Logf("fetch: %s", res.Output.String())
	}

	// The place builds offline with the fetched dependency.
	if out := bash("go build ./... && go list -deps ./... | grep '^rsc.io/quote$'"); !strings.Contains(out, "rsc.io/quote") {
		t.Fatalf("offline build did not list rsc.io/quote:\n%s", out)
	} else {
		t.Logf("build: %s", out)
	}

	// The place's proxy environment, and the network: the allowed host is
	// reached and another is refused. A place with no curl skips the reach check.
	t.Logf("proxy env:\n%s", bash("env | grep -i proxy || true"))
	if !strings.Contains(bash("command -v curl || true"), "curl") {
		t.Logf("the place has no curl: the network check is skipped")
	} else {
		allowed := bash("curl -sS -o /dev/null -w '%{http_code}' --max-time 30 https://example.com 2>&1 || true")
		t.Logf("https://example.com (allowed): %s", allowed)
		if !strings.Contains(allowed, "200") {
			t.Errorf("the allowed host did not answer 200: %s", allowed)
		}
		refused := bash("curl -sS -o /dev/null -w '%{http_code}' --max-time 30 https://example.org 2>&1 || true")
		t.Logf("https://example.org (not allowed): %s", refused)
		if !strings.Contains(refused, "403") {
			t.Errorf("the proxy did not refuse a host not allowed with 403: %s", refused)
		}
	}

	// return ends the place, so it is settled.
	if res, err := call("return", map[string]any{}); err != nil {
		t.Fatalf("return: %v\n%s", err, res.Output.String())
	}
}
