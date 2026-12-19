package tools

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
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

func gitRepo(t *testing.T) (string, func(name, content string)) {
	t.Helper()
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
	return dir, write
}

func TestGitTreeNameSeesFilesWhoseNamesWouldBreakAShell(t *testing.T) {
	dir, write := gitRepo(t)
	write("real.txt", "real\n")
	write("-dash.txt", "dash\n")
	write("x\n?? y", "newline\n")
	write("sp ace\ttab.txt", "tab\n")
	gitRun(t, dir, "add", "-A")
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
	for _, file := range []string{"real.txt", "-dash.txt", "x\n?? y", "sp ace\ttab.txt"} {
		write(file, "edited\n")
		if name() == clean {
			t.Errorf("an edit of %q did not change the name", file)
		}
		write(file, map[string]string{"real.txt": "real\n", "-dash.txt": "dash\n", "x\n?? y": "newline\n", "sp ace\ttab.txt": "tab\n"}[file])
		if name() != clean {
			t.Errorf("restoring %q did not restore the name", file)
		}
	}
	// A new untracked file with such a name is seen.
	write("-new\nfile", "n\n")
	if name() == clean {
		t.Error("an untracked file with a newline in its name was not seen")
	}
}

// Nothing the repository names runs: not a clean filter, whatever the timestamps.
func TestGitTreeNameRunsNoFilter(t *testing.T) {
	dir, write := gitRepo(t)
	write("a.txt", "a\n")
	write(".gitattributes", "*.txt filter=x\n")
	gitRun(t, dir, "add", "-A")
	gitRun(t, dir, "commit", "-q", "-m", "one")
	// The filter is set after the commit, as a process of the model's could set it
	// between the check of the configuration and the read.
	mark := filepath.Join(t.TempDir(), "ran")
	gitRun(t, dir, "config", "filter.x.clean", "touch "+mark+"; cat")
	gitRun(t, dir, "config", "diff.x.textconv", "touch "+mark+"; cat")
	old := time.Now().Add(-48 * time.Hour)
	for _, n := range []string{"a.txt", ".gitattributes"} {
		if err := os.Chtimes(filepath.Join(dir, n), old, old); err != nil {
			t.Fatal(err)
		}
	}
	write("b.txt", "untracked\n")
	f := newWS(t, dir)
	n1, err := gitTreeName(context.Background(), f, ".", false)
	if err != nil {
		t.Fatal(err)
	}
	write("a.txt", "changed\n")
	n2, err := gitTreeName(context.Background(), f, ".", false)
	if err != nil || n1 == n2 {
		t.Fatalf("a change under a filter attribute: %v, same %v", err, n1 == n2)
	}
	if _, err := os.Stat(mark); err == nil {
		t.Fatal("the repository's filter ran")
	}
	// With the check on, the repository is withheld before anything is read.
	if _, err := GitTreeName(context.Background(), f, "."); !errors.Is(err, ErrTreeWithheld) {
		t.Errorf("a filter in the configuration: %v", err)
	}
}

func TestGitTreeNameSeesADeletedFileAndARetargetedLink(t *testing.T) {
	dir, write := gitRepo(t)
	write("a.txt", "a\n")
	write("b.txt", "b\n")
	if err := os.Symlink("a.txt", filepath.Join(dir, "ln")); err != nil {
		t.Fatal(err)
	}
	gitRun(t, dir, "add", "-A")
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
	// A deleted tracked file.
	if err := os.Remove(filepath.Join(dir, "b.txt")); err != nil {
		t.Fatal(err)
	}
	deleted := name()
	if deleted == clean {
		t.Error("a deleted tracked file did not change the name")
	}
	write("b.txt", "b\n")
	if name() != clean {
		t.Error("restoring the file did not restore the name")
	}
	// A link retargeted: the link text is hashed, never the file it leads to.
	if err := os.Remove(filepath.Join(dir, "ln")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("b.txt", filepath.Join(dir, "ln")); err != nil {
		t.Fatal(err)
	}
	if name() == clean {
		t.Error("a retargeted link did not change the name")
	}
	// Editing the target of an unchanged link changes the name through the target's own entry only.
	if err := os.Remove(filepath.Join(dir, "ln")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("a.txt", filepath.Join(dir, "ln")); err != nil {
		t.Fatal(err)
	}
	if name() != clean {
		t.Error("the link put back did not restore the name")
	}
	// A link that points outside the workspace is not followed.
	if err := os.Remove(filepath.Join(dir, "ln")); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte("s1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(dir, "ln")); err != nil {
		t.Fatal(err)
	}
	outside := name()
	if err := os.WriteFile(secret, []byte("s2"), 0o644); err != nil {
		t.Fatal(err)
	}
	if name() != outside {
		t.Error("the content a link leads to was read")
	}
}

func TestGitTreeNameIsUnknownBeyondItsBounds(t *testing.T) {
	dir, write := gitRepo(t)
	write("a.txt", "a\n")
	gitRun(t, dir, "add", "-A")
	gitRun(t, dir, "commit", "-q", "-m", "one")
	big := filepath.Join(dir, "big.bin")
	fh, err := os.Create(big)
	if err != nil {
		t.Fatal(err)
	}
	if err := fh.Truncate(treeMaxFileBytes + 1); err != nil {
		t.Fatal(err)
	}
	fh.Close()
	if _, err := GitTreeName(context.Background(), newWS(t, dir), "."); !errors.Is(err, ErrTreeTooBig) {
		t.Errorf("a file over the bound: %v", err)
	}
}
