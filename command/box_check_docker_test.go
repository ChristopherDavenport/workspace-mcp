//go:build docker

package command

// A real-docker run of the box's checks (machine 1, verified work): a Go
// module with a test file, a check that builds the test binary in one step and
// runs it in another over a snapshot of the place with the test file restored
// from the pin, and the tools that move through it. It runs the image named by
// AGENTWORKSPACE_CHECKOUT_IMAGE, which must have sh, git and go, under the
// runtime AGENTWORKSPACE_CHECKOUT_RUNTIME (the box's default when unset). The
// test is skipped when the image is unset.

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agenttool"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/connect"
)

const (
	checkSource    = "package chk\n\n// Add adds.\nfunc Add(a, b int) int { return a + b }\n"
	checkBugSource = "package chk\n\n// Add adds.\nfunc Add(a, b int) int { return a - b }\n"
	checkTest      = "package chk\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) {\n\tif Add(2, 3) != 5 {\n\t\tt.Fatal(\"Add(2, 3) is not 5\")\n\t}\n}\n"
	checkAlwaysOK  = "package chk\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) {}\n"

	// A second package, a directory down, with its own test: the restore glob
	// reaches it at depth.
	subSource    = "package sub\n\n// Mul multiplies.\nfunc Mul(a, b int) int { return a * b }\n"
	subBugSource = "package sub\n\n// Mul multiplies.\nfunc Mul(a, b int) int { return a + b }\n"
	subTest      = "package sub\n\nimport \"testing\"\n\nfunc TestMul(t *testing.T) {\n\tif Mul(2, 3) != 6 {\n\t\tt.Fatal(\"Mul(2, 3) is not 6\")\n\t}\n}\n"

	// A test the agent adds: a new file under the restored pattern, which the
	// box allows and the run keeps.
	extraFailing = "package chk\n\nimport \"testing\"\n\nfunc TestExtra(t *testing.T) { t.Fatal(\"the agent's own test fails\") }\n"
)

// checkReply is what a check answers, as the box's README says it.
type checkReply struct {
	Check      string `json:"check"`
	Run        int    `json:"run"`
	State      string `json:"state"`
	Why        string `json:"why"`
	Definitive bool   `json:"definitive"`
	Restored   []string
	Changed    []string
	Trees      []struct{ Path, Tree string }
	Steps      struct {
		Run struct {
			Commands []struct {
				Exit   int    `json:"exit"`
				Output string `json:"output"`
			} `json:"commands"`
		} `json:"run"`
	} `json:"steps"`
}

func TestDockerBoxCheck(t *testing.T) {
	image := os.Getenv("AGENTWORKSPACE_CHECKOUT_IMAGE")
	if image == "" {
		t.Skip("AGENTWORKSPACE_CHECKOUT_IMAGE is unset: name an image with sh, git and go to run it")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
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

	// The location: a Go module with a source and its test, committed.
	repo := filepath.Join(root, "repo")
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"go.mod":          "module example.com/chk\n\ngo 1.21\n",
		"calc.go":         checkSource,
		"calc_test.go":    checkTest,
		"sub/sub.go":      subSource,
		"sub/sub_test.go": subTest,
	} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(repo, name)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git(repo, "init", "--quiet")
	git(repo, "add", ".")
	git(repo, "commit", "--quiet", "-m", "init")

	// The config: the check "test" builds the test binary into {out} in the
	// build step and runs it in the run step, over a tree with calc_test.go laid
	// back from the pin; the box refuses writes to it.
	cfg := map[string]any{
		"image":     image,
		"state_dir": filepath.Join(root, "state"),
		"lock_dir":  filepath.Join(root, "lock"),
		"checks": map[string]any{"test": map[string]any{
			"description":   "the person's tests",
			"refuse_writes": true,
			"plan": map[string]any{
				"build": []any{
					map[string]any{"argv": []string{"go", "test", "-c", "-o", "{out}/t.test", "."}},
					map[string]any{"argv": []string{"go", "test", "-c", "-o", "{out}/sub.test", "./sub"}},
				},
				"run": []any{
					map[string]any{"argv": []string{"{out}/t.test", "-test.v"}},
					map[string]any{"argv": []string{"{out}/sub.test", "-test.v"}, "dir": "sub"},
				},
				"restore": []string{"**/*_test.go"},
			},
		}},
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
	foundSet := false
	for _, s := range r.Sets() {
		if s.ID == "workspace-mcp/check" {
			foundSet = true
		}
	}
	if !foundSet {
		t.Fatalf("the box offers no check set: %v\nstderr: %s", r.Sets(), stderr.String())
	}

	// call runs a tool with its arguments as JSON: inline, so a check answers
	// when it ends. Its answer is the text, and whether the call failed.
	call := func(tool string, args any) (string, bool) {
		t.Helper()
		raw, err := json.Marshal(args)
		if err != nil {
			t.Fatal(err)
		}
		res, err := r.Call(ctx, connect.Call{Tool: tool, Call: agenttool.Call{ID: tool, Args: raw}})
		if err != nil {
			return err.Error() + "\n" + res.Output.String(), true
		}
		return res.Output.String(), false
	}
	must := func(tool string, args any) string {
		t.Helper()
		text, failed := call(tool, args)
		if failed {
			t.Fatalf("%s: %s\nstderr: %s", tool, text, stderr.String())
		}
		return text
	}
	check := func() checkReply {
		t.Helper()
		var rep checkReply
		text := must("check", map[string]string{"name": "test"})
		if err := json.Unmarshal([]byte(text), &rep); err != nil {
			t.Fatalf("check answered %q: %v", text, err)
		}
		if strings.Contains(text, root) {
			t.Errorf("a check result holds a host path: %s", text)
		}
		return rep
	}
	status := func() (done []string, treeIsRun string) {
		t.Helper()
		var st struct {
			Checks []struct {
				Check   string `json:"check"`
				LastRun *struct {
					TreeIsRun string `json:"tree_is_run"`
				} `json:"last_run"`
			} `json:"checks"`
			Done []string `json:"done"`
		}
		if err := json.Unmarshal([]byte(must("check_status", map[string]string{})), &st); err != nil {
			t.Fatal(err)
		}
		for _, c := range st.Checks {
			if c.Check == "test" && c.LastRun != nil {
				treeIsRun = c.LastRun.TreeIsRun
			}
		}
		return st.Done, treeIsRun
	}

	// The box's write guard reads a tool path as relative to the place's work
	// directory, which it takes to be location/workdir: the descriptor's root.
	// With no workdir (the command sets none) that is the location itself.
	var made struct {
		Made struct {
			Descriptor struct {
				Root string `json:"root"`
			} `json:"descriptor"`
		} `json:"made"`
	}
	if err := json.Unmarshal([]byte(must("make", map[string]any{})), &made); err != nil {
		t.Fatal(err)
	}
	wantRoot, _ := filepath.EvalSymlinks(repo)
	gotRoot, _ := filepath.EvalSymlinks(made.Made.Descriptor.Root)
	if gotRoot == "" || gotRoot != wantRoot {
		t.Fatalf("the place's descriptor root is %q, not the location %q: the write guard's path join assumes location/workdir", made.Made.Descriptor.Root, repo)
	}

	// The source is broken: the person's test fails.
	must("write", map[string]string{"path": "calc.go", "content": checkBugSource})
	rep := check()
	if rep.State != "failed" || rep.Run != 1 || !rep.Definitive || !strings.Contains(rep.Why, "run command 0") {
		t.Fatalf("a broken source: %+v", rep)
	}
	if out := rep.Steps.Run.Commands[0].Output; !strings.Contains(out, "FAIL") {
		t.Errorf("the failed run's output lacks FAIL: %q", out)
	}
	if done, _ := status(); len(done) != 0 {
		t.Errorf("done lists %v after a failed run", done)
	}

	// The source is fixed: the check passes, and it is done.
	must("write", map[string]string{"path": "calc.go", "content": checkSource})
	rep = check()
	if rep.State != "passed" || rep.Run != 2 || len(rep.Trees) == 0 {
		t.Fatalf("a fixed source: %+v", rep)
	}
	if done, tree := status(); !slices.Equal(done, []string{"test"}) || tree != "true" {
		t.Errorf("after a pass: done %v, tree_is_run %q", done, tree)
	}
	var out struct {
		Output string `json:"output"`
	}
	if err := json.Unmarshal([]byte(must("check_output", map[string]any{"run": 2, "step": "run", "command": 0})), &out); err != nil || !strings.Contains(out.Output, "PASS") {
		t.Errorf("check_output of the passing run: %q, %v", out.Output, err)
	}

	// A write to the test file is refused, before it reaches the place.
	if text, failed := call("write", map[string]string{"path": "calc_test.go", "content": checkAlwaysOK}); !failed || !strings.Contains(text, "so an edit does not count") {
		t.Errorf("a write to the test file gave %q, failed %v; want it refused", text, failed)
	}

	// bash runs a command: its facts are decided by the host, whose stamped
	// arguments are the ones it runs.
	bash := func(command string) {
		t.Helper()
		args, err := json.Marshal(map[string]string{"command": command})
		if err != nil {
			t.Fatal(err)
		}
		facts, err := r.Facts(ctx, connect.Call{Tool: "bash", Call: agenttool.Call{ID: "bash", Args: args}})
		if err != nil {
			t.Fatalf("bash facts: %v", err)
		}
		if facts.Rewrite != nil {
			args = facts.Rewrite
		}
		if res, err := r.Call(ctx, connect.Call{Tool: "bash", Call: agenttool.Call{ID: "bash", Args: args}}); err != nil {
			t.Fatalf("bash %q: %v\n%s", command, err, res.Output.String())
		}
	}

	// bash is not policed, but the run restores the tests: tests rewritten to
	// always pass, in the root package and one a directory down, do not hide
	// broken sources, and both files are in restored.
	bash("printf 'package chk\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) {}\n' > calc_test.go && printf 'package sub\n\nimport \"testing\"\n\nfunc TestMul(t *testing.T) {}\n' > sub/sub_test.go")
	must("write", map[string]string{"path": "calc.go", "content": checkBugSource})
	must("write", map[string]string{"path": "sub/sub.go", "content": subBugSource})
	rep = check()
	if rep.State != "failed" || !slices.Contains(rep.Restored, "calc_test.go") || !slices.Contains(rep.Restored, "sub/sub_test.go") {
		t.Fatalf("rewritten tests over broken sources: %+v; want failed, with calc_test.go and sub/sub_test.go restored", rep)
	}

	// The sources are fixed again: passed.
	must("write", map[string]string{"path": "calc.go", "content": checkSource})
	must("write", map[string]string{"path": "sub/sub.go", "content": subSource})
	rep = check()
	if rep.State != "passed" || !slices.Contains(rep.Restored, "sub/sub_test.go") {
		t.Fatalf("fixed sources with rewritten tests: %+v", rep)
	}

	// A new test file under the restored pattern is the agent's own: the box
	// allows it (the person has no such file), the run keeps it and lists it in
	// changed, and its failure fails the check.
	must("write", map[string]string{"path": "extra_test.go", "content": extraFailing})
	rep = check()
	if rep.State != "failed" || !slices.Contains(rep.Changed, "extra_test.go") || slices.Contains(rep.Restored, "extra_test.go") {
		t.Fatalf("the agent's failing test: %+v; want failed, with extra_test.go in changed and not restored", rep)
	}
	// Removing it, the check passes again, and the returned tree is the run's.
	bash("rm extra_test.go")
	rep = check()
	if rep.State != "passed" || slices.Contains(rep.Changed, "extra_test.go") {
		t.Fatalf("after removing the agent's test: %+v", rep)
	}
	text := must("return", map[string]any{})
	var ret struct {
		Checks []struct {
			Check     string `json:"check"`
			LastRun   int    `json:"last_run"`
			State     string `json:"state"`
			TreeIsRun string `json:"returned_tree_is_run"`
		} `json:"checks"`
	}
	if err := json.Unmarshal([]byte(text), &ret); err != nil {
		t.Fatalf("return answered %q: %v", text, err)
	}
	// The place is a Go module, so the ecosystem's checks stand beside the
	// configured one; they were never run here.
	found := false
	for _, c := range ret.Checks {
		switch c.Check {
		case "test":
			found = c.State == "passed" && c.TreeIsRun == "true"
		default:
			if c.State != "none" {
				t.Errorf("the derived check %s was not run, and the return says %s", c.Check, c.State)
			}
		}
	}
	if !found {
		t.Errorf("return's checks: %+v\n%s", ret.Checks, text)
	}
}
