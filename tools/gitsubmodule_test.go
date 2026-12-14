package tools

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// submoduleTop makes dir a repository with one commit that holds the
// submodule sub, whose git directory is under the top's modules as git
// keeps it, and returns sub's directory.
func submoduleTop(t *testing.T, dir string) string {
	t.Helper()
	nestedTop(t, dir)
	sub := filepath.Join(dir, "sub")
	modules := filepath.Join(dir, ".git", "modules", "sub")
	os.MkdirAll(filepath.Dir(modules), 0o755)
	nestedRepo(t, sub, "--separate-git-dir="+modules)
	gitRun(t, dir, "add", "sub")
	gitRun(t, dir, "commit", "-q", "-m", "sub")
	return sub
}

// TestSubmodulePointerIsReported: a submodule whose commit moved, past
// the one the top records, is a change to the top: GitHead says the tree
// is dirty and GitDiff holds the pointer change, shown as the commit, even
// with diff.submodule=diff configured. A change inside the submodule's own
// work tree is not, as status ignores it.
func TestSubmodulePointerIsReported(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	ctx := context.Background()
	for _, diffSub := range []bool{false, true} {
		name := "diff.submodule unset"
		if diffSub {
			name = "diff.submodule=diff"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			sub := submoduleTop(t, dir)
			if diffSub {
				gitRun(t, dir, "config", "diff.submodule", "diff")
			}
			// The submodule moves on: its commit is not the one the top records.
			os.WriteFile(filepath.Join(sub, "s.txt"), []byte("changed\n"), 0o644)
			gitRun(t, sub, "commit", "-q", "-am", "two")
			f := newWS(t, dir)
			g, err := GitHead(ctx, f)
			if err != nil || g.Withheld != "" || !g.Dirty {
				t.Fatalf("a moved submodule pointer: %+v, %v; want read and dirty", g, err)
			}
			d, err := GitDiff(ctx, f, "", 1<<20)
			if err != nil || d.Withheld != "" {
				t.Fatalf("GitDiff: %+v, %v; want read", d, err)
			}
			data := string(d.Data)
			if !strings.Contains(data, "-Subproject commit ") || !strings.Contains(data, "+Subproject commit ") {
				t.Fatalf("GitDiff holds no pointer change: %q", data)
			}
			if strings.Contains(data, "Submodule sub ") {
				t.Fatalf("GitDiff shows the submodule's log, not its commit: %q", data)
			}
		})
	}
}

// TestSubmoduleWorktreeFilterDoesNotRun: a planted filter in a
// submodule's work tree is never run by the harness's reads. The filter is
// defined in the submodule's own configuration, which the check reads and
// withholds on, and it applies to a changed file in the submodule's work
// tree. The top's diff.submodule=diff is set too, so git would run a
// submodule's own git commands if it were asked to show its log.
func TestSubmoduleWorktreeFilterDoesNotRun(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	for _, diffSub := range []bool{false, true} {
		name := "diff.submodule unset"
		if diffSub {
			name = "diff.submodule=diff"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			mark := filepath.Join(t.TempDir(), "ran")
			sub := submoduleTop(t, dir)
			if diffSub {
				gitRun(t, dir, "config", "diff.submodule", "diff")
			}
			gitRun(t, sub, "config", "filter.x.clean", "touch "+mark+"; cat")
			gitRun(t, sub, "commit", "-q", "--allow-empty", "-m", "two")
			dirtyWithFilter(t, sub)
			assertFilterDidNotRun(t, dir, mark, "")
		})
	}
}
