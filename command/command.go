// Package command is the workspace-mcp command as a library: serve, which
// serves a directory's tool sets over MCP on standard input and output, and
// box, which serves a box (package box) the same way, with box egress, the
// egress proxy its places' sidecar runs, and box export-skill; and bridge,
// which relays MCP to a server reached by URL. A program
// that links it (cmd/workspace-mcp, or a harness under a subcommand of its
// own) behaves as workspace-mcp does, with its own name, version and tool
// sets (Options).
//
// The caller ends ctx on the stop signals it takes: a server and the
// processes it started end with it.
//
// Exit statuses are 0 for success, 1 for a failure to serve and 2 for a
// usage error.
package command

import (
	"context"
	"fmt"
	"io"
	"runtime/debug"
	"slices"

	"github.com/ChristopherDavenport/agentecosystem/lsp"
	workspace "github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/container"

	"github.com/ChristopherDavenport/workspace-mcp/check"
	"github.com/ChristopherDavenport/workspace-mcp/tools"
	"github.com/ChristopherDavenport/workspace-mcp/toolset"
)

// Stdio is the streams a command reads and writes.
type Stdio struct {
	In       io.Reader
	Out, Err io.Writer
}

// Options say which program the command is part of. The zero value is
// workspace-mcp itself.
//
// A program that calls Box (or Main with box) in its own process loses the
// units' secrets from its environment: Box removes each variable a config's
// servers name as a secret with os.Unsetenv, which is process-wide, and does
// not put it back.
type Options struct {
	// Name is the program as a person runs it, such as "workspace-mcp" or
	// "dax workspace-mcp", which usage and errors name. Empty is
	// "workspace-mcp". The server's MCP implementation is named
	// workspace-mcp whatever it is.
	Name string
	// Version is what the server and version say; empty is the build's own
	// module version, or "(devel)" for a build from a working tree.
	Version string
	// Sets are the tool sets served, over the served directory and its one
	// Files, which every session shares; nil is the standard set
	// (toolset.Standard). Box calls it too, over its --dir, to learn what
	// the places' offering serves: there the tools are only read for their
	// definitions and never run, and the offering, which is this program's
	// serve in the place, calls Sets again over the place's directory.
	// With serve --servers the workspace given is not a *workspace.Local but a
	// wrapper of one, whose Unwrap() workspace.Workspace gives the Local.
	Sets func(ws workspace.Workspace, files *tools.Files) ([]toolset.Builder, error)
	// AllowStart is the policy for starting a language server, which serve's
	// --language-servers offers. It is asked for every start, a language_server
	// start and one a query asks for alike (a refusal of a query's start is
	// remembered for the pair until a language_server start asks again), and a
	// non-nil error refuses it with its text. nil allows the ecosystems the flag
	// names: under serve the flag is the consent.
	AllowStart func(ctx context.Context, p lsp.Pair) error
	// Checks are the checks serve offers to the model, run in place in the served
	// directory (what --checks file gives too, which may not repeat a name). They
	// are refused if they ask what only a made place can do (check.ValidateInPlace).
	Checks map[string]check.Check
	// CheckKeptRuns is how many runs' output a check keeps, and CheckClipBytes the
	// end of a command's output a result carries; zero is the default of each.
	CheckKeptRuns, CheckClipBytes int
	// EcosystemChecks are the ecosystems (go, rust, typescript, python, or all) whose checks
	// serve derives from the served directory's projects, as --ecosystem-checks does; none
	// derives nothing. They run project code on this machine as the user, in place, so the
	// default is none: the harness or the person decides.
	EcosystemChecks []string
	// CheckStateDir is where the runs of checks in place keep their output, an
	// absolute directory; "" is a directory keyed by the served directory under the
	// user's cache directory.
	CheckStateDir string
	// Self are the words that reach Main in this program's binary, such as
	// {"workspace-mcp"} for "dax workspace-mcp"; none for workspace-mcp
	// itself. A box runs this binary again, as the offering in a place
	// (<binary> Self... serve) and as its egress sidecar (<binary> Self...
	// box egress). serve --holds runs it again too, as the holder (<binary>
	// Self... serve, with the socket), which must reach Main or Serve with
	// these Options.
	Self []string

	// Docker runs the box's docker commands, the maker's, the units' and the
	// sweep's. nil is the CLI; a test gives a fake.
	Docker container.Docker
}

// defaultName is the program's name when Options names none, and the name
// of the MCP server it serves.
const defaultName = "workspace-mcp"

func (o Options) name() string {
	if o.Name != "" {
		return o.Name
	}
	return defaultName
}

func (o Options) version() string {
	if o.Version != "" {
		return o.Version
	}
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" {
		return info.Main.Version
	}
	return "(devel)"
}

// sets are the sets served over ws and files.
func (o Options) sets(ws workspace.Workspace, files *tools.Files) ([]toolset.Builder, error) {
	if o.Sets == nil {
		return []toolset.Builder{toolset.Standard()}, nil
	}
	return o.Sets(ws, files)
}

// words are Self followed by args, in a slice of their own.
func (o Options) words(args ...string) []string {
	return append(slices.Clone(o.Self), args...)
}

// Main runs the command args names, the arguments after the program's name:
// serve, box, bridge, version or help. It returns the exit status.
func Main(ctx context.Context, args []string, std Stdio, o Options) int {
	if len(args) == 0 {
		usage(std.Err, o)
		return 2
	}
	switch args[0] {
	case "serve":
		return Serve(ctx, args[1:], std, o)
	case "box":
		return Box(ctx, args[1:], std, o)
	case "bridge":
		return Bridge(ctx, args[1:], std, o)
	case "version":
		if len(args) > 1 {
			fmt.Fprintf(std.Err, "%s version: unexpected argument %q\n", o.name(), args[1])
			return 2
		}
		fmt.Fprintf(std.Out, "%s %s\n", o.name(), o.version())
		return 0
	case "help", "-h", "-help", "--help":
		usage(std.Out, o)
		return 0
	}
	fmt.Fprintf(std.Err, "%s: unknown command %q\n", o.name(), args[0])
	usage(std.Err, o)
	return 2
}

// usage writes Main's commands to w.
func usage(w io.Writer, o Options) {
	fmt.Fprintf(w, `Usage: %s <command> [flags]

  serve    serve a directory's tools over MCP on standard input and output (serve --help lists its flags)
  box      serve a box over MCP the same way (box --help lists its flags; box export-skill DIR writes its skill)
  bridge   relay MCP between standard input and output and a server at a URL (bridge --help lists its flags)
  version  print the version
  help     print this
`, o.name())
}

// nopCloser is a writer whose Close does nothing.
type nopCloser struct{ io.Writer }

func (nopCloser) Close() error { return nil }
