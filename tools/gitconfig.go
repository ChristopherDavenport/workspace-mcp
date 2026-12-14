package tools

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	workspace "github.com/ChristopherDavenport/agentworkspace"
)

// execKeys match the git configuration keys that name a program git
// will run when a read-only command is: a clean or smudge filter, a
// textconv or external diff, an askpass or editor, a proxy command, an
// upload-pack or receive-pack, a credential helper, a merge driver, a
// pack-objects hook, a pager for one command, a hook defined in config
// (hook.<name>.command, which core.hooksPath does not switch off). The keys the harness switches
// off itself, in gitEnv, are not here: core.fsmonitor, core.pager,
// core.sshCommand, core.hooksPath and the gpg programs.
var execKeys = regexp.MustCompile(`(?i)^(` +
	`filter\..+\.(clean|smudge|process)` +
	`|diff\..+\.(command|textconv)|diff\.external` +
	`|core\.(askpass|editor|gitproxy|attributesfile)` +
	`|remote\..+\.(uploadpack|receivepack|proxy|vcs)` +
	`|credential\.(.+\.)?helper` +
	`|sequence\.editor|merge\..+\.driver|uploadpack\.packobjectshook` +
	`|pager\..+|hook\..+\.command` +
	`)$`)

var boolish = map[string]bool{"true": true, "false": true, "yes": true, "no": true, "on": true, "off": true, "1": true, "0": true, "": true}

// nestedMaxRepos and nestedMaxDepth bound the nested repositories
// execConfigKey walks: more than this many below one repository, or one
// nested deeper than this, withholds the read, since the walk then
// cannot say what git would enter. nestedMaxRepos is a variable so a
// test can lower it: walking 256 repositories takes a slow machine past
// the check's ten seconds, which withholds the read all the same.
var nestedMaxRepos = 256

const nestedMaxDepth = 8

// execConfigKey asks whether a git command run in dir could do more than
// read this workspace's repository, and says what, or returns "" when
// it could not. An error is returned when git could not say, which a
// caller treats as a reason to ask. It looks for:
//
//   - a .git that is a file or a link, which points git at a repository
//     somewhere else;
//   - a git directory or work tree that is not this one: git's own
//     answer (rev-parse, in the auto-allow environment) must be an
//     ancestor of dir and its .git;
//   - configuration the repository itself sets (its own config, a
//     worktree config, anything they include) that names a program, or
//     moves the work tree (core.worktree), makes it bare, sets any
//     extension, or runs a submodule update command;
//   - the same configuration in every nested repository git enters below
//     the work tree: its submodules (the tracked gitlinks, each with the
//     git directory its .git names) and its untracked nested
//     repositories, recursively, with what each one includes. More than
//     nestedMaxRepos of them, or one nested deeper than nestedMaxDepth
//     levels, is a reason too (nestedKey).
//
// strict adds the keys that the auto-allow environment switches off
// (core.fsmonitor, hooksPath, sshCommand, pager and the gpg programs),
// for a line that will not run with it. It applies to the nested
// repositories and submodules' configurations too.
//
// The user's own system and global configuration is trusted: it is
// theirs, and a git-lfs filter there is no hostile repository's.
//
// Everything is asked of the workspace's own machine, through f's
// workspace: git and the shell run there, dir is a path in its
// namespace, and the parents of dir it walks are its parents, so a
// repository in a container is judged by the container's files.
func execConfigKey(ctx context.Context, f *Files, dir string, strict bool) (key string, err error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	rel, ok := f.view().rel(dir)
	if !ok {
		return "", fmt.Errorf("%w: %s", ErrOutside, dir)
	}
	exec := gitExec(ctx, f, rel)
	if why, err := gitDirRedirected(exec, filepath.Clean(dir)); err != nil || why != "" {
		return why, err
	}
	run := func(args ...string) ([]byte, error) {
		out, err := exec(append([]string{"git"}, args...)...)
		switch {
		case err != nil:
			return nil, fmt.Errorf("git %s: %w", args[0], err)
		case out.ExitCode != 0:
			return nil, fmt.Errorf("git %s: exit status %d: %s", args[0], out.ExitCode, strings.TrimSpace(string(out.Stderr)))
		}
		return out.Stdout, nil
	}
	list, err := run("config", "--list", "-z", "--show-origin", "--show-scope")
	if err != nil {
		return "", err
	}
	// With -z, each entry is scope NUL origin NUL key NL value NUL.
	fields := bytes.Split(list, []byte{0})
	for i := 0; i+2 < len(fields); i += 3 {
		scope, origin, kv := string(fields[i]), string(fields[i+1]), string(fields[i+2])
		if scope == "system" || scope == "global" || scope == "command" {
			continue
		}
		k, v, _ := strings.Cut(kv, "\n")
		if why := badKey(k, v, strict); why != "" {
			return fmt.Sprintf("%s (set in %s)", why, strings.TrimPrefix(origin, "file:")), nil
		}
	}
	// Where git thinks the repository is must be where the workspace is.
	out, err := exec("git", "rev-parse", "--absolute-git-dir", "--show-toplevel")
	if err != nil {
		// git could not be run, which is not git saying there is no repository.
		return "", fmt.Errorf("git rev-parse: %w", err)
	}
	if out.ExitCode == 0 {
		out := out.Stdout
		lines := strings.Split(strings.TrimSpace(string(out)), "\n")
		if len(lines) != 2 {
			return "git's work tree and directory could not be read", nil
		}
		if len(lines) == 2 {
			if why := repoElsewhere(exec, dir, lines[0], lines[1]); why != "" {
				return why, nil
			}
		}
		// A submodule's config is read when git descends into it.
		if len(lines) >= 1 {
			if why := submoduleConfigs(exec, lines[0], strict); why != "" {
				return why, nil
			}
		}
		// The other nested repositories below the work tree: submodules
		// whose git directory is not under the repository's, and
		// untracked nested repositories git adds.
		if len(lines) == 2 {
			if why := nestedKey(exec, lines[1], strict); why != "" {
				return why, nil
			}
		}
	}
	return "", nil
}

// badKey says why a repository-scope config entry stops an unasked git
// command, or returns "".
func badKey(k, v string, strict bool) string {
	lk := strings.ToLower(k)
	if strict && (strictKeys.MatchString(k) && !boolish[strings.ToLower(v)] || strings.HasPrefix(lk, "core.hookspath") || strings.HasPrefix(lk, "core.sshcommand") || strings.HasPrefix(lk, "core.pager")) {
		return k
	}
	switch {
	case execKeys.MatchString(k) && !(strings.HasPrefix(lk, "pager.") && boolish[strings.ToLower(v)]):
		return k
	case protocolAllow.MatchString(k) && !strings.EqualFold(v, "never"):
		return k + "=" + v
	case lk == "core.worktree":
		return k + " moves the work tree"
	case lk == "core.bare" && strings.EqualFold(v, "true"):
		return k + "=true"
	case strings.HasPrefix(lk, "extensions."):
		return k + " changes how git reads the repository"
	case submoduleUpdate.MatchString(k) && strings.HasPrefix(v, "!"):
		return k + " runs a command"
	}
	return ""
}

// strictKeys are the keys the auto-allow environment switches off, which
// matter when a line runs without it: core.fsmonitor (unless it is only
// on or off) and the gpg programs.
var strictKeys = regexp.MustCompile(`(?i)^(core\.fsmonitor|gpg\.program|gpg\..+\.program)$`)

var (
	protocolAllow   = regexp.MustCompile(`(?i)^protocol\..*allow$`)
	submoduleUpdate = regexp.MustCompile(`(?i)^submodule\..+\.update$`)
)

// execFn runs a command in the workspace, at the directory being
// checked.
type execFn func(args ...string) (*workspace.Output, error)

// gitExec runs a command in the workspace at rel, in the environment the
// reads of a repository's configuration run in: gitEnv and the C locale.
func gitExec(ctx context.Context, f *Files, rel string) execFn {
	return func(args ...string) (*workspace.Output, error) {
		return f.Workspace().Exec(ctx, workspace.Command{Args: args, Dir: rel, Env: append(gitEnv(), "CDPATH=", "LC_ALL=C")})
	}
}

// gitDirScript walks from $1 upward to the first .git and says whether
// it is a link or a file (a gitfile naming another directory), with the
// directory it is in. A .git directory, or none, prints nothing.
const gitDirScript = `d=$1
while :; do
	if [ -L "$d/.git" ]; then printf 'link\n%s' "$d"; exit 0; fi
	if [ -e "$d/.git" ]; then
		[ -d "$d/.git" ] && exit 0
		printf 'file\n%s' "$d"; exit 0
	fi
	p=$(dirname -- "$d")
	[ "$p" = "$d" ] && exit 0
	d=$p
done`

// gitDirRedirected looks for the .git git would find from dir upward
// and says if it is a file (a gitfile naming another directory) or a
// link. An error is a walk that could not run, which a caller treats
// as a reason to ask.
func gitDirRedirected(exec execFn, dir string) (string, error) {
	out, err := exec("sh", "-c", gitDirScript, "sh", dir)
	if err != nil {
		return "", fmt.Errorf("looking for .git: %w", err)
	}
	if out.ExitCode != 0 {
		return "", fmt.Errorf("looking for .git: exit status %d: %s", out.ExitCode, strings.TrimSpace(string(out.Stderr)))
	}
	kind, d, _ := strings.Cut(string(out.Stdout), "\n")
	switch kind {
	case "link":
		return ".git in " + d + " is a symbolic link", nil
	case "file":
		return ".git in " + d + " is a file that points git at another directory", nil
	}
	return "", nil
}

// realScript prints each argument with its links resolved, or as it
// is when it cannot be.
const realScript = `for p; do
	if r=$(cd -- "$p" 2>/dev/null && pwd -P); then printf '%s\n' "$r"; else printf '%s\n' "$p"; fi
done`

// repoElsewhere compares what git says with the workspace: the work
// tree must contain dir, and the git directory must be that work
// tree's .git. The paths are resolved where git runs.
func repoElsewhere(exec execFn, dir, gitDir, top string) string {
	reals := []string{filepath.Clean(dir), filepath.Clean(gitDir), filepath.Clean(top)}
	if out, err := exec("sh", "-c", realScript, "sh", dir, gitDir, top); err == nil && out.ExitCode == 0 {
		if lines := strings.Split(strings.TrimSuffix(string(out.Stdout), "\n"), "\n"); len(lines) == 3 {
			for i, l := range lines {
				reals[i] = filepath.Clean(l)
			}
		}
	}
	d, g, t := reals[0], reals[1], reals[2]
	if rel, err := filepath.Rel(t, d); err != nil || !local(rel) {
		return "git's work tree " + top + " does not contain the workspace"
	}
	if g != filepath.Join(t, ".git") {
		return "git's directory " + gitDir + " is not " + filepath.Join(top, ".git")
	}
	return ""
}

// modulesMaxConfigs is how many submodules' configurations the check
// reads under a git directory. More than this withholds the read.
const modulesMaxConfigs = 200

// modulesScript lists the regular files and the symbolic links called
// config under $1/modules, in byte order. A link is listed, not followed
// by the script: git reads a config through a link as it reads the file
// the link names, so configOf reads it too. It lists one more than
// modulesMaxConfigs, so that a longer list is seen as one and withheld,
// not cut short.
const modulesScript = `[ -d "$1/modules" ] || exit 0
find "$1/modules" \( -type f -o -type l \) -name config 2>/dev/null | sort | head -n 201`

// submoduleConfigs reads the config of every submodule under the git
// directory's modules/ and returns the first thing in one that runs a
// program, as configWhy reads it under the caller's strict. They are the
// repository's own, and hostile ones are possible: a submodule's config is
// as writable as the repository's. More than modulesMaxConfigs of them is
// a reason too.
func submoduleConfigs(exec execFn, gitDir string, strict bool) string {
	out, err := exec("sh", "-c", modulesScript, "sh", gitDir)
	if err != nil || out.ExitCode != 0 {
		return "the submodules' configs under " + gitDir + " could not be listed"
	}
	var configs []string
	for _, l := range strings.Split(string(out.Stdout), "\n") {
		if l != "" {
			configs = append(configs, l)
		}
	}
	if len(configs) > modulesMaxConfigs {
		return fmt.Sprintf("there are more than %d submodules' configs under %s, past what the check reads", modulesMaxConfigs, gitDir)
	}
	for _, f := range configs {
		cfg, err := configOf(exec, filepath.Dir(f), f)
		if err != nil {
			return "a submodule's config " + f + " could not be read: " + err.Error()
		}
		if why := configWhy(cfg, strict); why != "" {
			return fmt.Sprintf("%s (set in %s)", why, f)
		}
	}
	return ""
}

// configOf reads the config file cfg of the git directory gitDir, with
// the files it includes. git runs with gitDir as its git directory, so an
// includeIf on the repository's location matches as it would for git
// reading that repository.
func configOf(exec execFn, gitDir, cfg string) ([]byte, error) {
	out, err := exec("git", "--git-dir", gitDir, "config", "--file", cfg, "--includes", "--list", "-z")
	if err != nil {
		return nil, err
	}
	if out.ExitCode != 0 {
		return nil, fmt.Errorf("exit status %d: %s", out.ExitCode, strings.TrimSpace(string(out.Stderr)))
	}
	return out.Stdout, nil
}

// configWhy says what in a nested repository's configuration (cfg, the
// output of configOf) names a program or moves the work tree, as badKey
// reads it under the caller's strict, or returns "". core.bare and
// core.worktree are left out: git sets both in a submodule's
// configuration, which keeps its work tree elsewhere.
func configWhy(cfg []byte, strict bool) string {
	for _, kv := range bytes.Split(cfg, []byte{0}) {
		k, v, _ := strings.Cut(string(kv), "\n")
		lk := strings.ToLower(k)
		if strings.HasPrefix(lk, "core.bare") || lk == "core.worktree" {
			continue
		}
		if why := badKey(k, v, strict); why != "" {
			return why
		}
	}
	return ""
}

// nestedDirs lists the directories below the work tree dir that git
// enters as nested repositories: the gitlinks of its index (submodules),
// and the untracked entries ls-files shows with a trailing slash, which
// are the nested repositories. It does not pass --directory, which
// would show an untracked directory whole and hide a nested repository
// inside it, and git add -A enters that one.
func nestedDirs(exec execFn, dir string) ([]string, string) {
	index, err := exec(append(append([]string{}, gitClean...), "git", "-C", dir, "ls-files", "-s", "-z")...)
	if err != nil || index.ExitCode != 0 {
		return nil, "the submodules of " + dir + " could not be listed"
	}
	var out []string
	for _, e := range bytes.Split(index.Stdout, []byte{0}) {
		meta, path, ok := strings.Cut(string(e), "\t")
		if ok && strings.HasPrefix(meta, "160000 ") {
			out = append(out, filepath.Join(dir, path))
		}
	}
	untracked, err := exec(append(append([]string{}, gitClean...), "git", "-C", dir, "ls-files", "-o", "--exclude-standard", "-z")...)
	if err != nil || untracked.ExitCode != 0 {
		return nil, "the untracked nested repositories of " + dir + " could not be listed"
	}
	for _, e := range bytes.Split(untracked.Stdout, []byte{0}) {
		if s := string(e); strings.HasSuffix(s, "/") {
			out = append(out, filepath.Join(dir, s))
		}
	}
	return out, ""
}

// nestedKey walks the nested repositories below the work tree top (in
// the workspace's namespace), breadth first: each one git enters, and
// the ones below it in turn. It returns why one of their configurations
// (with what each includes, read as submoduleConfigs reads a submodule's,
// under the caller's strict) names a program or the walk passes its
// bounds, or "" when none does.
func nestedKey(exec execFn, top string, strict bool) string {
	type nest struct {
		dir   string
		depth int
	}
	queue := []nest{{top, 0}}
	found := 0
	for len(queue) > 0 {
		n := queue[0]
		queue = queue[1:]
		kids, why := nestedDirs(exec, n.dir)
		if why != "" {
			return why
		}
		found += len(kids)
		if found > nestedMaxRepos {
			return fmt.Sprintf("there are more than %d nested repositories, past what the check reads", nestedMaxRepos)
		}
		for _, k := range kids {
			if n.depth+1 > nestedMaxDepth {
				return fmt.Sprintf("the nested repository %s is deeper than %d levels, past what the check reads", k, nestedMaxDepth)
			}
			why, isRepo := nestedRepoWhy(exec, k, strict)
			if why != "" {
				return why
			}
			if isRepo {
				queue = append(queue, nest{k, n.depth + 1})
			}
		}
	}
	return ""
}

// gitClean is the command prefix that clears the variables which name a
// git directory, work tree or index from the environment of a git run
// the check makes, so that git reads the directory the check names.
var gitClean = []string{"env", "-u", "GIT_DIR", "-u", "GIT_WORK_TREE", "-u", "GIT_COMMON_DIR", "-u", "GIT_INDEX_FILE"}

// nestedRepoWhy asks git itself about the repository it finds at k, so
// that the check reads what git reads: the gitfile, commondir, includes
// and the work tree. Its configuration is read under the caller's strict.
// isRepo is false for a directory with no .git.
func nestedRepoWhy(exec execFn, k string, strict bool) (string, bool) {
	git := func(args ...string) (string, bool) {
		out, err := exec(append(append(append([]string{}, gitClean...), "git", "-C", k), args...)...)
		if err != nil || out.ExitCode != 0 {
			return "", false
		}
		return string(out.Stdout), true
	}
	at, err := exec("sh", "-c", `[ -e "$1/.git" ] || [ -L "$1/.git" ] || exit 3; cd -P -- "$1" && pwd -P`, "sh", k)
	if err != nil {
		return "a nested repository could not be read", false
	}
	if at.ExitCode == 3 {
		return "", false
	}
	top, ok := git("rev-parse", "--show-toplevel")
	if at.ExitCode != 0 || !ok || top != string(at.Stdout) {
		return "the nested repository " + k + " could not be read or works in another directory", false
	}
	list, ok := git("config", "--list", "-z", "--show-origin", "--show-scope")
	if !ok {
		return "the config of the nested repository " + k + " could not be read", false
	}
	fields := strings.Split(list, "\x00")
	for i := 0; i+2 < len(fields); i += 3 {
		if sc := fields[i]; sc == "system" || sc == "global" || sc == "command" {
			continue
		}
		if why := configWhy([]byte(fields[i+2]), strict); why != "" {
			return why + " (set in " + fields[i+1] + ")", false
		}
	}
	return "", true
}
