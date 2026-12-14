package tools

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestANestedHooksPathWithholdsOnlyAStrictCheck: a submodule whose config
// sets only core.hooksPath (husky's) is a reason for a strict check, which
// the line runs without the auto-allow environment, but not for a check of
// a line that runs with it: GitHead, GitDiff, ReadCheckout and an
// auto-allowed git status read the repository, while execConfigKey with
// strict still refuses it.
func TestANestedHooksPathWithholdsOnlyAStrictCheck(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	ctx := context.Background()
	dir := t.TempDir()
	nestedTop(t, dir)
	sub := filepath.Join(dir, "sub")
	nestedRepo(t, sub)
	gitRun(t, dir, "add", "sub")
	gitRun(t, dir, "commit", "-q", "-m", "sub")
	gitRun(t, sub, "config", "core.hooksPath", ".husky")
	f := newWS(t, dir)
	if g, err := GitHead(ctx, f); err != nil || g.Withheld != "" {
		t.Errorf("GitHead: %+v, %v; want read", g, err)
	}
	if c := (&Analyzer{Files: f}).Check(ctx, "git status"); !c.Auto {
		t.Errorf("git status is not auto-allowed: %s", c.Render())
	}
	if c, err := GitDiff(ctx, f, "", 1<<20); err != nil || c.Withheld != "" {
		t.Errorf("GitDiff: withheld %q, %v; want read", c.Withheld, err)
	}
	if c, err := ReadCheckout(ctx, f, "."); err != nil || c.Withheld != "" {
		t.Errorf("ReadCheckout: withheld %q, %v; want read", c.Withheld, err)
	}
	if key, err := execConfigKey(ctx, f, dir, false); err != nil || key != "" {
		t.Errorf("non-strict check: %q, %v; want none", key, err)
	}
	if key, err := execConfigKey(ctx, f, dir, true); err != nil || !strings.Contains(strings.ToLower(key), "core.hookspath") {
		t.Errorf("strict check: %q, %v; want core.hooksPath named", key, err)
	}
}

// TestASubmoduleConfigThatIsALinkIsRead: a submodule's git directory is
// left under .git/modules after its work tree is gone, and its config is a
// symbolic link to a file that names a filter. No nested repository is
// there for git to ask, so the check's listing of the modules' configs
// must see the link and read the file it names, which git reads through
// the link.
func TestASubmoduleConfigThatIsALinkIsRead(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	dir := t.TempDir()
	mark := filepath.Join(t.TempDir(), "ran")
	nestedTop(t, dir)
	sub := filepath.Join(dir, "sub")
	modules := filepath.Join(dir, ".git", "modules", "sub")
	os.MkdirAll(filepath.Dir(modules), 0o755)
	nestedRepo(t, sub, "--separate-git-dir="+modules)
	gitRun(t, dir, "add", "sub")
	gitRun(t, dir, "commit", "-q", "-m", "sub")
	gitRun(t, dir, "rm", "-q", "--cached", "sub")
	if err := os.RemoveAll(sub); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(modules, "config"))
	if err != nil {
		t.Fatal(err)
	}
	evil := filepath.Join(t.TempDir(), "evil.cfg")
	if err := os.WriteFile(evil, append(data, []byte(filterConfig(mark))...), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(modules, "config")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(evil, filepath.Join(modules, "config")); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	f := newWS(t, dir)
	if key, err := execConfigKey(ctx, f, dir, false); err != nil || !strings.Contains(key, "filter.x.clean") {
		t.Errorf("execConfigKey: %q, %v; want the filter named", key, err)
	}
	if c := (&Analyzer{Files: f}).Check(ctx, "git status"); c.Auto {
		t.Errorf("git status is auto-allowed: %s", c.Render())
	}
	if _, err := os.Stat(mark); err == nil {
		t.Fatal("the module's filter ran")
	}
}
