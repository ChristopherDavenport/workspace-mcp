//go:build docker

package command

// A real-docker run of the box over a folder whose Rust project is one level
// down: the place gets the cargo registry all the same. The registry is the
// test's own CARGO_HOME, never the user's. It runs the image named by
// AGENTWORKSPACE_CHECKOUT_IMAGE, which needs sh and git and no cargo, and is
// skipped when that is unset.

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDockerBoxNestedProjectGetsItsRegistry(t *testing.T) {
	image := os.Getenv("AGENTWORKSPACE_CHECKOUT_IMAGE")
	if image == "" {
		t.Skip("AGENTWORKSPACE_CHECKOUT_IMAGE is unset: name an image with sh and git to run it")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	// A cleanup, not a defer: the box's cleanup, which runs first, needs ctx.
	t.Cleanup(cancel)

	root := t.TempDir()
	cargoHome := filepath.Join(root, "cargo")
	folder := filepath.Join(root, "folder")
	for _, dir := range []string{filepath.Join(cargoHome, "registry"), folder} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(t, filepath.Join(cargoHome, "registry"), "marker", "of the test's registry\n")
	repo := gitRepo(ctx, t, folder)
	writeFile(t, repo, "Cargo.toml", "[package]\nname = \"x\"\nversion = \"0.0.0\"\n")
	output(ctx, t, "git", "-C", repo, "add", "Cargo.toml")
	output(ctx, t, "git", "-C", repo, "-c", "user.name=dax", "-c", "user.email=dax@example.com", "commit", "--quiet", "-m", "rust")

	cfg := writeConfig(t, root, os.Getenv("AGENTWORKSPACE_CHECKOUT_RUNTIME"), map[string]any{"image": image})
	b := runBox(ctx, t, buildBox(ctx, t, root), cfg, folder, "CARGO_HOME="+cargoHome)
	b.call("make", map[string]any{})
	got := b.bash(`cat "$CARGO_HOME/registry/marker"; echo "offline=$CARGO_NET_OFFLINE"`)
	if !strings.Contains(got, "of the test's registry") || !strings.Contains(got, "offline=true") {
		t.Errorf("the place of a folder with a nested Rust project answers %q, want the registry and offline=true", got)
	}
	b.call("return", map[string]any{})
	b.end()
}
