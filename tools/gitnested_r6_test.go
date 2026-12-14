package tools

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestALazyFetchIsNotRunUnasked: a repository whose remote is a promisor
// with an ext:: URL that runs a planted command. The older commit's blob is
// missing, so git diff, log and show would fetch it from that remote. The
// analyzer must not auto-allow the reads, GitDiffIn against the older commit
// must not run the command, and the marker must not appear. The layout
// with extensions.partialClone is the one a partial clone writes; the one
// without it is a promisor remote alone, which git may still fetch from.
func TestALazyFetchIsNotRunUnasked(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	for _, tc := range []struct {
		name      string
		extension bool
	}{
		{"a partial clone's extension", true},
		{"a promisor remote without the extension", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			mark := filepath.Join(t.TempDir(), "ran")
			gitRun(t, dir, "init", "-q", "-b", "main")
			os.WriteFile(filepath.Join(dir, "a.txt"), []byte("old\n"), 0o644)
			gitRun(t, dir, "add", "a.txt")
			gitRun(t, dir, "commit", "-q", "-m", "one")
			os.WriteFile(filepath.Join(dir, "a.txt"), []byte("new\n"), 0o644)
			gitRun(t, dir, "add", "a.txt")
			gitRun(t, dir, "commit", "-q", "-m", "two")
			// The blob only the older commit has: "old\n".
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
			gitRun(t, dir, "config", "protocol.ext.allow", "user")
			if tc.extension {
				gitRun(t, dir, "config", "core.repositoryformatversion", "1")
				gitRun(t, dir, "config", "extensions.partialClone", "o")
			}
			ctx := context.Background()
			f := newWS(t, dir)
			for _, cmd := range []string{"git diff HEAD~1", "git log -p -1", "git show"} {
				if c := (&Analyzer{Files: f}).Check(ctx, cmd); c.Auto {
					t.Errorf("%s is auto-allowed: %s", cmd, c.Render())
				}
			}
			c, err := GitDiffIn(ctx, f, ".", "HEAD~1", 1<<20)
			t.Logf("GitDiffIn(HEAD~1): withheld %q, size %d, err %v", c.Withheld, c.Size, err)
			if _, err := os.Stat(mark); err == nil {
				t.Fatal("a lazy fetch ran the promisor remote's command")
			}
		})
	}
}

// TestBadKeyRefusesProtocolAllow: a protocol.<name>.allow that lets a
// protocol run (any value but never) is a reason to ask, not only always.
func TestBadKeyRefusesProtocolAllow(t *testing.T) {
	for _, tc := range []struct {
		k, v string
		bad  bool
	}{
		{"protocol.ext.allow", "user", true},
		{"protocol.ext.allow", "always", true},
		{"protocol.file.allow", "user", true},
		{"protocol.allow", "user", true},
		{"protocol.ext.allow", "never", false},
		{"protocol.ext.allow", "NEVER", false},
	} {
		if got := badKey(tc.k, tc.v, false) != ""; got != tc.bad {
			t.Errorf("badKey(%s, %s) flagged = %v, want %v", tc.k, tc.v, got, tc.bad)
		}
	}
}

// TestALinkedWorktreesOwnIncludeIsRead: a linked worktree's configuration
// is the repository's own plus what its includeIf sections bring in for the
// worktree's git directory or branch. A filter brought in that way runs in
// the worktree's status, so ReadCheckout and GitDiffIn of the worktree must
// withhold it, and the marker must not appear. The main repository's own
// config does not see the include.
func TestALinkedWorktreesOwnIncludeIsRead(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	for _, tc := range []struct {
		name, section string
	}{
		{"includeIf on the worktree's git directory", `[includeIf "gitdir:**/worktrees/wt"]`},
		{"includeIf on the worktree's branch", `[includeIf "onbranch:w"]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			mark := filepath.Join(t.TempDir(), "ran")
			gitRun(t, dir, "init", "-q", "-b", "main")
			os.WriteFile(filepath.Join(dir, ".gitignore"), []byte(".worktrees/\n"), 0o644)
			os.WriteFile(filepath.Join(dir, "a.txt"), []byte("a\n"), 0o644)
			gitRun(t, dir, "add", ".gitignore", "a.txt")
			gitRun(t, dir, "commit", "-q", "-m", "one")
			inc := filepath.Join(t.TempDir(), "inc.cfg")
			os.WriteFile(inc, []byte(filterConfig(mark)), 0o644)
			appendFile(t, filepath.Join(dir, ".git", "config"), tc.section+"\n\tpath = "+inc+"\n")
			wt := filepath.Join(dir, ".worktrees", "wt")
			gitRun(t, dir, "worktree", "add", "-q", "-b", "w", wt)
			os.WriteFile(filepath.Join(wt, ".gitattributes"), []byte("* filter=x\n"), 0o644)
			os.WriteFile(filepath.Join(wt, "a.txt"), []byte("b\n"), 0o644)
			ctx := context.Background()
			f := newWS(t, dir)
			if c, err := ReadCheckout(ctx, f, ".worktrees/wt"); err != nil || c.Withheld == "" || c.Revision != "" {
				t.Errorf("ReadCheckout of the worktree: %+v, %v; want withheld", c, err)
			}
			if c, err := GitDiffIn(ctx, f, ".worktrees/wt", "", 1<<20); err != nil || c.Withheld == "" || c.Data != nil {
				t.Errorf("GitDiffIn of the worktree: %+v, %v; want withheld", c, err)
			}
			if c := (&Analyzer{Files: f}).Check(ctx, "cd .worktrees/wt && git status"); c.Auto {
				t.Errorf("git status in the worktree is auto-allowed: %s", c.Render())
			}
			if _, err := os.Stat(mark); err == nil {
				t.Fatal("the linked worktree's own include ran its filter")
			}
		})
	}
}

// TestTheIndexRebuildChecksTheBaseTreesSubmodules: a submodule in HEAD's
// tree that the index lacks (git rm --cached, then ignored). The diff's
// fallback rebuilds the index from the base tree when git add fails, which
// brings the submodule back, and the submodule's own filter then runs. The
// check must look at the base tree's submodules too, and must not run the
// marker. An empty untracked nested repository makes git add fail.
func TestTheIndexRebuildChecksTheBaseTreesSubmodules(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	dir := t.TempDir()
	mark := filepath.Join(t.TempDir(), "ran")
	nestedTop(t, dir)
	submoduleOwnConfig(t, dir, mark)
	gitRun(t, dir, "rm", "-q", "--cached", "sub")
	os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("sub/\n"), 0o644)
	gitRun(t, dir, "init", "-q", "emptyrepo")
	ctx := context.Background()
	f := newWS(t, dir)
	c, err := GitDiffIn(ctx, f, ".", "", 1<<20)
	t.Logf("GitDiffIn: withheld %q, size %d, err %v", c.Withheld, c.Size, err)
	if _, err := GitDiff(ctx, f, "", 1<<20); err != nil {
		t.Logf("GitDiff: %v", err)
	}
	if _, err := os.Stat(mark); err == nil {
		t.Fatal("the base tree's submodule's filter ran")
	}
}
