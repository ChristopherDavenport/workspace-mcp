package tools

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	workspace "github.com/ChristopherDavenport/agentworkspace"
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
		_, n, err := GitTreeName(ctx, f, ".")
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
	if _, _, err := GitTreeName(ctx, newWS(t, t.TempDir()), "."); !errors.Is(err, ErrNotRepo) {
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
	if _, n, err := GitTreeName(ctx, newWS(t, empty), "."); err != nil || n == "" {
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
	_, _, err := GitTreeName(ctx, f, ".")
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
		_, n, err := GitTreeName(ctx, f, ".")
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
	_, n1, err := gitTreeName(context.Background(), f, ".", false, true)
	if err != nil {
		t.Fatal(err)
	}
	write("a.txt", "changed\n")
	_, n2, err := gitTreeName(context.Background(), f, ".", false, true)
	if err != nil || n1 == n2 {
		t.Fatalf("a change under a filter attribute: %v, same %v", err, n1 == n2)
	}
	if _, err := os.Stat(mark); err == nil {
		t.Fatal("the repository's filter ran")
	}
	// With the check on, the repository is withheld before anything is read.
	if _, _, err := GitTreeName(context.Background(), f, "."); !errors.Is(err, ErrTreeWithheld) {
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
		_, n, err := GitTreeName(ctx, f, ".")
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
	if _, _, err := GitTreeName(context.Background(), newWS(t, dir), "."); !errors.Is(err, ErrTreeTooBig) {
		t.Errorf("a file over the bound: %v", err)
	}
}

// countingFS counts the opens of files it serves.
type countingFS struct {
	fs.FS
	opens *atomic.Int32
}

func (c countingFS) Open(name string) (fs.File, error) {
	if strings.HasSuffix(name, ".txt") {
		c.opens.Add(1)
	}
	return c.FS.Open(name)
}
func (c countingFS) Stat(name string) (fs.FileInfo, error) { return fs.Stat(c.FS, name) }
func (c countingFS) ReadLink(name string) (string, error)  { return fs.ReadLink(c.FS, name) }
func (c countingFS) Lstat(name string) (fs.FileInfo, error) {
	return fs.Lstat(c.FS, name)
}

type countingWS struct {
	workspace.Workspace
	opens *atomic.Int32
}

func (c countingWS) FS() fs.FS { return countingFS{c.Workspace.FS(), c.opens} }

func TestGitTreeNameReadsNoContentOfAnUnchangedTree(t *testing.T) {
	dir, write := gitRepo(t)
	for i := 0; i < 5; i++ {
		write(fmt.Sprintf("f%d.txt", i), fmt.Sprintf("content %d\n", i))
	}
	gitRun(t, dir, "add", "-A")
	gitRun(t, dir, "commit", "-q", "-m", "one")
	old := time.Now().Add(-time.Hour)
	for i := 0; i < 5; i++ {
		if err := os.Chtimes(filepath.Join(dir, fmt.Sprintf("f%d.txt", i)), old, old); err != nil {
			t.Fatal(err)
		}
	}
	base := newWS(t, dir)
	var opens atomic.Int32
	f := NewFiles(countingWS{base.Workspace(), &opens})
	ctx := context.Background()
	name := func() string {
		t.Helper()
		_, n, err := GitTreeName(ctx, f, ".")
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	first := name()
	if opens.Load() != 5 {
		t.Fatalf("the first naming read %d files; want 5", opens.Load())
	}
	opens.Store(0)
	if second := name(); second != first || opens.Load() != 0 {
		t.Errorf("a second naming of an unchanged tree read %d files (same name %v); want none", opens.Load(), second == first)
	}
	// An edit that keeps the size, with a new modification time, is seen and read.
	write("f2.txt", "CONTENT 2\n")
	later := old.Add(10 * time.Second)
	if err := os.Chtimes(filepath.Join(dir, "f2.txt"), later, later); err != nil {
		t.Fatal(err)
	}
	opens.Store(0)
	edited := name()
	if edited == first || opens.Load() != 1 {
		t.Errorf("a same-size edit: name changed %v, %d files read; want it seen and one read", edited != first, opens.Load())
	}
	// A cached entry is not trusted for an edit that keeps the size and the time of the
	// file: a different inode (a replaced file) is seen.
	tmp := filepath.Join(dir, "f2.tmp")
	if err := os.WriteFile(tmp, []byte("REPLACE 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(tmp, later, later); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, filepath.Join(dir, "f2.txt")); err != nil {
		t.Fatal(err)
	}
	if replaced := name(); replaced == edited {
		t.Error("a replaced file with the same size and time was not seen")
	}
}

// Git's racy rule: a file modified within two seconds of the read is not kept, so a
// second edit in the same tick is seen.
func TestGitTreeNameDoesNotTrustAFileJustWritten(t *testing.T) {
	dir, write := gitRepo(t)
	write("a.txt", "aaaa\n")
	gitRun(t, dir, "add", "-A")
	gitRun(t, dir, "commit", "-q", "-m", "one")
	f := newWS(t, dir)
	ctx := context.Background()
	name := func() string {
		t.Helper()
		_, n, err := GitTreeName(ctx, f, ".")
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	mt := time.Now()
	write("a.txt", "bbbb\n")
	if err := os.Chtimes(filepath.Join(dir, "a.txt"), mt, mt); err != nil {
		t.Fatal(err)
	}
	first := name()
	// The same size, and the same modification time: only the racy rule tells.
	write("a.txt", "cccc\n")
	if err := os.Chtimes(filepath.Join(dir, "a.txt"), mt, mt); err != nil {
		t.Fatal(err)
	}
	if name() == first {
		t.Error("an edit in the same tick, keeping size and time, was not seen")
	}
}

func TestGitTreeNameNeverCachesALink(t *testing.T) {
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
	_, n1, err := GitTreeName(ctx, f, ".")
	if err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(filepath.Join(dir, "ln"))
	if err := os.Symlink("b.txt", filepath.Join(dir, "ln")); err != nil {
		t.Fatal(err)
	}
	if _, n2, err := GitTreeName(ctx, f, "."); err != nil || n2 == n1 {
		t.Errorf("a retargeted link after a naming: %v, same %v", err, n2 == n1)
	}
}
