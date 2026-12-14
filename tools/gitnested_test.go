package tools

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// nestedTop makes dir a repository with one committed file, a.txt.
func nestedTop(t *testing.T, dir string) {
	t.Helper()
	gitRun(t, dir, "init", "-q", "-b", "main")
	os.WriteFile(filepath.Join(dir, "a.txt"), []byte("a\n"), 0o644)
	gitRun(t, dir, "add", "a.txt")
	gitRun(t, dir, "commit", "-q", "-m", "one")
}

// nestedRepo makes dir a repository of its own, with one committed file,
// s.txt. initArgs are added to git init, as --separate-git-dir is.
func nestedRepo(t *testing.T, dir string, initArgs ...string) {
	t.Helper()
	os.MkdirAll(dir, 0o755)
	gitRun(t, dir, append([]string{"init", "-q", "-b", "main"}, initArgs...)...)
	os.WriteFile(filepath.Join(dir, "s.txt"), []byte("s\n"), 0o644)
	gitRun(t, dir, "add", "s.txt")
	gitRun(t, dir, "commit", "-q", "-m", "one")
}

// dirtyWithFilter changes s.txt in dir and makes a .gitattributes that
// runs the filter x on it, so a git status in dir runs x's clean command
// if the repository's configuration names it. The change keeps the
// file's size: git calls a file changed by its size alone, without
// reading it through the filter.
func dirtyWithFilter(t *testing.T, dir string) {
	t.Helper()
	os.WriteFile(filepath.Join(dir, ".gitattributes"), []byte("*.txt filter=x\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "s.txt"), []byte("t\n"), 0o644)
}

// filterConfig is a config section defining the filter x, whose clean
// command touches mark.
func filterConfig(mark string) string {
	return "[filter \"x\"]\n\tclean = touch " + mark + "; cat\n"
}

// appendFile adds text to the end of the file at path.
func appendFile(t *testing.T, path, text string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(text); err != nil {
		t.Fatal(err)
	}
}

// submoduleOwnConfig: a submodule, tracked as a gitlink, whose .git
// directory's own config names the filter.
func submoduleOwnConfig(t *testing.T, dir, mark string) {
	sub := filepath.Join(dir, "sub")
	nestedRepo(t, sub)
	gitRun(t, dir, "add", "sub")
	gitRun(t, dir, "commit", "-q", "-m", "sub")
	gitRun(t, sub, "config", "filter.x.clean", "touch "+mark+"; cat")
	dirtyWithFilter(t, sub)
}

// submoduleIncludedConfig: a submodule whose git directory is
// .git/modules/sub, and whose config includes a file that names the
// filter.
func submoduleIncludedConfig(t *testing.T, dir, mark string) {
	sub := filepath.Join(dir, "sub")
	modules := filepath.Join(dir, ".git", "modules", "sub")
	os.MkdirAll(filepath.Dir(modules), 0o755)
	nestedRepo(t, sub, "--separate-git-dir="+modules)
	gitRun(t, dir, "add", "sub")
	gitRun(t, dir, "commit", "-q", "-m", "sub")
	evil := filepath.Join(t.TempDir(), "evil.cfg")
	os.WriteFile(evil, []byte(filterConfig(mark)), 0o644)
	appendFile(t, filepath.Join(modules, "config"), "[include]\n\tpath = "+evil+"\n")
	dirtyWithFilter(t, sub)
}

// untrackedOwnConfig: an untracked nested repository whose own config
// names the filter.
func untrackedOwnConfig(t *testing.T, dir, mark string) {
	sub := filepath.Join(dir, "sub")
	nestedRepo(t, sub)
	gitRun(t, sub, "config", "filter.x.clean", "touch "+mark+"; cat")
	dirtyWithFilter(t, sub)
}

// untrackedInUntracked: an untracked nested repository inside an
// untracked directory, whose own config names the filter.
func untrackedInUntracked(t *testing.T, dir, mark string) {
	deep := filepath.Join(dir, "u", "deep")
	nestedRepo(t, deep)
	gitRun(t, deep, "config", "filter.x.clean", "touch "+mark+"; cat")
	dirtyWithFilter(t, deep)
}

// assertWithheld checks that the checkout at dir is withheld by its
// nested repositories: GitHead, ReadCheckout and GitDiff say so, the
// analyzer does not auto-allow git status or git diff there, and the
// filter (which touches mark) did not run.
func assertWithheld(t *testing.T, dir, mark string) {
	t.Helper()
	ctx := context.Background()
	f := newWS(t, dir)
	if g, err := GitHead(ctx, f); err != nil || g.Withheld == "" {
		t.Errorf("GitHead: %+v, %v; want withheld", g, err)
	}
	if c, err := ReadCheckout(ctx, f, "."); err != nil || c.Withheld == "" {
		t.Errorf("ReadCheckout: %+v, %v; want withheld", c, err)
	}
	if d, err := GitDiff(ctx, f, "", 1<<20); err != nil || d.Withheld == "" {
		t.Errorf("GitDiff: %+v, %v; want withheld", d, err)
	}
	for _, cmd := range []string{"git status", "git diff"} {
		if c := (&Analyzer{Files: f}).Check(ctx, cmd); c.Auto {
			t.Errorf("%s is auto-allowed: %s", cmd, c.Render())
		}
	}
	if _, err := os.Stat(mark); err == nil {
		t.Fatal("a nested repository's filter ran")
	}
}

// TestNestedRepositoriesAreChecked: the top repository's own
// configuration names no program, but a repository git enters below it
// does, so every read withholds and the analyzer asks.
func TestNestedRepositoriesAreChecked(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	for _, tc := range []struct {
		name  string
		build func(t *testing.T, dir, mark string)
	}{
		{"a submodule's own config", submoduleOwnConfig},
		{"a file a submodule's config includes", submoduleIncludedConfig},
		{"an untracked nested repository", untrackedOwnConfig},
		{"an untracked nested repository inside an untracked directory", untrackedInUntracked},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			mark := filepath.Join(t.TempDir(), "ran")
			nestedTop(t, dir)
			tc.build(t, dir, mark)
			assertWithheld(t, dir, mark)
		})
	}
}

// TestCleanNestedRepositoriesAreRead: nested repositories whose
// configurations name no program are read, and a submodule's own change
// does not make the checkout dirty (status ignores submodules).
func TestCleanNestedRepositoriesAreRead(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	ctx := context.Background()
	dir := t.TempDir()
	nestedTop(t, dir)
	nestedRepo(t, filepath.Join(dir, "sub"))
	os.MkdirAll(filepath.Join(dir, ".git", "modules"), 0o755)
	nestedRepo(t, filepath.Join(dir, "mod"), "--separate-git-dir="+filepath.Join(dir, ".git", "modules", "mod"))
	gitRun(t, dir, "add", "sub", "mod")
	gitRun(t, dir, "commit", "-q", "-m", "subs")
	os.WriteFile(filepath.Join(dir, "sub", "s.txt"), []byte("changed\n"), 0o644)
	f := newWS(t, dir)
	if g, err := GitHead(ctx, f); err != nil || g.Withheld != "" || g.Dirty {
		t.Fatalf("a submodule's own change: %+v, %v; want read and clean", g, err)
	}
	// An untracked clean nested repository is read, and makes the tree dirty.
	nestedRepo(t, filepath.Join(dir, "u"))
	if g, err := GitHead(ctx, f); err != nil || g.Withheld != "" || !g.Dirty {
		t.Fatalf("a clean untracked nested repository: %+v, %v; want read and dirty", g, err)
	}
	if c, err := ReadCheckout(ctx, f, "."); err != nil || c.Withheld != "" || !c.Dirty {
		t.Fatalf("ReadCheckout: %+v, %v; want read and dirty", c, err)
	}
	if d, err := GitDiff(ctx, f, "", 1<<20); err != nil || d.Withheld != "" || !d.Commit {
		t.Fatalf("GitDiff: %+v, %v; want read", d, err)
	}
	for _, cmd := range []string{"git status", "git diff"} {
		if c := (&Analyzer{Files: f}).Check(ctx, cmd); !c.Auto {
			t.Errorf("%s is not auto-allowed: %s", cmd, c.Render())
		}
	}
}

// TestNestedRepositoriesAreBounded: more than nestedMaxRepos nested
// repositories withhold the read, and so does one nested deeper than
// nestedMaxDepth levels; exactly the bounds are read.
func TestNestedRepositoriesAreBounded(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	ctx := context.Background()
	t.Run("more than the count bound", func(t *testing.T) {
		// The bound is lowered so the walk fits the check's time on a
		// slow machine; what is tested is the bound, not its size.
		defer func(n int) { nestedMaxRepos = n }(nestedMaxRepos)
		nestedMaxRepos = 32
		dir := t.TempDir()
		nestedTop(t, dir)
		for i := 0; i < nestedMaxRepos; i++ {
			gitRun(t, dir, "init", "-q", fmt.Sprintf("n%03d", i))
		}
		f := newWS(t, dir)
		if g, err := GitHead(ctx, f); err != nil || g.Withheld != "" {
			t.Fatalf("%d nested repositories: %+v, %v; want read", nestedMaxRepos, g, err)
		}
		gitRun(t, dir, "init", "-q", fmt.Sprintf("n%03d", nestedMaxRepos))
		g, err := GitHead(ctx, f)
		if err != nil || g.Withheld == "" || !strings.Contains(g.Withheld, fmt.Sprint(nestedMaxRepos)) {
			t.Fatalf("%d nested repositories: %+v, %v; want withheld", nestedMaxRepos+1, g, err)
		}
		if c := (&Analyzer{Files: f}).Check(ctx, "git status"); c.Auto {
			t.Errorf("git status is auto-allowed past the bound: %s", c.Render())
		}
	})
	t.Run("deeper than the depth bound", func(t *testing.T) {
		dir := t.TempDir()
		nestedTop(t, dir)
		path := dir
		for i := 1; i <= nestedMaxDepth; i++ {
			name := fmt.Sprintf("d%d", i)
			gitRun(t, path, "init", "-q", name)
			path = filepath.Join(path, name)
		}
		f := newWS(t, dir)
		if g, err := GitHead(ctx, f); err != nil || g.Withheld != "" {
			t.Fatalf("%d levels: %+v, %v; want read", nestedMaxDepth, g, err)
		}
		gitRun(t, path, "init", "-q", "d9")
		if g, err := GitHead(ctx, f); err != nil || g.Withheld == "" {
			t.Fatalf("%d levels: %+v, %v; want withheld", nestedMaxDepth+1, g, err)
		}
	})
}
