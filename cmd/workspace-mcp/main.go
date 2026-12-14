// Command workspace-mcp serves a directory's standard workspace tools over
// MCP on standard input and output, for programs other than dax. A client
// connects to it as to any MCP server, and the tools act in the directory.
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
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/offer"
	"github.com/ChristopherDavenport/workspace-mcp/tools"
	"github.com/ChristopherDavenport/workspace-mcp/toolset"
)

const usage = `usage: workspace-mcp <command> [flags]

Commands:
  serve    serve a directory's standard tools over MCP on standard input and output
  version  print the version
  help     print this usage

serve flags:
  --dir D        the directory the tools act in (default the current directory)
  --processes    serve the process methods, so that a client may start a process
  --max-read N   the most bytes of a file a read returns (0 is the tools' default)
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

// run is main with its streams and arguments given, so a test can drive
// it. It returns the exit status: 0 for success, 1 for a failure to serve
// and 2 for a usage error.
func run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}
	switch args[0] {
	case "serve":
		return serve(ctx, args[1:], stdin, stdout, stderr)
	case "version":
		if len(args) > 1 {
			fmt.Fprintf(stderr, "workspace-mcp: version takes no arguments, not %q\n", args[1])
			return 2
		}
		fmt.Fprintln(stdout, version())
		return 0
	case "help", "-h", "--help":
		fmt.Fprint(stderr, usage)
		return 0
	}
	fmt.Fprintf(stderr, "workspace-mcp: unknown command %q\n", args[0])
	fmt.Fprint(stderr, usage)
	return 2
}

// serve is the serve command: it parses its flags and serves the directory
// over standard input and output until the client hangs up or ctx ends.
func serve(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("workspace-mcp serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("dir", ".", "the directory the tools act in")
	processes := fs.Bool("processes", false, "serve the process methods, so that a client may start a process")
	maxRead := fs.Int64("max-read", 0, "the most bytes of a file a read returns (0 is the tools' default)")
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
// ctx ends. When ctx ends, the processes the server started are ended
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
	err = srv.Run(ctx, t)
	if errors.Is(err, context.Canceled) {
		// The end the signal asked for, not a failure.
		err = nil
	}
	return errors.Join(err, srv.Close(), ws.Close())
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
