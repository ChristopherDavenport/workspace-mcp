//go:build docker

package command

// A real-docker run of a group over MCP: one session's place serves a git repository, a place
// made in the same group and one derived into it read it by the first's name, and a place in
// no group does not. It runs the image named by AGENTWORKSPACE_CHECKOUT_IMAGE (sh and git,
// with git daemon), under runc, which a group needs, and is skipped without it.

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agenttool"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/connect"
)

func TestDockerBoxGroup(t *testing.T) {
	image := os.Getenv("AGENTWORKSPACE_CHECKOUT_IMAGE")
	if image == "" {
		t.Skip("AGENTWORKSPACE_CHECKOUT_IMAGE is unset: name an image with sh and git to run it")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	root := t.TempDir()
	bin, repo := buildBox(ctx, t, root), gitRepo(ctx, t, root)
	cfg := writeConfig(t, root, "runc", map[string]any{"image": image, "allow": map[string]bool{"groups": true}})
	before := networks(ctx, t)
	var stderr bytes.Buffer
	bs, err := Options{}.NewBoxServer(ctx, BoxServerOptions{Config: cfg, Dir: repo, Self: bin, Stderr: &stderr})
	if err != nil {
		t.Fatalf("the box server: %v", err)
	}
	defer func() {
		if err := bs.Close(); err != nil {
			t.Errorf("close: %v\nstderr: %s", err, stderr.String())
		}
		// Only groups' networks: others on this machine come and go.
		for _, n := range added(before, networks(ctx, t)) {
			if strings.HasSuffix(n, "-site-group") {
				t.Errorf("the group's network is left: %s", n)
			}
		}
	}()

	// place is a session with a place of its own, asked for with args.
	place := func(tool string, args map[string]string) (*connect.Remote, string) {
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
		raw, err := json.Marshal(args)
		if err != nil {
			t.Fatal(err)
		}
		res, err := r.Call(ctx, connect.Call{Tool: tool, Call: agenttool.Call{ID: tool, Args: raw}})
		if err != nil {
			t.Fatalf("%s %v: %v\n%s\nstderr: %s", tool, args, err, res.Output.String(), stderr.String())
		}
		return r, res.Output.String()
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

	web, made := place("make", map[string]string{"group": "site", "member": "web"})
	if !strings.Contains(made, "web.internal") {
		t.Errorf("the statement does not say the place's name: %s", made)
	}
	client, _ := place("make", map[string]string{"group": "site", "member": "client"})
	child, _ := place("derive", map[string]string{"from": madeID(t, made), "group": "site", "member": "child"})
	alone, _ := place("make", map[string]string{})

	if out, err := bash(web, `mkdir -p /tmp/srv && git clone -q --bare . /tmp/srv/r.git && git -C /tmp/srv/r.git tag from-web &&
{ setsid git daemon --export-all --base-path=/tmp/srv --listen=0.0.0.0 >/tmp/daemon.log 2>&1 </dev/null & } &&
timeout 20 sh -c 'until git ls-remote git://127.0.0.1/r.git >/dev/null 2>&1; do sleep 0.1; done'`); err != nil {
		t.Fatalf("the server: %v\n%s", err, out)
	}
	const read = "timeout 20 git ls-remote --tags git://web.internal/r.git"
	for name, r := range map[string]*connect.Remote{"client": client, "child": child} {
		if out, err := bash(r, read); err != nil || !strings.Contains(out, "from-web") {
			t.Errorf("%s does not reach web: %v\n%s", name, err, out)
		}
	}
	// The failed look-up is the command's, so it is in the answer: err is the call's.
	if out, err := bash(alone, read); err != nil || strings.Contains(out, "from-web") || !strings.Contains(out, "[exit 128]") {
		t.Errorf("a place in no group reaches web, or does not get to ask: %v\n%s", err, out)
	}
	// A derived place rests when its session ends, so this one is ended here.
	if res, err := child.Call(ctx, connect.Call{Tool: "abandon", Call: agenttool.Call{ID: "abandon", Args: json.RawMessage(`{}`)}}); err != nil {
		t.Errorf("abandon: %v\n%s", err, res.Output.String())
	}
}
