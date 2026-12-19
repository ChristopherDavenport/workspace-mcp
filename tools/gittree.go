package tools

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"path/filepath"
	"sort"
	"strconv"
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

// ErrTreeTooBig is GitTreeName's error for a tree with more files, or bigger files,
// than it hashes: it is not named, never guessed.
var ErrTreeTooBig = errors.New("the tree is too large to name")

// The bounds of a tree's name: how many files, how big one, and how many bytes in
// all are hashed.
const (
	treeMaxFiles     = 20000
	treeMaxFileBytes = 32 << 20
	treeMaxBytes     = 256 << 20
)

// GitTreeName names the state of the git work tree holding dir (a name relative
// to the workspace's root, "." for the root) as a hash of the commit HEAD is on
// and of every file git lists: the tracked files and the untracked files git's
// ignore rules (the tree's .gitignore files, the repository's exclude file and
// core.excludesFile) do not hide. A file's mark is its content's hash, the text of
// a symbolic link (never followed), "gone" for a tracked file that is missing and
// "dir" for a nested repository or a submodule, whose own changes are not seen.
// A mode change alone is not seen, and nor is a file the ignore rules hide.
//
// Nothing runs that a repository could name: git is asked only to list its files
// (ls-files, which refreshes no index and runs no filter) and to say what HEAD is,
// both under the auto-allow environment, and the content is read and hashed here,
// through f's workspace, so a clean filter, a textconv or a hook set after the
// repository's configuration was read is never run. Names are read as NUL separated
// bytes and never pass through a shell. It writes nothing.
//
// A directory outside a work tree is ErrNotRepo, a workspace with no git ErrNoGit, a
// repository whose configuration would run a program ErrTreeWithheld (wrapped with
// why), and a tree over the bounds ErrTreeTooBig.
func GitTreeName(ctx context.Context, f *Files, dir string) (string, error) {
	return gitTreeName(ctx, f, dir, true)
}

// gitTreeName is GitTreeName; withhold false skips the check of the repository's
// configuration, which a test uses to show that nothing it names would run anyway.
func gitTreeName(ctx context.Context, f *Files, dir string, withhold bool) (string, error) {
	rel, err := f.Rel(dir)
	if err != nil {
		return "", err
	}
	fsys := f.Workspace().FS()
	if _, err := fs.Stat(fsys, filepath.ToSlash(rel)); errors.Is(err, fs.ErrNotExist) {
		return "", ErrGone
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	git := func(at string, args ...string) (*workspace.Output, error) {
		full := append([]string{"git", "-c", "core.fsmonitor=false", "-c", "core.hooksPath=/dev/null"}, args...)
		out, err := f.Workspace().Exec(ctx, workspace.Command{Args: full, Dir: at, Env: append(gitEnv(), "CDPATH=", "LC_ALL=C")})
		if err != nil && errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("%w: %v", ErrNoGit, err)
		}
		return out, err
	}
	out, err := git(rel, "rev-parse", "--path-format=absolute", "--show-toplevel")
	if err != nil {
		return "", fmt.Errorf("git rev-parse: %w", err)
	}
	top := strings.TrimRight(string(out.Stdout), "\n")
	if out.ExitCode != 0 || top == "" {
		return "", ErrNotRepo
	}
	topRel, err := f.Rel(filepath.Clean(top))
	if err != nil {
		return "", err
	}
	if withhold {
		key, err := checkoutConfigKey(ctx, f, rel)
		if err != nil {
			return "", err
		}
		if key != "" {
			return "", fmt.Errorf("%w: %s", ErrTreeWithheld, key)
		}
	}
	head := ""
	if out, err := git(topRel, "rev-parse", "-q", "--verify", "HEAD^{commit}"); err == nil && out.ExitCode == 0 {
		head = strings.TrimSpace(string(out.Stdout))
	}
	out, err = git(topRel, "ls-files", "-z", "--cached", "--others", "--exclude-standard", "--deduplicate")
	if err != nil {
		return "", fmt.Errorf("naming the tree: %w", err)
	}
	if out.ExitCode != 0 {
		return "", fmt.Errorf("naming the tree: git ls-files exit status %d: %s", out.ExitCode, strings.TrimSpace(string(out.Stderr)))
	}
	var names []string
	for _, n := range strings.Split(string(out.Stdout), "\x00") {
		if n != "" {
			names = append(names, n)
		}
	}
	if len(names) > treeMaxFiles {
		return "", fmt.Errorf("%w: %d files", ErrTreeTooBig, len(names))
	}
	sort.Strings(names)
	h := sha256.New()
	fmt.Fprintf(h, "head %s\n", head)
	var total int64
	for _, name := range names {
		mark, size, err := fileMark(f, fsys, path.Join(topRel, strings.TrimSuffix(name, "/")), strings.HasSuffix(name, "/"))
		if err != nil {
			return "", fmt.Errorf("naming the tree: %w", err)
		}
		if total += size; total > treeMaxBytes {
			return "", fmt.Errorf("%w: more than %d bytes", ErrTreeTooBig, treeMaxBytes)
		}
		fmt.Fprintf(h, "%s %s\n", mark, strconv.Quote(name))
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// fileMark is what a listed path is, for the name: the hash of a regular file's
// content, the text of a symbolic link, dir for a directory (a nested repository,
// which git lists as a directory or a gitlink) or gone for a path that is no more.
// size is the bytes it read.
func fileMark(f *Files, fsys fs.FS, name string, listedAsDir bool) (mark string, size int64, err error) {
	info, err := fs.Lstat(fsys, name)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "gone", 0, nil
	case err != nil:
		return "", 0, err
	case info.Mode()&fs.ModeSymlink != 0:
		target, err := fs.ReadLink(fsys, name)
		if err != nil {
			return "", 0, err
		}
		return "link " + hex.EncodeToString(sum([]byte(target))), 0, nil
	case info.IsDir() || listedAsDir:
		return "dir", 0, nil
	case !info.Mode().IsRegular():
		return "special", 0, nil
	case info.Size() > treeMaxFileBytes:
		return "", 0, fmt.Errorf("%w: %s is %d bytes", ErrTreeTooBig, strconv.Quote(name), info.Size())
	}
	b, err := f.ReadFile(name, treeMaxFileBytes)
	if err != nil {
		return "", 0, err
	}
	return "file " + hex.EncodeToString(sum(b)), int64(len(b)), nil
}

func sum(b []byte) []byte {
	s := sha256.Sum256(b)
	return s[:]
}
