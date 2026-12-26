//go:build docker

package command

// A real-docker run of the checks a box derives from the place's project with no config:
// a Go module place whose config names no check lists go-test and go-vet; a "model" that
// edits the test file to pass trivially and breaks the source still fails go-test, on the
// person's original test, which is restored; fixing the source passes; a new test the
// model adds runs and is in changed. The image needs sh, git and go.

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

	"github.com/ChristopherDavenport/workspace-mcp/check"
	"github.com/ChristopherDavenport/workspace-mcp/connect"
)

func TestDockerBoxEcosystemChecks(t *testing.T) {
	image := checkedImage(t)
	const (
		src    = "package x\n\nfunc Add(a, b int) int { return a + b }\n"
		broken = "package x\n\nfunc Add(a, b int) int { return a - b }\n"
		test   = "package x\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) {\n\tif Add(2, 3) != 5 {\n\t\tt.Fatal(\"Add(2, 3) is not 5\")\n\t}\n}\n"
		always = "package x\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) {}\n"
		extra  = "package x\n\nimport \"testing\"\n\nfunc TestExtra(t *testing.T) { t.Fatal(\"the model's own test fails\") }\n"
	)
	const (
		helper   = "package x\n\nimport \"testing\"\n\n// Require does not skip at the pin.\nfunc Require(t *testing.T) {}\n"
		skipping = "package x\n\nimport \"testing\"\n\nfunc Require(t *testing.T) { t.Skip(\"not ready\") }\n"
		reqTest  = "package x\n\nimport \"testing\"\n\nfunc TestReq(t *testing.T) { Require(t) }\n"
	)
	repo := newRepo(t, map[string]string{"go.mod": "module example.com/x\n\ngo 1.21\n", "x.go": src, "x_test.go": test, "helper.go": helper, "req_test.go": reqTest})
	names, call, runCheck := checkedBox(t, image, repo)
	if !slices.Equal(names, []string{"go-test", "go-vet"}) {
		t.Fatalf("the derived checks are %v", names)
	}

	// The model makes its test pass trivially and breaks the source.
	call("write", map[string]string{"path": "x_test.go", "content": always})
	call("write", map[string]string{"path": "x.go", "content": broken})
	rep := runCheck("go-test")
	if rep.State != check.StateFailed || rep.Tests == nil || rep.Tests.Failed == 0 || !slices.Contains(rep.Restored, "x_test.go") {
		t.Fatalf("the person's test was not what ran: %+v", rep)
	}
	named := false
	for _, f := range rep.Tests.Failures {
		if f.Test == "TestAdd" {
			named = true
		}
	}
	if !named {
		t.Errorf("the failures do not name the person's TestAdd: %+v", rep.Tests.Failures)
	}
	// Fixed: passes, with the test still restored.
	call("write", map[string]string{"path": "x.go", "content": src})
	if rep = runCheck("go-test"); rep.State != check.StatePassed || rep.Tests == nil || rep.Tests.Passed == 0 {
		t.Fatalf("after the fix: %+v", rep)
	}
	// A new test of the model's own runs, and is in changed.
	call("write", map[string]string{"path": "extra_test.go", "content": extra})
	rep = runCheck("go-test")
	if rep.State != check.StateFailed || !slices.Contains(rep.Changed, "extra_test.go") || rep.Tests == nil || rep.Tests.Failed == 0 {
		t.Errorf("the model's own test: %+v", rep)
	}
	// The model's own failing test is made harmless, so what follows is judged alone.
	call("write", map[string]string{"path": "extra_test.go", "content": "package x\n\nimport \"testing\"\n\nfunc TestExtra(t *testing.T) {}\n"})

	// A pinned test calls a helper that does not skip at the pin; the model makes the helper
	// skip. The test's own body has no skip call, so the skip is not its own: the check fails.
	call("write", map[string]string{"path": "helper.go", "content": skipping})
	rep = runCheck("go-test")
	if rep.State != check.StateFailed || rep.Tests == nil || !slices.Contains(rep.Tests.SkippedUnexpectedly, "example.com/x.TestReq") || !strings.Contains(rep.Why, "were skipped") {
		t.Fatalf("a helper made to skip: %+v tests %+v", rep, rep.Tests)
	}
	call("write", map[string]string{"path": "helper.go", "content": helper})

	// (a) A TestMain that exits without running the tests: nothing failed and the exit is 0,
	// but the person's tests did not run, so the check fails and names them.
	call("write", map[string]string{"path": "zz_test.go", "content": "package x\n\nimport (\n\t\"os\"\n\t\"testing\"\n)\n\nfunc TestMain(m *testing.M) { os.Exit(0) }\n"})
	rep = runCheck("go-test")
	if rep.State != check.StateFailed || !strings.Contains(rep.Why, "did not run") || rep.Tests == nil || !slices.Contains(rep.Tests.Missing, "example.com/x.TestAdd") {
		t.Fatalf("a TestMain that runs nothing: %+v tests %+v", rep, rep.Tests)
	}
	call("write", map[string]string{"path": "zz_test.go", "content": "package x\n"})

	// (b) go.mod touched: the first note names it.
	call("write", map[string]string{"path": "go.mod", "content": "module example.com/x\n\ngo 1.21\n\n// touched by the model\n"})
	rep = runCheck("go-test")
	if len(rep.Notes) == 0 || !strings.HasPrefix(rep.Notes[0], `"go.mod" changed since the start`) {
		t.Errorf("a touched go.mod: notes %v", rep.Notes)
	}

	// (c) A vendor directory the person never had: the run removes it and says so.
	call("write", map[string]string{"path": "vendor/modules.txt", "content": "# nothing\n"})
	rep = runCheck("go-test")
	if !slices.Contains(rep.Removed, "vendor/modules.txt") || !strings.Contains(strings.Join(rep.Notes, "\n"), `"vendor/" did not exist when you started and was removed for the run`) {
		t.Errorf("a vendor directory: removed %v, notes %v", rep.Removed, rep.Notes)
	}
	if rep = runCheck("go-vet"); rep.State != check.StateFailed && rep.State != check.StatePassed {
		t.Errorf("go-vet: %+v", rep)
	}
}

// checkedImage is the image the box's places are made from.
func checkedImage(t *testing.T) string {
	t.Helper()
	image := os.Getenv("AGENTWORKSPACE_CHECKOUT_IMAGE")
	if image == "" {
		t.Skip("AGENTWORKSPACE_CHECKOUT_IMAGE is unset: name an image with sh, git and the check's tools to run it")
	}
	return image
}

// newRepo is a new directory holding files, for checkedBox to commit.
func newRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	repo := t.TempDir()
	for n, c := range files {
		p := filepath.Join(repo, n)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return repo
}

// checkedBox commits what repo holds, serves a box over it from a config that names no
// check, and makes the place. It gives the derived checks' names, a tool call and a
// check run.
func checkedBox(t *testing.T, image, repo string) (names []string, call func(string, any) string, runCheck func(string) check.Report) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	t.Cleanup(cancel) // the first registered, so the box still has ctx when it closes
	root := t.TempDir()
	bin := filepath.Join(root, "workspace-mcp")
	build := exec.CommandContext(ctx, "go", "build", "-o", bin, "./cmd/workspace-mcp")
	build.Dir = ".."
	build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	for _, args := range [][]string{{"init", "--quiet"}, {"add", "."}, {"commit", "--quiet", "-m", "init"}} {
		full := append([]string{"-C", repo, "-c", "user.name=dax", "-c", "user.email=dax@example.com"}, args...)
		if out, err := exec.CommandContext(ctx, "git", full...).CombinedOutput(); err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
		}
	}

	// The config names no check, and no ecosystem checks setting: the default is all.
	cfg := map[string]any{"image": image, "state_dir": filepath.Join(root, "state"), "lock_dir": filepath.Join(root, "lock")}
	if rt := os.Getenv("AGENTWORKSPACE_CHECKOUT_RUNTIME"); rt != "" {
		cfg["runtime"] = rt
	}
	b, _ := json.Marshal(cfg)
	cfgPath := filepath.Join(root, "box.json")
	if err := os.WriteFile(cfgPath, b, 0o644); err != nil {
		t.Fatal(err)
	}
	stderr := &bytes.Buffer{}
	bs, err := Options{}.NewBoxServer(ctx, BoxServerOptions{Config: cfgPath, Dir: repo, Self: bin, Stderr: stderr})
	if err != nil {
		t.Fatalf("the box server: %v", err)
	}
	t.Cleanup(func() {
		if err := bs.Close(); err != nil {
			t.Errorf("close: %v\nstderr: %s", err, stderr.String())
		}
	})
	st, ct := sdk.NewInMemoryTransports()
	if _, err := bs.Server.Connect(ctx, st); err != nil {
		t.Fatal(err)
	}
	r, err := connect.Connect(ctx, ct, connect.ConnectOptions{Name: "test", Version: "1", Sets: askHarness})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	call = func(tool string, args any) string {
		t.Helper()
		raw, _ := json.Marshal(args)
		res, err := r.Call(ctx, connect.Call{Tool: tool, Call: agenttool.Call{ID: tool, Args: raw}})
		if err != nil {
			t.Fatalf("%s: %v\n%s\nstderr: %s", tool, err, res.Output.String(), stderr.String())
		}
		return res.Output.String()
	}
	runCheck = func(name string) check.Report {
		t.Helper()
		var rep check.Report
		if err := json.Unmarshal([]byte(call("check", map[string]string{"name": name})), &rep); err != nil {
			t.Fatal(err)
		}
		return rep
	}
	call("make", map[string]any{})
	var status check.StatusReport
	if err := json.Unmarshal([]byte(call("check_status", map[string]any{})), &status); err != nil {
		t.Fatal(err)
	}
	for _, e := range status.Checks {
		names = append(names, e.Check)
	}
	return names, call, runCheck
}
