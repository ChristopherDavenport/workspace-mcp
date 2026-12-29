//go:build docker

package command

// What a stdio client that does not wait leaves: it closes the box's input, as
// the stdio transport ends a server, and soon after sends SIGTERM and SIGKILL.

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/connect"
)

// TestDockerBoxCutShort: whenever in the box's end its client kills it, the next
// box's sweep brings the place's work back and leaves no container.
func TestDockerBoxCutShort(t *testing.T) {
	image := os.Getenv("AGENTWORKSPACE_CHECKOUT_IMAGE")
	if image == "" {
		t.Skip("AGENTWORKSPACE_CHECKOUT_IMAGE is unset: name an image with sh and git to run it")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	t.Cleanup(cancel)
	bin := buildBox(ctx, t, t.TempDir())
	for _, wait := range []time.Duration{time.Millisecond, 200 * time.Millisecond, 500 * time.Millisecond, time.Second, 2 * time.Second, time.Minute} {
		t.Run(wait.String(), func(t *testing.T) {
			root := t.TempDir()
			cfg := writeConfig(t, root, os.Getenv("AGENTWORKSPACE_CHECKOUT_RUNTIME"), map[string]any{"image": image})
			repo := gitRepo(ctx, t, root)
			before := containers(ctx, t)

			cmd := exec.CommandContext(ctx, bin, "box", "--config", cfg, "--dir", repo)
			r, err := connect.Connect(ctx, &sdk.CommandTransport{Command: cmd, TerminateDuration: wait}, connect.ConnectOptions{Name: "test", Version: "1", Sets: askHarness})
			if err != nil {
				t.Fatal(err)
			}
			b := &boxProcess{t: t, ctx: ctx, cmd: cmd, r: r}
			b.call("make", map[string]any{})
			place := added(before, containers(ctx, t))
			b.call("write", map[string]string{"path": "work.txt", "content": "work\n"})
			started := time.Now()
			_ = r.Close()
			t.Logf("the box ended %v after its input: %v; containers left %q", time.Since(started).Round(time.Millisecond), cmd.ProcessState, added(before, containers(ctx, t)))

			next := runBox(ctx, t, bin, cfg, repo)
			started = time.Now()
			swept := next.call("sweep", map[string]any{})
			t.Logf("sweep took %v: %s", time.Since(started).Round(time.Millisecond), swept)
			if !json.Valid([]byte(swept)) {
				t.Errorf("sweep answered %q", swept)
			}
			now := containers(ctx, t)
			for _, c := range place {
				if slices.Contains(now, c) {
					t.Errorf("the container %s is left after the sweep", c)
				}
			}
			var landed bool
			for _, ref := range strings.Fields(output(ctx, t, "git", "-C", repo, "for-each-ref", "--format=%(refname)", "refs/heads/workspace/")) {
				out, err := exec.CommandContext(ctx, "git", "-C", repo, "show", ref+":work.txt").Output()
				landed = landed || err == nil && string(out) == "work\n"
			}
			if !landed {
				t.Error("the place's work is on no branch")
			}
			next.end()
		})
	}
}
