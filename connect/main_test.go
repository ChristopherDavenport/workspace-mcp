package connect_test

import (
	"context"
	"os"
	"os/signal"
	"syscall"
	"testing"

	"github.com/ChristopherDavenport/workspace-mcp/command"
)

// The test binary is also the program the ssh dialer's tests copy to their
// fake remote: run with serve, or version, it is workspace-mcp, at the
// version the tests provision.
func TestMain(m *testing.M) {
	args := os.Args[1:]
	if len(args) > 0 && (args[0] == "serve" || args[0] == "version") {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
		defer stop()
		os.Exit(command.Main(ctx, args, command.Stdio{In: os.Stdin, Out: os.Stdout, Err: os.Stderr}, command.Options{Version: "v1.2.3"}))
	}
	os.Exit(m.Run())
}
