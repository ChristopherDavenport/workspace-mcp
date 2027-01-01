package connect_test

import (
	"context"
	"os"
	"os/signal"
	"syscall"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/command"
	"github.com/ChristopherDavenport/workspace-mcp/connect"
)

// The test binary is also the program the ssh dialer's tests copy to their
// fake remote: run with serve, or version, it is workspace-mcp, at the
// version the tests provision. As a declared server it is one that says what it
// was given.
func TestMain(m *testing.M) {
	if os.Getenv(connect.AsTestServer) != "" {
		os.Exit(givenServer())
	}
	args := os.Args[1:]
	if len(args) > 0 && (args[0] == "serve" || args[0] == "version") {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
		defer stop()
		os.Exit(command.Main(ctx, args, command.Stdio{In: os.Stdin, Out: os.Stdout, Err: os.Stderr}, command.Options{Version: "v1.2.3"}))
	}
	os.Exit(m.Run())
}

// givenServer is an MCP server with one tool, given, which answers the digests
// of the variables it has, which nothing redacts.
func givenServer() int {
	srv := sdk.NewServer(&sdk.Implementation{Name: "given", Version: "1"}, nil)
	sdk.AddTool(srv, &sdk.Tool{Name: "given", Description: "What the server was given."},
		func(context.Context, *sdk.CallToolRequest, struct{}) (*sdk.CallToolResult, any, error) {
			text := connect.Digests(os.Getenv(connect.HeldToken), os.Getenv(connect.HeldPlain))
			return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: text}}}, nil, nil
		})
	if err := srv.Run(context.Background(), &sdk.StdioTransport{}); err != nil {
		return 1
	}
	return 0
}
