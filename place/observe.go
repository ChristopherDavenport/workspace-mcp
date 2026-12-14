package place

import (
	"context"
	"os"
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
//	sh -c 'cd / && exec "$@"' sh <argv...>
//
// so a project's own pins (a go.mod toolchain line, rust-toolchain.toml, .nvmrc,
// corepack) cannot make the probe download or run project code: the probe starts
// in /, where none of them is. Each command has five seconds, and all of them
// fifteen. A command that fails, exits non-zero, times out or is missing leaves
// its toolchain out, with no error. The version is the first line of the
// command's standard output, made one line and capped as Render caps text.
func Observe(ctx context.Context, ws workspace.Workspace, eco []ecosystem.Ecosystem) []workspace.Toolchain {
	ctx, cancel := context.WithTimeout(ctx, observeTimeout)
	defer cancel()
	var out []workspace.Toolchain
	for _, e := range eco {
		argv := e.Toolchain().Version
		name := clean(e.Name())
		if len(argv) == 0 || name == "" {
			continue
		}
		if ctx.Err() != nil {
			break
		}
		v, ok := version(ctx, ws, argv)
		if !ok {
			continue
		}
		out = append(out, workspace.Toolchain{Source: workspace.SourceObserved, Name: name, Version: v})
	}
	return out
}

// version runs argv in ws as Observe describes and returns the version it
// prints, false when the command gave none.
func version(ctx context.Context, ws workspace.Workspace, argv []string) (string, bool) {
	cctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	args := append([]string{"sh", "-c", `cd / && exec "$@"`, "sh"}, argv...)
	o, err := ws.Exec(cctx, workspace.Command{Args: args, Timeout: probeTimeout})
	if err != nil || o == nil || o.ExitCode != 0 || o.TimedOut || o.Interrupted {
		return "", false
	}
	first, _, _ := strings.Cut(string(o.Stdout), "\n")
	v := clean(first)
	return v, v != ""
}
