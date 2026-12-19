package tools

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestGitTreeNameFollowsContent(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	dir := t.TempDir()
	gitRun(t, dir, "init", "-q", "-b", "main")
	write := func(name, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("a.txt", "a\n")
	write(".gitignore", "ignored.txt\n")
	gitRun(t, dir, "add", ".")
	gitRun(t, dir, "commit", "-q", "-m", "one")
	f := newWS(t, dir)
	ctx := context.Background()
	name := func() string {
		t.Helper()
		n, err := GitTreeName(ctx, f, ".")
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	clean := name()
	if len(clean) != 64 || name() != clean {
		t.Fatalf("a clean tree's name is not stable: %q", clean)
	}
	write("ignored.txt", "x\n")
	if name() != clean {
		t.Error("an ignored file changed the name")
	}
	write("a.txt", "b\n")
	edited := name()
	if edited == clean {
		t.Error("an edit did not change the name")
	}
	write("a.txt", "a\n")
	if name() != clean {
		t.Error("restoring the file did not restore the name")
	}
	write("new.txt", "n\n")
	withNew := name()
	if withNew == clean {
		t.Error("an untracked file did not change the name")
	}
	write("new.txt", "n2\n")
	if name() == withNew {
		t.Error("an edit of an untracked file did not change the name")
	}
	if err := os.Remove(filepath.Join(dir, "new.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "a.txt")); err != nil {
		t.Fatal(err)
	}
	if name() == clean {
		t.Error("a deleted file did not change the name")
	}
	// A path with a space and a link.
	write("with space.txt", "s\n")
	_ = os.Symlink("a.txt", filepath.Join(dir, "ln"))
	if n := name(); n == clean {
		t.Error("new paths did not change the name")
	}
	// A commit with no change of content is a different commit, so another name.
	gitRun(t, dir, "add", "-A")
	gitRun(t, dir, "commit", "-q", "-m", "two")
	if name() == clean {
		t.Error("a commit left the name as it was")
	}
}

func TestGitTreeNameRefusals(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	ctx := context.Background()
	if _, err := GitTreeName(ctx, newWS(t, t.TempDir()), "."); !errors.Is(err, ErrNotRepo) {
		t.Errorf("a directory with no repository: %v", err)
	}
	dir := t.TempDir()
	gitRun(t, dir, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, dir, "add", "a.txt")
	gitRun(t, dir, "commit", "-q", "-m", "one")
	f := newWS(t, dir)
	// A repository with no commit has a name too.
	empty := t.TempDir()
	gitRun(t, empty, "init", "-q", "-b", "main")
	if n, err := GitTreeName(ctx, newWS(t, empty), "."); err != nil || n == "" {
		t.Errorf("a repository with no commit: %q, %v", n, err)
	}
	// A filter the repository sets is a program: the tree is not named, and it never runs.
	mark := filepath.Join(t.TempDir(), "ran")
	gitRun(t, dir, "config", "filter.x.clean", "touch "+mark+"; cat")
	if err := os.WriteFile(filepath.Join(dir, ".gitattributes"), []byte("*.txt filter=x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := GitTreeName(ctx, f, ".")
	if !errors.Is(err, ErrTreeWithheld) || !strings.Contains(err.Error(), "filter") && err.Error() == "" {
		t.Errorf("a filter: %v", err)
	}
	if _, serr := os.Stat(mark); serr == nil {
		t.Error("the repository's filter ran")
	}
}
