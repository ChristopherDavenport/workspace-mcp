package tools

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	workspace "github.com/ChristopherDavenport/agentworkspace"
)

// ErrNotRepo is GitTreeName's error for a directory that is not in a git work
// tree: it has no name for its tree.
var ErrNotRepo = errors.New("the directory is not in a git repository")

// ErrTreeWithheld is GitTreeName's error for a repository whose own
// configuration would run a program (a filter, a fsmonitor), so that it is not
// read.
var ErrTreeWithheld = errors.New("the repository's configuration would run a program")

// treeScript prints, run at the repository's top, the commit HEAD is on and one
// line for each path that git status shows (a change, staged or not, or an
// untracked file the ignore rules do not hide): the id of the file's content
// without any filter, "link" and its target's id for a symbolic link, "dir" for a
// directory, "gone" for a deleted file; then the path. Nothing is written: no
// object, no index, no lock.
const treeScript = `printf 'head %s\n' "$(git rev-parse -q --verify 'HEAD^{commit}' 2>/dev/null)"
git --no-optional-locks status --porcelain=v1 -z --untracked-files=all --no-renames --ignore-submodules=dirty | tr '\0' '\n' | while IFS= read -r line; do
	[ -n "$line" ] || continue
	path=${line#???}
	if [ -L "$path" ]; then id="link $(readlink "$path" | git hash-object --stdin)"
	elif [ -f "$path" ]; then id=$(git hash-object --no-filters -- "$path") || exit 1
	elif [ -e "$path" ]; then id=dir
	else id=gone; fi
	printf '%s %s\n' "$id" "$path"
done
`

// GitTreeName names the state of the git work tree holding dir (a name relative
// to the workspace's root, "." for the root) as a hash of the commit HEAD is on
// and of the content of every file git status shows: tracked files that changed
// and untracked files the ignore rules, which the tree's own .gitignore files and
// the repository's exclude file give, do not hide. Two names are equal when the
// repository is at the same commit with the same such files; a mode change that
// git status shows without a content change is not told apart. It is read
// through f's workspace, where the tools act, under the auto-allow environment,
// and writes nothing. A directory outside a work tree is ErrNotRepo, a workspace
// with no git ErrNoGit, and a repository whose configuration would run a program
// ErrTreeWithheld, wrapped with why.
func GitTreeName(ctx context.Context, f *Files, dir string) (string, error) {
	co, err := ReadCheckout(ctx, f, dir)
	if err != nil {
		return "", err
	}
	if !co.Repo {
		return "", ErrNotRepo
	}
	if co.Withheld != "" {
		return "", fmt.Errorf("%w: %s", ErrTreeWithheld, co.Withheld)
	}
	top, err := f.Rel(co.Top)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	out, err := f.Workspace().Exec(ctx, workspace.Command{
		Args: []string{"sh", "-c", treeScript}, Dir: top, Env: append(gitEnv(), "CDPATH=", "LC_ALL=C"),
	})
	if err != nil {
		return "", fmt.Errorf("naming the tree: %w", err)
	}
	if out.ExitCode != 0 {
		return "", fmt.Errorf("naming the tree: exit status %d: %s", out.ExitCode, strings.TrimSpace(string(bytes.TrimSpace(out.Stderr))))
	}
	lines := strings.Split(strings.TrimRight(string(out.Stdout), "\n"), "\n")
	if len(lines) == 0 || !strings.HasPrefix(lines[0], "head ") {
		return "", errors.New("naming the tree: git printed nothing readable")
	}
	rest := lines[1:]
	sort.Strings(rest)
	h := sha256.New()
	fmt.Fprintf(h, "%s\n", lines[0])
	for _, l := range rest {
		fmt.Fprintf(h, "%s\n", l)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
