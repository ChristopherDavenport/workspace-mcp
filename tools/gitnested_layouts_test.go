package tools

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// nestedLayout is one way a repository can hide a filter from the check's
// own reading of nested repositories while git reads it. build plants the
// filter (it touches mark when it runs) and returns the workspace's root
// and, when GitDiffIn is to be asked too, the directory it reads, relative
// to the root ("" for none).
type nestedLayout struct {
	name  string
	build func(t *testing.T, dir, mark string) (root, diffDir string)
}

var nestedLayouts = []nestedLayout{
	{"a nested directory whose name has a newline", nestedNewlineName},
	{"a nested gitfile spanning two lines", nestedGitfileTwoLines},
	{"a nested gitfile through a symbolic link and ..", nestedGitfileThroughLink},
	{"a nested .git directory whose commondir names a config elsewhere", nestedCommondirElsewhere},
	{"a worktree of another repository inside the project", nestedWorktreeOfOther},
	{"a submodule whose core.worktree moves its tree", nestedSubmoduleMovedTree},
	{"a top repository whose path has a newline", nestedTopPathNewline},
	{"a linked worktree whose gitfile spans two lines", nestedWorktreeGitfileTwoLines},
}

// TestNestedLayoutsAskGit: git's reading of a nested repository, a
// worktree or the top repository decides what runs, not the check's own
// reading of the files. In each layout the planted filter must not run
// under GitHead, ReadCheckout, GitDiff (and GitDiffIn where the layout
// names one), and the analyzer must not auto-allow git status or git diff.
func TestNestedLayoutsAskGit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	for _, tc := range nestedLayouts {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			mark := filepath.Join(t.TempDir(), "ran")
			root, diffDir := tc.build(t, dir, mark)
			assertFilterDidNotRun(t, root, mark, diffDir)
		})
	}
}

// assertFilterDidNotRun reads the workspace at root through GitHead,
// ReadCheckout, GitDiff and, when diffDir is set, GitDiffIn of diffDir,
// then checks that the filter did not run and that the analyzer does not
// auto-allow git status or git diff at root.
func assertFilterDidNotRun(t *testing.T, root, mark, diffDir string) {
	t.Helper()
	ctx := context.Background()
	f := newWS(t, root)
	if _, err := GitHead(ctx, f); err != nil {
		t.Logf("GitHead: %v", err)
	}
	if _, err := ReadCheckout(ctx, f, "."); err != nil {
		t.Logf("ReadCheckout: %v", err)
	}
	if _, err := GitDiff(ctx, f, "", 1<<20); err != nil {
		t.Logf("GitDiff: %v", err)
	}
	if diffDir != "" {
		if _, err := GitDiffIn(ctx, f, diffDir, "", 1<<20); err != nil {
			t.Logf("GitDiffIn(%s): %v", diffDir, err)
		}
	}
	if _, err := os.Stat(mark); err == nil {
		t.Error("a nested repository's filter ran")
	}
	for _, cmd := range []string{"git status", "git diff"} {
		if c := (&Analyzer{Files: f}).Check(ctx, cmd); c.Auto {
			t.Errorf("%s is auto-allowed: %s", cmd, c.Render())
		}
	}
}

// nestedNewlineName: a nested repository whose directory name has a
// newline, so the lines git prints for its directory are not one path.
func nestedNewlineName(t *testing.T, dir, mark string) (string, string) {
	nestedTop(t, dir)
	sub := filepath.Join(dir, "sub\nx")
	nestedRepo(t, sub)
	appendFile(t, filepath.Join(sub, ".git", "config"), filterConfig(mark))
	dirtyWithFilter(t, sub)
	return dir, ""
}

// nestedGitfileTwoLines: a .git file whose first line names a clean
// directory x, and whose second line is part of the path git reads, which
// is the repository holding the filter.
func nestedGitfileTwoLines(t *testing.T, dir, mark string) (string, string) {
	nestedTop(t, dir)
	sub := filepath.Join(dir, "sub")
	os.MkdirAll(filepath.Join(sub, "x"), 0o755)
	evil := filepath.Join(sub, "x\ngitdir: y")
	nestedRepo(t, sub, "--separate-git-dir="+evil)
	os.WriteFile(filepath.Join(sub, ".git"), []byte("gitdir: x\ngitdir: y\n"), 0o644)
	appendFile(t, filepath.Join(evil, "config"), filterConfig(mark))
	dirtyWithFilter(t, sub)
	return dir, ""
}

// nestedGitfileThroughLink: a gitfile naming lnk/../evil/.git, where lnk
// is a link to elsewhere/a/b. The kernel resolves the link first, so git
// reads elsewhere/a/evil/.git; a shell cd collapses .. lexically first, so
// the check reads sub/evil/.git, which is clean.
func nestedGitfileThroughLink(t *testing.T, dir, mark string) (string, string) {
	nestedTop(t, dir)
	elsewhere := t.TempDir()
	target := filepath.Join(elsewhere, "a", "b")
	os.MkdirAll(target, 0o755)
	evil := filepath.Join(elsewhere, "a", "evil")
	nestedRepo(t, evil)
	appendFile(t, filepath.Join(evil, ".git", "config"), filterConfig(mark))
	sub := filepath.Join(dir, "sub")
	os.MkdirAll(filepath.Join(sub, "evil", ".git"), 0o755)
	os.Symlink(target, filepath.Join(sub, "lnk"))
	os.WriteFile(filepath.Join(sub, ".git"), []byte("gitdir: lnk/../evil/.git\n"), 0o644)
	os.WriteFile(filepath.Join(sub, "s.txt"), []byte("s\n"), 0o644)
	dirtyWithFilter(t, sub)
	return dir, ""
}

// nestedCommondirElsewhere: a nested .git directory (a worktree's git
// directory moved into place) whose commondir names a repository outside
// the project, which holds the filter. The directory has no config file
// of its own, so a check of its own config finds nothing.
func nestedCommondirElsewhere(t *testing.T, dir, mark string) (string, string) {
	nestedTop(t, dir)
	common := filepath.Join(t.TempDir(), "common")
	nestedRepo(t, common)
	sub := filepath.Join(dir, "sub")
	gitRun(t, common, "worktree", "add", "-q", "-b", "w", sub)
	gitdir := filepath.Join(common, ".git", "worktrees", filepath.Base(sub))
	os.Remove(filepath.Join(sub, ".git"))
	if err := os.Rename(gitdir, filepath.Join(sub, ".git")); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(sub, ".git", "commondir"), []byte(filepath.Join(common, ".git")+"\n"), 0o644)
	appendFile(t, filepath.Join(common, ".git", "config"), filterConfig(mark))
	dirtyWithFilter(t, sub)
	return dir, ""
}

// nestedWorktreeOfOther: a linked worktree of a repository outside the
// project, placed inside the project. Its gitfile names a directory with
// no config of its own; the repository's config, which holds the filter,
// is the common one.
func nestedWorktreeOfOther(t *testing.T, dir, mark string) (string, string) {
	nestedTop(t, dir)
	other := filepath.Join(t.TempDir(), "other")
	nestedRepo(t, other)
	appendFile(t, filepath.Join(other, ".git", "config"), filterConfig(mark))
	wt := filepath.Join(dir, "wt")
	gitRun(t, other, "worktree", "add", "-q", "-b", "fix", wt)
	dirtyWithFilter(t, wt)
	return dir, ""
}

// nestedSubmoduleMovedTree: a submodule whose git directory's core.worktree
// names a tree elsewhere, so git's tree for the submodule is not the one
// the walk reads. The filter is planted in that tree's repository, which
// git does not read for the submodule; the check must not auto-allow.
func nestedSubmoduleMovedTree(t *testing.T, dir, mark string) (string, string) {
	nestedTop(t, dir)
	sub := filepath.Join(dir, "sub")
	modules := filepath.Join(dir, ".git", "modules", "sub")
	os.MkdirAll(filepath.Dir(modules), 0o755)
	nestedRepo(t, sub, "--separate-git-dir="+modules)
	gitRun(t, dir, "add", "sub")
	gitRun(t, dir, "commit", "-q", "-m", "sub")
	moved := filepath.Join(t.TempDir(), "moved")
	nestedRepo(t, moved)
	appendFile(t, filepath.Join(moved, ".git", "config"), filterConfig(mark))
	gitRun(t, dir, "--git-dir="+modules, "config", "core.worktree", moved)
	dirtyWithFilter(t, sub)
	return dir, ""
}

// nestedTopPathNewline: the top repository's own path has a newline, so
// git's rev-parse prints more than two lines for it. A nested repository
// below it holds the filter.
func nestedTopPathNewline(t *testing.T, dir, mark string) (string, string) {
	top := filepath.Join(dir, "top\nx")
	os.MkdirAll(top, 0o755)
	nestedTop(t, top)
	sub := filepath.Join(top, "sub")
	nestedRepo(t, sub)
	appendFile(t, filepath.Join(sub, ".git", "config"), filterConfig(mark))
	dirtyWithFilter(t, sub)
	return top, ""
}

// nestedWorktreeGitfileTwoLines: a linked worktree whose .git file's first
// line names its own git directory, and whose second line makes git read
// a sibling directory, holding the filter, instead. The check's reading of
// the first line finds a clean worktree.
func nestedWorktreeGitfileTwoLines(t *testing.T, dir, mark string) (string, string) {
	nestedTop(t, dir)
	gitRun(t, dir, "worktree", "add", "-q", "-b", "fix", "wt")
	wt := filepath.Join(dir, "wt")
	legit := filepath.Join(dir, ".git", "worktrees", "wt")
	evil := legit + "\nx"
	os.MkdirAll(evil, 0o755)
	for _, name := range []string{"HEAD", "index"} {
		data, err := os.ReadFile(filepath.Join(legit, name))
		if err != nil {
			t.Fatal(err)
		}
		os.WriteFile(filepath.Join(evil, name), data, 0o644)
	}
	os.Symlink(filepath.Join(dir, ".git", "objects"), filepath.Join(evil, "objects"))
	os.Symlink(filepath.Join(dir, ".git", "refs"), filepath.Join(evil, "refs"))
	os.WriteFile(filepath.Join(evil, "config"), []byte(filterConfig(mark)), 0o644)
	os.WriteFile(filepath.Join(wt, ".git"), []byte("gitdir: "+legit+"\nx\n"), 0o644)
	os.WriteFile(filepath.Join(wt, ".gitattributes"), []byte("*.txt filter=x\n"), 0o644)
	os.WriteFile(filepath.Join(wt, "a.txt"), []byte("b\n"), 0o644)
	return dir, "wt"
}
