// Command workspace-mcp serves a directory's standard workspace tools over
// MCP on standard input and output, for programs other than dax. A client
// connects to it as to any MCP server, and the tools act in the directory.
//
// The same tools run as a command line, for a host that allows no MCP
// server but gives the model a shell: workspace-mcp <tool> <flags>, one
// call per process, with export-skill to write the Agent Skill that
// teaches a model to call it. The command line is built by the bundle
// package with toolbundle; see its documentation for what it leaves out.
//
// A stop signal (SIGINT, SIGTERM, SIGHUP or SIGQUIT) ends the call or the
// server that is running, and the processes it started with it. SIGHUP is not
// one when the program was started with it ignored, as nohup starts it.
// SIGKILL cannot be handled, so a host that sends it leaves those processes
// running.
// A process that starts its own session with setsid survives the call's end.
// A stop signal that arrives while the call or server is winding down is
// caught too, and the cleanup finishes: it waits out the processes' stop
// ladder, which takes a few seconds. A host that cannot wait that long
// should send SIGKILL instead, which ends the program and leaves those
// processes running.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime/debug"
	"syscall"

	workspace "github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/toolbundle"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/bundle"
	"github.com/ChristopherDavenport/workspace-mcp/offer"
	"github.com/ChristopherDavenport/workspace-mcp/tools"
	"github.com/ChristopherDavenport/workspace-mcp/toolset"
)

// stopSignals are the signals that stop the program: the call or the server
// it runs ends as if its context had, and the processes it started end with
// it. SIGKILL cannot be handled, so a host that sends it leaves them running.
//
// SIGHUP is one of them only when it is not ignored now. nohup starts a
// program with SIGHUP ignored so that the program outlives its terminal, and
// catching the signal would end such a program at once. The check comes first
// because catching a signal also clears an ignore of it, so this program would
// stop ignoring SIGHUP for good.
func stopSignals() []os.Signal {
	sigs := []os.Signal{os.Interrupt, syscall.SIGTERM, syscall.SIGQUIT}
	if !signal.Ignored(syscall.SIGHUP) {
		sigs = append(sigs, syscall.SIGHUP)
	}
	return sigs
}

func main() {
	os.Exit(run(os.Args))
}

// run runs the program with args, the command line with the program's name
// first, and returns its exit status.
func run(args []string) int {
	ctx, stop := signal.NotifyContext(context.Background(), stopSignals()...)
	defer stop()
	// The bundle's tools act in the current directory. Its workspace is
	// closed once the program has returned, so a process a bash call left
	// running ends with the call.
	b, ws, err := bundle.Standard(".", serveCommand())
	if err != nil {
		fmt.Fprintf(os.Stderr, "workspace-mcp: %v\n", err)
		return 1
	}
	code := toolbundle.Main(ctx, b, args)
	if usageRequest(args) {
		// toolbundle's usage lists the tools and not the commands beside
		// them, so this line names the two that it leaves out.
		w := os.Stdout
		if code != 0 {
			w = os.Stderr
		}
		fmt.Fprintln(w, commandsLine)
	}
	if err := ws.Close(); err != nil {
		fmt.Fprintf(os.Stderr, "workspace-mcp: closing the workspace: %v\n", err)
	}
	return code
}

// commandsLine names the commands the usage does not list.
const commandsLine = "Also: serve, which serves the tools over MCP on standard input and output (serve --help lists its flags), and export-skill <dir>, which writes the Agent Skill."

// usageRequest reports whether args asks for the usage: no command at all,
// or help with no tool named.
func usageRequest(args []string) bool {
	return len(args) == 1 || (len(args) == 2 && args[1] == "help")
}

// serveCommand is the serve command as a command of the bundle, which
// runs it with the words after its name. Its context ends on the stop
// signals, as run's does, and serve ends with it.
func serveCommand() toolbundle.Command {
	return toolbundle.Command{
		Name: "serve",
		Run: func(ctx context.Context, p toolbundle.Program, args []string) int {
			return serve(ctx, args, p.Stdin, p.Stdout, p.Stderr)
		},
	}
}

// serve is the serve command: it parses its flags and serves the directory
// over standard input and output until the client hangs up or ctx ends. It
// returns the exit status: 0 for success, 1 for a failure to serve and 2
// for a usage error.
func serve(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("workspace-mcp serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("dir", ".", "the directory the tools act in")
	processes := fs.Bool("processes", false, "serve the process methods, so that a client may start a process")
	maxRead := fs.Int64("max-read", 0, "the most bytes of a file that read scans, edit rewrites and bash's analyzer reads (0 is the tools' default); a call's output is bounded separately")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "workspace-mcp serve: unexpected argument %q\n", fs.Arg(0))
		return 2
	}
	if *maxRead < 0 {
		fmt.Fprintf(stderr, "workspace-mcp serve: --max-read %d is negative\n", *maxRead)
		return 2
	}
	// The same framing as sdk.StdioTransport, over the streams given. Its
	// writer is not closed with the connection, so standard output stays
	// open for the process's end.
	t := &sdk.IOTransport{Reader: io.NopCloser(stdin), Writer: nopCloser{stdout}}
	if err := serveDir(ctx, t, *dir, *processes, *maxRead); err != nil {
		fmt.Fprintf(stderr, "workspace-mcp: %v\n", err)
		return 1
	}
	return 0
}

// serveDir serves dir's standard tools over t until the client hangs up or
// ctx ends. When ctx ends, the server stops reading t, so the calls it is
// running are cancelled, and the processes the server started are ended
// first, as offer.ServeOptions.Done asks.
func serveDir(ctx context.Context, t sdk.Transport, dir string, processes bool, maxRead int64) error {
	ws, err := workspace.NewLocal(dir, tools.DefaultEnv(nil))
	if err != nil {
		return err
	}
	env := toolset.Env{Workspace: ws, Files: tools.NewFiles(ws), MaxReadBytes: maxRead}
	srv, err := offer.NewServer(offer.ServeOptions{
		Name:         "workspace-mcp",
		Version:      version(),
		Descriptor:   ws.Descriptor(),
		Done:         ctx.Done(),
		MaxReadBytes: maxRead,
		Processes:    processes,
	}, env, toolset.Standard())
	if err != nil {
		return errors.Join(err, ws.Close())
	}
	return errors.Join(srv.Run(ctx, t), srv.Close(), ws.Close())
}

// version is the module version the binary was built at, or "(devel)" for
// a build from a working tree.
func version() string {
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" {
		return info.Main.Version
	}
	return "(devel)"
}

// nopCloser is a writer whose Close does nothing.
type nopCloser struct{ io.Writer }

func (nopCloser) Close() error { return nil }
