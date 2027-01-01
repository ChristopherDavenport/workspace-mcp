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
// serve, box and bridge are package command's, which a program links to offer
// the same under a command of its own.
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
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/ChristopherDavenport/toolbundle"

	"github.com/ChristopherDavenport/workspace-mcp/bundle"
	"github.com/ChristopherDavenport/workspace-mcp/command"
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
	b, ws, err := bundle.Standard(".", serveCommand(), boxCommand(), bridgeCommand())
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
const commandsLine = "Also: serve, which serves the tools over MCP on standard input and output (serve --help lists its flags), box, which serves a box over MCP the same way (box --help lists its flags), bridge, which relays MCP to a server at a URL (bridge --help lists its flags), and export-skill <dir>, which writes the Agent Skill."

// usageRequest reports whether args asks for the usage: no command at all,
// or help with no tool named.
func usageRequest(args []string) bool {
	return len(args) == 1 || (len(args) == 2 && args[1] == "help")
}

// serveCommand is the serve command as a command of the bundle, which
// runs it with the words after its name (command.Serve). Its context ends on
// the stop signals, as run's does, and serve ends with it.
func serveCommand() toolbundle.Command {
	return toolbundle.Command{
		Name: "serve",
		Run: func(ctx context.Context, p toolbundle.Program, args []string) int {
			return command.Serve(ctx, args, stdio(p), command.Options{})
		},
	}
}

// boxCommand is the box command as a command of the bundle, which runs it with
// the words after its name (command.Box). It is served over standard input and
// output until the client hangs up or its context ends, as serve is.
func boxCommand() toolbundle.Command {
	return toolbundle.Command{
		Name: "box",
		Run: func(ctx context.Context, p toolbundle.Program, args []string) int {
			return command.Box(ctx, args, stdio(p), command.Options{})
		},
	}
}

// bridgeCommand is the bridge command as a command of the bundle
// (command.Bridge), which ends with standard input or its context.
func bridgeCommand() toolbundle.Command {
	return toolbundle.Command{
		Name: "bridge",
		Run: func(ctx context.Context, p toolbundle.Program, args []string) int {
			return command.Bridge(ctx, args, stdio(p), command.Options{})
		},
	}
}

// stdio is the program's streams as a command takes them.
func stdio(p toolbundle.Program) command.Stdio {
	return command.Stdio{In: p.Stdin, Out: p.Stdout, Err: p.Stderr}
}
