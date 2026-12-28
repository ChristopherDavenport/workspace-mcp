package tools

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	workspace "github.com/ChristopherDavenport/agentworkspace"
)

// ErrNotRepo is GitTreeName's error for a directory that is not in a git work
// tree: it has no name for its tree.
var ErrNotRepo = errors.New("the directory is not in a git repository")

// ErrTreeWithheld is GitTreeName's error for a repository whose own
// configuration would run a program (a filter, a fsmonitor), or whose work tree
// (core.worktree) is not the directory that holds its .git, so that it is not
// read. The wrapped text says which.
var ErrTreeWithheld = errors.New("the repository's configuration would run a program or move its work tree")

// ErrTreeTooBig is GitTreeName's error for a tree with more files, or bigger files,
// than it hashes: it is not named, never guessed.
var ErrTreeTooBig = errors.New("the tree is too large to name")

// ErrTreeIgnored is GitTreeName's error for a directory its repository's ignore rules
// hide: what changes in it need not change the tree's name.
var ErrTreeIgnored = errors.New("the repository ignores the directory")

// The bounds of a tree's name: how many files, how big one, and how many bytes in
// all are hashed.
const (
	treeMaxFiles     = 20000
	treeMaxFileBytes = 32 << 20
	treeMaxBytes     = 256 << 20
)

// The cache of content hashes. A tracked tree of thousands of files is read again
// at every check_status, so a file's hash is kept by (workspace, path, size,
// modification time, inode), and used while all of them are as they were. Git's
// racy rule holds: a file modified within racyWindow of the moment its hash was
// taken is not kept, since an edit that keeps the size and falls in the same
// timestamp tick could not be told. A symbolic link is never kept (its text is
// read each time), and the cache holds at most maxHashCache entries: past them it
// is dropped whole.
const (
	racyWindow   = 2 * time.Second
	maxHashCache = 50000
)

type hashKey struct {
	ws    string // the workspace's kind and root
	name  string
	size  int64
	mtime int64
	ino   uint64 // 0 where the workspace's Stat gives none
}

var hashCache = struct {
	sync.Mutex
	m map[hashKey]string
}{m: map[hashKey]string{}}

func cachedMark(k hashKey) (string, bool) {
	hashCache.Lock()
	defer hashCache.Unlock()
	v, ok := hashCache.m[k]
	return v, ok
}

func keepMark(k hashKey, mark string, mtime time.Time) {
	if time.Since(mtime) < racyWindow {
		return
	}
	hashCache.Lock()
	defer hashCache.Unlock()
	if len(hashCache.m) >= maxHashCache {
		hashCache.m = map[hashKey]string{}
	}
	hashCache.m[k] = mark
}

// holderScript prints the nearest directory, from the current one up, that has a
// .git, with its links resolved.
const holderScript = `d=$(pwd -P) || exit 1
while [ ! -e "$d/.git" ] && [ ! -L "$d/.git" ]; do
	p=$(dirname -- "$d")
	[ "$p" = "$d" ] && exit 1
	d=$p
done
printf '%s\n' "$d"`

// workTree is what git says of the directory rel: the top of its work tree,
// absolute, the directory's name below it ("" at the top) and the git directory.
// core.worktree can put the work tree elsewhere than the directory that holds
// the .git git goes by, whose tree would not be this directory's: that is
// ErrTreeWithheld.
func workTree(ctx context.Context, f *Files, rel string) (top, prefix, gitDir string, err error) {
	out, err := treeGit(ctx, f)(rel, "rev-parse", "--show-prefix", "--path-format=absolute", "--show-toplevel", "--absolute-git-dir")
	if err != nil {
		return "", "", "", fmt.Errorf("git rev-parse: %w", err)
	}
	lines := strings.Split(string(out.Stdout), "\n")
	if out.ExitCode != 0 || len(lines) != 4 || lines[1] == "" {
		return "", "", "", ErrNotRepo
	}
	holder, err := gitExec(ctx, f, rel)("sh", "-c", holderScript)
	if err != nil {
		return "", "", "", fmt.Errorf("looking for .git: %w", err)
	}
	if holder.ExitCode != 0 || string(holder.Stdout) != lines[1]+"\n" {
		return "", "", "", fmt.Errorf("%w: its work tree is not the directory that holds its .git", ErrTreeWithheld)
	}
	return filepath.Clean(lines[1]), lines[0], lines[2], nil
}

// moduleGitDir matches the name of a submodule's git directory.
var moduleGitDir = regexp.MustCompile(`(^|/)\.git/(worktrees/[^/]+/)?modules/`)

// treeConfigKey is checkoutConfigKey for a tree's name, at the work tree's top,
// which also names a repository that sets core.worktree to its own directory, as
// git does in a submodule's: a submodule, whose .git is a file naming a git directory under a
// .git/modules in the workspace, or a .git directory. workTree has found that the
// work tree, top, is the directory that holds the .git, so the checks of a nested
// repository, which leave core.worktree out, are made in their place.
func treeConfigKey(ctx context.Context, f *Files, top, gitDir string) (string, error) {
	key, err := checkoutConfigKey(ctx, f, top)
	if err != nil || key == "" {
		return key, err
	}
	info, err := fs.Lstat(f.Workspace().FS(), path.Join(filepath.ToSlash(top), ".git"))
	switch {
	case err != nil:
		return key, nil
	case info.Mode().IsRegular():
		if at, err := f.Rel(gitDir); err != nil || !moduleGitDir.MatchString(filepath.ToSlash(at)) {
			return key, nil
		}
	case !info.IsDir():
		return key, nil
	}
	exec, at := gitExec(ctx, f, top), filepath.Join(f.Dir(), top)
	if why, isRepo := nestedRepoWhy(exec, at, false); why != "" || !isRepo {
		return cmp.Or(why, key), nil
	}
	return cmp.Or(submoduleConfigs(exec, gitDir, false), nestedKey(exec, at, false)), nil
}

// treeGit runs git at a directory of the workspace for a tree's name, in the
// auto-allow environment with the programs a repository could name switched off.
func treeGit(ctx context.Context, f *Files) func(at string, args ...string) (*workspace.Output, error) {
	return func(at string, args ...string) (*workspace.Output, error) {
		full := append([]string{"git", "-c", "core.fsmonitor=false", "-c", "core.hooksPath=/dev/null"}, args...)
		out, err := f.Workspace().Exec(ctx, workspace.Command{Args: full, Dir: at, Env: append(gitEnv(), "CDPATH=", "LC_ALL=C")})
		if err != nil && errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("%w: %v", ErrNoGit, err)
		}
		return out, err
	}
}

// GitTreeName is the top of the git work tree holding dir (a name relative to the
// workspace's root, "." for the root), relative to that root with slashes, and the
// name of the tree's state: a hash of the commit HEAD is on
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
// A directory outside a work tree is ErrNotRepo, a workspace with no git ErrNoGit,
// one below the top that the repository ignores ErrTreeIgnored, a repository that
// is not read ErrTreeWithheld (wrapped with why), and a tree over the bounds
// ErrTreeTooBig. A submodule is named by its own repository. A top above the
// workspace's root is outside it, and nothing there is read further; one behind a
// link the workspace follows has the name it has there.
func GitTreeName(ctx context.Context, f *Files, dir string) (top, name string, err error) {
	return gitTreeName(ctx, f, dir, true, true)
}

// GitTop is GitTreeName without the name, reading none of the tree's files: the
// top of the work tree holding dir, when its repository is one GitTreeName reads
// and does not ignore dir.
func GitTop(ctx context.Context, f *Files, dir string) (string, error) {
	top, _, err := gitTreeName(ctx, f, dir, true, false)
	return top, err
}

// gitTreeName is GitTreeName; withhold false skips the check of the repository's
// configuration, which a test uses to show that nothing it names would run anyway,
// and hash false reads no file and gives no name.
func gitTreeName(ctx context.Context, f *Files, dir string, withhold, hash bool) (top, name string, err error) {
	rel, err := f.Rel(dir)
	if err != nil {
		return "", "", err
	}
	if _, err := fs.Stat(f.Workspace().FS(), filepath.ToSlash(rel)); errors.Is(err, fs.ErrNotExist) {
		return "", "", ErrGone
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	at, prefix, gitDir, err := workTree(ctx, f, rel)
	if err != nil {
		return "", "", err
	}
	topRel, err := f.topName(rel, at, prefix)
	if err != nil {
		return "", "", err
	}
	if withhold {
		key, err := treeConfigKey(ctx, f, topRel, gitDir)
		if err != nil {
			return "", "", err
		}
		if key != "" {
			return "", "", fmt.Errorf("%w: %s", ErrTreeWithheld, key)
		}
	}
	git := treeGit(ctx, f)
	if prefix != "" {
		// --no-index: a tracked file in an ignored directory does not make a new
		// one there seen.
		out, err := git(topRel, "check-ignore", "-q", "--no-index", "--", "./"+strings.TrimSuffix(prefix, "/"))
		switch {
		case err != nil:
			return "", "", fmt.Errorf("git check-ignore: %w", err)
		case out.ExitCode == 0:
			return "", "", ErrTreeIgnored
		case out.ExitCode != 1:
			return "", "", fmt.Errorf("git check-ignore: exit status %d: %s", out.ExitCode, strings.TrimSpace(string(out.Stderr)))
		}
	}
	if !hash {
		return filepath.ToSlash(topRel), "", nil
	}
	fsys := f.Workspace().FS()
	d := f.Workspace().Descriptor()
	wsName := d.Kind + "\x00" + d.Root
	head := ""
	if out, err := git(topRel, "rev-parse", "-q", "--verify", "HEAD^{commit}"); err == nil && out.ExitCode == 0 {
		head = strings.TrimSpace(string(out.Stdout))
	}
	out, err := git(topRel, "ls-files", "-z", "--cached", "--others", "--exclude-standard", "--deduplicate")
	if err != nil {
		return "", "", fmt.Errorf("naming the tree: %w", err)
	}
	if out.ExitCode != 0 {
		return "", "", fmt.Errorf("naming the tree: git ls-files exit status %d: %s", out.ExitCode, strings.TrimSpace(string(out.Stderr)))
	}
	var names []string
	for _, n := range strings.Split(string(out.Stdout), "\x00") {
		if n != "" {
			names = append(names, n)
		}
	}
	if len(names) > treeMaxFiles {
		return "", "", fmt.Errorf("%w: %d files", ErrTreeTooBig, len(names))
	}
	sort.Strings(names)
	h := sha256.New()
	fmt.Fprintf(h, "head %s\n", head)
	var total int64
	for _, name := range names {
		mark, size, err := fileMark(f, fsys, wsName, path.Join(topRel, strings.TrimSuffix(name, "/")), strings.HasSuffix(name, "/"))
		if err != nil {
			return "", "", fmt.Errorf("naming the tree: %w", err)
		}
		if total += size; total > treeMaxBytes {
			return "", "", fmt.Errorf("%w: more than %d bytes", ErrTreeTooBig, treeMaxBytes)
		}
		fmt.Fprintf(h, "%s %s\n", mark, strconv.Quote(name))
	}
	return filepath.ToSlash(topRel), hex.EncodeToString(h.Sum(nil)), nil
}

// fileMark is what a listed path is, for the name: the hash of a regular file's
// content, the text of a symbolic link, dir for a directory (a nested repository,
// which git lists as a directory or a gitlink) or gone for a path that is no more.
// size is the bytes it read.
func fileMark(f *Files, fsys fs.FS, wsName, name string, listedAsDir bool) (mark string, size int64, err error) {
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
	key := hashKey{ws: wsName, name: name, size: info.Size(), mtime: info.ModTime().UnixNano()}
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		key.ino = uint64(st.Ino)
	}
	if mark, ok := cachedMark(key); ok {
		return mark, info.Size(), nil
	}
	b, err := f.ReadFile(name, treeMaxFileBytes)
	if err != nil {
		return "", 0, err
	}
	mark = "file " + hex.EncodeToString(sum(b))
	keepMark(key, mark, info.ModTime())
	return mark, int64(len(b)), nil
}

func sum(b []byte) []byte {
	s := sha256.Sum256(b)
	return s[:]
}
