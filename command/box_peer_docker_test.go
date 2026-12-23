//go:build docker

package command

// A real-docker run of the box's derived places: one session makes a place, a second derives
// one from it, writes and commits a file there and returns; the first could not read the file
// before, brings the work and reads the commit. A derived place whose session ends without a
// return rests, is reopened by a third session, and goes on after its source has returned; its
// held work is then landed in the person's repository.
//
// The sessions are Server.Connect calls on one box server made in this process (NewBoxServer):
// derive needs its source held by a session of the same server, so a harness in the same
// process as the server, as dax is, connects each in memory as here.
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
	workspace "github.com/ChristopherDavenport/agentworkspace"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/connect"
)

// madeID is the id of the place a make, derive or reopen answered.
func madeID(t *testing.T, out string) string {
	t.Helper()
	var ans struct {
		Made workspace.Made `json:"made"`
	}
	if err := json.Unmarshal([]byte(out), &ans); err != nil || ans.Made.ID == "" {
		t.Fatalf("no place in %q: %v", out, err)
	}
	return ans.Made.ID
}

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
		t.Cleanup(func() { r.Close() })
		return r
	}
	try := func(r *connect.Remote, tool string, args any) (string, error) {
		t.Helper()
		raw, err := json.Marshal(args)
		if err != nil {
			t.Fatal(err)
		}
		res, err := r.Call(ctx, connect.Call{Tool: tool, Call: agenttool.Call{ID: tool, Args: raw}})
		return res.Output.String(), err
	}
	call := func(r *connect.Remote, tool string, args any) string {
		t.Helper()
		out, err := try(r, tool, args)
		if err != nil {
			t.Fatalf("%s: %v\n%s\nstderr: %s", tool, err, out, stderr.String())
		}
		return out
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
	commit := func(r *connect.Remote, file, message string) {
		t.Helper()
		call(r, "write", map[string]string{"path": file, "content": message + "\n"})
		if out, err := bash(r, "git add "+file+" && git commit -q -m '"+message+"'"); err != nil {
			t.Fatalf("the commit of %s: %v\n%s", file, err, out)
		}
	}

	first := session()
	firstID := madeID(t, call(first, "make", map[string]any{}))
	second := session()
	secondID := madeID(t, call(second, "derive", map[string]string{"from": firstID}))
	commit(second, "child.txt", "child work")

	// The source cannot read the derived place's file, and cannot drop it while it is held.
	if out, err := bash(first, "test ! -e child.txt && echo absent"); err != nil || !strings.Contains(out, "absent") {
		t.Errorf("the source sees the derived place's file: %v, %q", err, out)
	}
	if out, err := try(first, "drop", map[string]string{"place": secondID}); err == nil || connect.Reason(err) != "in-use" {
		t.Errorf("drop of a held place: %v, %q", err, out)
	}
	if out := call(first, "derived", map[string]string{"of": firstID}); !strings.Contains(out, `"working"`) {
		t.Errorf("derived while the place works: %s", out)
	}
	call(second, "return", map[string]any{})
	if out := call(first, "derived", map[string]string{"of": firstID}); !strings.Contains(out, `"held"`) {
		t.Errorf("derived after the return: %s", out)
	}

	// bring writes the held work as branches, and the caller reads the commit.
	var br workspace.Brought
	if err := json.Unmarshal([]byte(call(first, "bring", map[string]string{"from": secondID, "as": "second"})), &br); err != nil || len(br.Repos) == 0 || len(br.Repos[0].Refs) == 0 {
		t.Fatalf("bring: %+v, %v", br, err)
	}
	ref := br.Repos[0].Refs[0].Name
	if !strings.HasPrefix(ref, "refs/heads/brought/second/") {
		t.Errorf("the brought ref is %q", ref)
	}
	if out, err := bash(first, "git log -1 --format=%s "+ref); err != nil || !strings.Contains(out, "child work") {
		t.Errorf("the brought commit cannot be read: %v, %q", err, out)
	}
	if out, err := try(first, "bring", map[string]string{"from": secondID, "as": "second"}); err == nil || connect.Reason(err) != "gone" {
		t.Errorf("a second bring: %v, %q", err, out)
	}

	// A derived place left at rest is reopened, and works on after its source returned.
	third := session()
	thirdID := madeID(t, call(third, "derive", map[string]string{"from": firstID}))
	commit(third, "third.txt", "third work")
	if err := third.Close(); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(200 * time.Millisecond) {
		out := call(first, "derived", map[string]string{"of": firstID})
		if strings.Contains(out, `"resting"`) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the place did not rest: %s", out)
		}
	}
	call(first, "return", map[string]any{})
	fourth := session()
	var out string
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(200 * time.Millisecond) {
		// The third session's holds go a moment after the maker has the place resting.
		out, err = try(fourth, "reopen", map[string]string{"place": thirdID})
		if err == nil || connect.Reason(err) != "in-use" || time.Now().After(deadline) {
			break
		}
	}
	if err != nil {
		t.Fatalf("reopen: %v, %q", err, out)
	}
	if out, err := bash(fourth, "cat third.txt"); err != nil || !strings.Contains(out, "third work") {
		t.Errorf("the reopened place's file: %v, %q", err, out)
	}
	if out := call(fourth, "return", map[string]any{}); !strings.Contains(out, "brought or landed") {
		t.Errorf("the derived place's return: %s", out)
	}
	land := call(session(), "land", map[string]string{"place": thirdID})
	var landed workspace.Returned
	if err := json.Unmarshal([]byte(land), &landed); err != nil || len(landed.Repos) == 0 || landed.Repos[0].Branch == "" {
		t.Fatalf("land: %s, %v", land, err)
	}
	if log := git(repo, "log", "--format=%s", landed.Repos[0].Branch); !strings.Contains(log, "third work") {
		t.Errorf("the landed branch's log: %s", log)
	}
}
