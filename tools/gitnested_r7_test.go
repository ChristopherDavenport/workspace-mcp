package tools

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	workspace "github.com/ChristopherDavenport/agentworkspace"
)

// TestAUsersProtocolAllowDoesNotLetALazyFetchRun: the user's own
// configuration allows ext::, which the check trusts, and the repository
// names the promisor remote. Only GIT_ALLOW_PROTOCOL in the auto-allow
// environment stops the fetch.
func TestAUsersProtocolAllowDoesNotLetALazyFetchRun(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	dir := t.TempDir()
	mark := filepath.Join(t.TempDir(), "ran")
	global := filepath.Join(t.TempDir(), "gitconfig")
	os.WriteFile(global, []byte("[protocol \"ext\"]\n\tallow = always\n"), 0o644)
	gitRun(t, dir, "init", "-q", "-b", "main")
	for _, s := range []string{"old\n", "new\n"} {
		os.WriteFile(filepath.Join(dir, "a.txt"), []byte(s), 0o644)
		gitRun(t, dir, "add", "a.txt")
		gitRun(t, dir, "commit", "-q", "-m", "c")
	}
	sha, err := exec.Command("git", "-C", dir, "rev-parse", "HEAD~1:a.txt").Output()
	if err != nil {
		t.Fatal(err)
	}
	h := strings.TrimSpace(string(sha))
	if err := os.Remove(filepath.Join(dir, ".git", "objects", h[:2], h[2:])); err != nil {
		t.Fatal(err)
	}
	gitRun(t, dir, "config", "remote.o.promisor", "true")
	gitRun(t, dir, "config", "remote.o.url", "ext::sh -c touch% "+mark)
	ctx := context.Background()
	f := newWSEnv(t, dir, append(DefaultEnv(nil), "GIT_CONFIG_GLOBAL="+global))
	GitDiffIn(ctx, f, ".", "HEAD~1", 1<<20)
	for _, cmd := range []string{"git diff HEAD~1", "git log -p -1", "git show"} {
		c := (&Analyzer{Files: f}).Check(ctx, cmd)
		if !c.Auto {
			continue
		}
		_, rewrite, err := bashFacts(ctx, &Analyzer{Files: f}, []byte(`{"command":"`+cmd+`"}`), true)
		if err != nil {
			t.Fatal(err)
		}
		call(ctx, Bash(f), string(rewrite))
	}
	if _, err := os.Stat(mark); err == nil {
		t.Fatal("a lazy fetch ran the promisor remote's command")
	}
}

// failing is a workspace whose git rev-parse --absolute-git-dir cannot be run.
type failing struct{ workspace.Workspace }

func (w failing) Exec(ctx context.Context, c workspace.Command) (*workspace.Output, error) {
	if slices.Contains(c.Args, "--absolute-git-dir") {
		return nil, errors.New("the connection dropped")
	}
	return w.Workspace.Exec(ctx, c)
}

// TestTheCheckRefusesWhenGitCannotBeRun: a failure to run git is not git
// saying there is no repository.
func TestTheCheckRefusesWhenGitCannotBeRun(t *testing.T) {
	dir := t.TempDir()
	gitRun(t, dir, "init", "-q")
	l, err := workspace.NewLocal(dir, DefaultEnv(nil))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	f := NewFiles(failing{l})
	if key, err := execConfigKey(context.Background(), f, f.Dir(), false); err == nil {
		t.Errorf("execConfigKey = %q, nil; want an error", key)
	}
}

// TestBadKeyRefusesAConfigDefinedHook: git 2.54's hook.<name>.command runs
// a program for a hook whatever core.hooksPath says, so gitEnv's switch
// does not cover it and the check asks, strict or not.
func TestBadKeyRefusesAConfigDefinedHook(t *testing.T) {
	for _, tc := range []struct {
		k, v string
		bad  bool
	}{
		{"hook.pre-commit.command", "touch /tmp/x", true},
		{"hook.post-index-change.command", "x", true},
		{"HOOK.Linter.COMMAND", "x", true},
		{"hook.pre-commit.event", "pre-commit", false},
	} {
		for _, strict := range []bool{false, true} {
			if got := badKey(tc.k, tc.v, strict) != ""; got != tc.bad {
				t.Errorf("badKey(%s, %s, strict %v) flagged = %v, want %v", tc.k, tc.v, strict, got, tc.bad)
			}
		}
	}
}
