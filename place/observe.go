package place

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	workspace "github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/ecosystem"
)

// probeTimeout bounds one version command, and observeTimeout all of them
// together. They are variables for the tests.
var (
	probeTimeout   = 5 * time.Second
	observeTimeout = 15 * time.Second
)

// probeScript is what the probe's shell runs: it starts in /, where no project
// file pins a toolchain, and execs the command's argv.
const probeScript = `cd / && exec "$@"`

// homeMark is the placeholder an offline variable's value may start with, for
// the place's home directory.
const homeMark = "{home}"

// probeOwned are the variables a probe sets itself, whatever an ecosystem's
// offline variables name: PATH, the loader's library paths and its preloads.
var probeOwned = []string{"PATH", "DYLD_LIBRARY_PATH", "DYLD_INSERT_LIBRARIES", "LD_LIBRARY_PATH", "LD_PRELOAD"}

// Declared is the ecosystems among eco that the project under root is, as
// declared members of a place statement: each named, with the detect file that
// named it when eco's entry is a shipped one (its Detected). It is read-only: it
// asks the root only whether a detect name is a regular file there (Recognise),
// and opens no file. A nil root gives none.
func Declared(root *os.Root, eco []ecosystem.Ecosystem) []workspace.Ecosystem {
	if root == nil {
		return nil
	}
	shipped, err := ecosystem.Shipped()
	if err != nil {
		shipped = nil
	}
	var out []workspace.Ecosystem
	for _, e := range eco {
		if !e.Recognise(root) {
			continue
		}
		out = append(out, workspace.Ecosystem{
			Name:     e.Name(),
			Source:   workspace.SourceDeclared,
			Detected: detectedBy(root, shipped[e.Name()]),
		})
	}
	return out
}

// detectedBy is the first of c's detect names that is a regular file at the
// root, or "" when none is (or c is not known).
func detectedBy(root *os.Root, c ecosystem.Config) string {
	for _, d := range c.Detect {
		if fi, err := root.Lstat(d); err == nil && fi.Mode().IsRegular() {
			return d
		}
	}
	return ""
}

// Observe is the toolchain each of eco's ecosystems that has a version command
// finds on the place's path, as observed toolchains of a place statement. Each
// command runs through ws.Exec, never on this process, as
//
//	/bin/sh -c 'cd / && exec "$@"' sh <argv...>
//
// The shell is named by its absolute path, so no PATH lookup finds a shell the
// workspace holds, and the probe starts in /, where none of a project's own pins
// (a go.mod toolchain line, rust-toolchain.toml, .nvmrc, corepack) is, so they
// cannot make the probe download or run project code. The probe's PATH is the
// workspace's own PATH with each entry dropped that is relative, that lies inside
// the workspace root as its path reads or as its symbolic links resolve, or that
// holds one of the probed programs (the program of each version command, with
// env, node and sh) as a symbolic link which resolves inside the root. The
// probe's LD_LIBRARY_PATH and DYLD_LIBRARY_PATH are the workspace's own with each
// entry dropped that is empty, relative or inside the root, and the probe clears
// LD_PRELOAD and DYLD_INSERT_LIBRARIES. The links are resolved on this machine,
// so this filter holds for a local workspace only: a remote or container
// workspace's links are not resolved here, and its entries are checked as
// written. The probe also gets each ecosystem's offline variables, with {home}
// expanded to the workspace's HOME when it has one. Each command has five
// seconds, and all of them fifteen. A workspace with no environment, no PATH or
// no root gives no observation at all. A command that fails, exits non-zero,
// times out or is missing leaves its toolchain out, with no error.
//
// A toolchain is named for its program, the base name of the command's first
// word, so "/usr/bin/node" is node. Its version is the first line of the
// command's standard output, made one line and capped as Render caps text, with
// each leading copy of the program's name and the space after it taken off (see
// versionOf).
func Observe(ctx context.Context, ws workspace.Workspace, eco []ecosystem.Ecosystem) []workspace.Toolchain {
	ctx, cancel := context.WithTimeout(ctx, observeTimeout)
	defer cancel()
	env := ws.Env()
	path := probePath(ws.Root(), env, probePrograms(eco))
	if path == "" {
		return nil
	}
	home := homeOf(env)
	var out []workspace.Toolchain
	for _, e := range eco {
		argv := e.Toolchain().Version
		if len(argv) == 0 || argv[0] == "" {
			continue
		}
		name := clean(filepath.Base(argv[0]))
		if name == "" {
			continue
		}
		if ctx.Err() != nil {
			break
		}
		line, ok := version(ctx, ws, argv, probeEnv(e.Offline(), home, env, ws.Root(), path))
		if !ok {
			continue
		}
		out = append(out, workspace.Toolchain{Source: workspace.SourceObserved, Name: name, Version: versionOf(name, line)})
	}
	return out
}

// probePrograms are the programs a probe runs by name, which PATH finds: the
// first word of each version command that has no separator in it (exec looks
// such a word up on PATH), and env, node and sh, which the probe's shell and the
// version commands run that way.
func probePrograms(eco []ecosystem.Ecosystem) []string {
	names := []string{"env", "node", "sh"}
	for _, e := range eco {
		argv := e.Toolchain().Version
		if len(argv) > 0 && argv[0] != "" && !strings.ContainsRune(argv[0], filepath.Separator) {
			names = append(names, argv[0])
		}
	}
	return names
}

// versionOf is the version a program's first output line names, given the
// program's name: each leading "name " is taken off, so "uv uv 0.11.32" and
// "npm 10.9.0" name the versions "0.11.32" and "10.9.0", and "cargo rustc
// 1.95.0" names "rustc 1.95.0". line is cleaned, so its words are single-spaced.
func versionOf(name, line string) string {
	v := line
	for strings.HasPrefix(v, name+" ") {
		v = strings.TrimPrefix(v, name+" ")
	}
	return v
}

// version runs argv in ws with the environment env, as Observe describes, and
// returns the version it prints, false when the command gave none.
func version(ctx context.Context, ws workspace.Workspace, argv, env []string) (string, bool) {
	cctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	args := append([]string{"/bin/sh", "-c", probeScript, "sh"}, argv...)
	o, err := ws.Exec(cctx, workspace.Command{Args: args, Env: env, Timeout: probeTimeout})
	if err != nil || o == nil || o.ExitCode != 0 || o.TimedOut || o.Interrupted {
		return "", false
	}
	first, _, _ := strings.Cut(string(o.Stdout), "\n")
	v := clean(first)
	return v, v != ""
}

// probePath is the PATH a probe runs with: the last PATH in env, with each entry
// dropped that is relative, that is inside root (see inside), or that holds one
// of programs as a symbolic link which resolves inside root, in order. It is ""
// when env has no PATH, when root is "" (nothing can then be told apart as
// inside), or when no entry is left.
func probePath(root string, env []string, programs []string) string {
	if root == "" {
		return ""
	}
	p, ok := envValue(env, "PATH")
	if !ok {
		return ""
	}
	var keep []string
	for _, dir := range filepath.SplitList(p) {
		if !filepath.IsAbs(dir) || inside(dir, root) || linksInto(dir, root, programs) {
			continue
		}
		keep = append(keep, dir)
	}
	return strings.Join(keep, string(filepath.ListSeparator))
}

// linksInto reports whether one of programs, in dir, is a symbolic link that
// resolves to a path inside root. A program that is not a link, or that does not
// resolve, is not one: a regular file in dir lies outside root as its path reads,
// and inside already judges dir itself.
func linksInto(dir, root string, programs []string) bool {
	for _, name := range programs {
		r, err := filepath.EvalSymlinks(filepath.Join(dir, name))
		if err == nil && inside(r, root) {
			return true
		}
	}
	return false
}

// inside reports whether dir is root or lies under it, read as its path reads
// and, where both resolve, as its symbolic links resolve: a link out of the
// workspace is not inside it, and a link into it is.
func inside(dir, root string) bool {
	if under(filepath.Clean(dir), filepath.Clean(root)) {
		return true
	}
	d, errD := filepath.EvalSymlinks(dir)
	r, errR := filepath.EvalSymlinks(root)
	return errD == nil && errR == nil && under(d, r)
}

// under reports whether the clean path p is root or lies below it. Both are clean
// and absolute.
func under(p, root string) bool {
	if p == root {
		return true
	}
	return strings.HasPrefix(p, strings.TrimSuffix(root, string(filepath.Separator))+string(filepath.Separator))
}

// libraryPath is the loader's library path name in env with each entry dropped
// that is empty, relative or inside root (see inside), as probePath drops PATH's
// entries. It is "" when root is "" or no entry is left.
func libraryPath(root string, env []string, name string) string {
	if root == "" {
		return ""
	}
	v, _ := envValue(env, name)
	var keep []string
	// glibc splits the loader's path on ';' as well as ':'.
	for _, dir := range strings.FieldsFunc(v, func(r rune) bool { return r == ':' || r == ';' }) {
		if dir == "" || !filepath.IsAbs(dir) || inside(dir, root) {
			continue
		}
		keep = append(keep, dir)
	}
	return strings.Join(keep, string(filepath.ListSeparator))
}

// probeEnv is the environment a probe runs with: eco's offline variables, each
// with its {home} expanded to home, then PATH as path, then the loader's
// variables, which come last so they win over anything before them. The library
// paths are the workspace's env's own, filtered by libraryPath against root, and
// LD_PRELOAD and DYLD_INSERT_LIBRARIES are set empty, so no preload runs. The
// variables a probe sets itself (probeOwned) are never taken from offline. A
// variable whose {home} cannot be expanded, because no home is known or it is not
// a leading element, is left out.
func probeEnv(offline map[string]string, home string, env []string, root, path string) []string {
	names := slices.Sorted(maps.Keys(offline))
	out := make([]string, 0, len(names)+len(probeOwned))
	for _, n := range names {
		if n == "" || slices.Contains(probeOwned, n) || strings.Contains(n, "=") {
			continue
		}
		v := offline[n]
		if strings.Contains(v, homeMark) {
			x, err := ecosystem.ExpandHome(v, home)
			if err != nil {
				continue
			}
			v = x
		}
		out = append(out, n+"="+v)
	}
	out = append(out, "PATH="+path)
	for _, n := range []string{"DYLD_LIBRARY_PATH", "LD_LIBRARY_PATH"} {
		out = append(out, n+"="+libraryPath(root, env, n))
	}
	for _, n := range []string{"DYLD_INSERT_LIBRARIES", "LD_PRELOAD"} {
		out = append(out, n+"=")
	}
	return out
}

// homeOf is the workspace's HOME, the place's home for {home}, or "" when env
// gives none that is absolute.
func homeOf(env []string) string {
	h, ok := envValue(env, "HOME")
	if !ok || !filepath.IsAbs(h) {
		return ""
	}
	return h
}

// envValue is the value of name in env, the last one given, and whether env
// gives it at all.
func envValue(env []string, name string) (string, bool) {
	var v string
	var ok bool
	for _, kv := range env {
		k, val, found := strings.Cut(kv, "=")
		if found && k == name {
			v, ok = val, true
		}
	}
	return v, ok
}
