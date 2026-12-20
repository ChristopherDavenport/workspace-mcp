//go:build docker

package command

// A real-docker run of the place argument (box config place_argument): one connection to the
// box, a parent place and a derived place p1 that the same connection works in by naming it.
// The write and the commit land in p1 and not in the parent; check_status answers for p1;
// return hands p1's work over; bring puts it under the handle in the parent.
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
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agenttool"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/box"
	"github.com/ChristopherDavenport/workspace-mcp/check"
	"github.com/ChristopherDavenport/workspace-mcp/connect"
)

func TestDockerBoxPlaceArgument(t *testing.T) {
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
	const (
		src    = "package x\n\nfunc Add(a, b int) int { return a + b }\n"
		broken = "package x\n\nfunc Add(a, b int) int { return a - b }\n"
		test   = "package x\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) {\n\tif Add(2, 3) != 5 {\n\t\tt.Fatal(\"Add(2, 3) is not 5\")\n\t}\n}\n"
		always = "package x\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) {}\n"
	)
	for n, c := range map[string]string{"README.md": "the location\n", "go.mod": "module example.com/x\n\ngo 1.21\n", "a.go": src, "a_test.go": test} {
		if err := os.WriteFile(filepath.Join(repo, n), []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git(repo, "init", "--quiet")
	git(repo, "add", ".")
	git(repo, "commit", "--quiet", "-m", "init")

	cfg := map[string]any{"image": image, "place_argument": true, "state_dir": filepath.Join(root, "state"), "lock_dir": filepath.Join(root, "lock")}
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
	closed := false
	defer func() {
		if !closed {
			_ = bs.Close()
		}
	}()
	st, ct := sdk.NewInMemoryTransports()
	if _, err := bs.Server.Connect(ctx, st); err != nil {
		t.Fatal(err)
	}
	r, err := connect.Connect(ctx, ct, connect.ConnectOptions{Name: "test", Version: "1", Sets: askHarness})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	call := func(tool string, args any) string {
		t.Helper()
		raw, err := json.Marshal(args)
		if err != nil {
			t.Fatal(err)
		}
		res, err := r.Call(ctx, connect.Call{Tool: tool, Call: agenttool.Call{ID: tool, Args: raw}})
		if err != nil {
			t.Fatalf("%s %s: %v\n%s\nstderr: %s", tool, raw, err, res.Output.String(), stderr.String())
		}
		return res.Output.String()
	}
	// bash runs a command as the host allowed it: its stamped arguments are the ones it runs.
	// place, when not empty, names the derived place it runs in.
	bash := func(place, command string) (string, error) {
		t.Helper()
		m := map[string]string{"command": command}
		if place != "" {
			m["place"] = place
		}
		args, _ := json.Marshal(m)
		facts, err := r.Facts(ctx, connect.Call{Tool: "bash", Call: agenttool.Call{ID: "bash", Args: args}})
		if err != nil {
			t.Fatalf("bash facts: %v", err)
		}
		if place != "" {
			found := false
			for _, c := range facts.Calls {
				found = found || c.Text == "place:"+place
			}
			if !found {
				t.Errorf("the claim of a bash in %s lacks its subject: %+v", place, facts.Calls)
			}
		}
		if facts.Rewrite != nil {
			args = facts.Rewrite
		}
		res, err := r.Call(ctx, connect.Call{Tool: "bash", Call: agenttool.Call{ID: "bash", Args: args}})
		return res.Output.String(), err
	}

	call("make", map[string]any{})
	call("write", map[string]string{"path": "parent.txt", "content": "in the parent\n"})
	var d box.DeriveResult
	_, verifier := dockerMintToken(t)
	if err := json.Unmarshal([]byte(call("derive", map[string]any{"verifier": verifier})), &d); err != nil || d.Handle != "p1" {
		t.Fatalf("derive: %+v, %v", d, err)
	}

	// The same connection works in p1 by naming it.
	call("write", map[string]string{"place": "p1", "path": "child.txt", "content": "in the derived place\n"})
	if out, err := bash("p1", "git add child.txt && git commit -q -m 'child work' && echo committed"); err != nil || !strings.Contains(out, "committed") {
		t.Fatalf("the commit in p1: %v\n%s", err, out)
	}
	// A check runs over p1's own place, definitive, with the person's tests restored from the pin.
	runCheck := func(place string) check.Report {
		t.Helper()
		m := map[string]string{"name": "go-test"}
		if place != "" {
			m["place"] = place
		}
		var rep check.Report
		if err := json.Unmarshal([]byte(call("check", m)), &rep); err != nil {
			t.Fatal(err)
		}
		return rep
	}
	if rep := runCheck("p1"); rep.State != check.StatePassed || !rep.Definitive {
		t.Fatalf("go-test in p1: %+v", rep)
	}
	// In p1 the test is made trivial and the source broken, and committed: the check runs the
	// person's test, which fails.
	call("write", map[string]string{"place": "p1", "path": "a_test.go", "content": always})
	call("write", map[string]string{"place": "p1", "path": "a.go", "content": broken})
	if out, err := bash("p1", "git add -A && git commit -q -m 'weaken' && echo committed"); err != nil || !strings.Contains(out, "committed") {
		t.Fatalf("the second commit in p1: %v\n%s", err, out)
	}
	if rep := runCheck("p1"); rep.State != check.StateFailed || !slices.Contains(rep.Restored, "a_test.go") {
		t.Fatalf("go-test in p1 after the weakened test: %+v", rep)
	}
	// Without place the check runs in the parent, which is untouched.
	if rep := runCheck(""); rep.State != check.StatePassed {
		t.Errorf("go-test in the parent: %+v", rep)
	}
	// Without place the call acts in the parent's own place, which has no child.txt.
	if out, err := bash("", "test ! -e child.txt && test -e parent.txt && echo absent"); err != nil || !strings.Contains(out, "absent") {
		t.Errorf("the parent's place: %v, %q", err, out)
	}
	if out, err := bash("p1", "test -e child.txt && test -e parent.txt && echo here"); err != nil || !strings.Contains(out, "here") {
		t.Errorf("p1's place: %v, %q", err, out)
	}
	if out := call("derived", map[string]any{}); !strings.Contains(out, "working (open in this session)") {
		t.Errorf("derived: %s", out)
	}
	// check_status answers for p1 (the box offers it when the box has checks: ecosystem checks are on by default).
	if out := call("check_status", map[string]string{"place": "p1"}); !strings.Contains(out, "checks") {
		t.Errorf("check_status in p1: %s", out)
	}

	// return hands p1's work over; bring puts it under the handle in the parent.
	if out := call("return", map[string]string{"place": "p1"}); !strings.Contains(out, "repos") {
		t.Errorf("return in p1: %s", out)
	}
	if out := call("derived", map[string]any{}); !strings.Contains(out, `"held"`) {
		t.Errorf("derived after the return: %s", out)
	}
	var br box.BringResult
	if err := json.Unmarshal([]byte(call("bring", map[string]string{"handle": "p1"})), &br); err != nil || len(br.Repos) == 0 || len(br.Repos[0].Heads) == 0 {
		t.Fatalf("bring: %+v, %v", br, err)
	}
	ref := br.Repos[0].Heads[0].Name
	if out, err := bash("", "git ls-tree --name-only "+ref+" && echo done"); err != nil || !strings.Contains(out, "child.txt") {
		t.Errorf("the brought ref %s lacks child.txt: %v, %q", ref, err, out)
	}

	// The end of the session ends the box's place; nothing of the test is left.
	call("return", map[string]any{})
	r.Close()
	closed = true
	if err := bs.Close(); err != nil {
		t.Errorf("close: %v\nstderr: %s", err, stderr.String())
	}
	if strings.Contains(stderr.String(), "left") {
		t.Errorf("a place was left behind:\n%s", stderr.String())
	}
	for n := range listed() {
		if !before[n] {
			t.Errorf("the test left the container %s", n)
		}
	}
}
