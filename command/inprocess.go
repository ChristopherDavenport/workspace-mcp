package command

import (
	"context"
	"errors"
	"fmt"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/connect"
)

// Offered is serve's offering reached in this process: the executor of exactly what
// `serve` offers for the same flags and options, over an in-memory MCP connection to the
// one server serve itself is built on (assemble), so that it answers every question of
// connect.Remote as a serve in another process does: Sets, Serves, Tools, Facts, Call, Place,
// the process and file methods, Descriptor, Project and the rest. Close ends the connection and
// then what it started, in serve's order: the sessions' tools, the language servers, the workspace.
type Offered struct {
	*connect.Remote
	a *assembled
}

// InProcess opens serve's offering for the directory and flags args name (serve's own flags:
// --dir, --processes, --checks, --language-servers, --project-file and the rest, parsed and checked
// as serve parses them; a usage error is an error here and the flags' message goes to std.Err),
// with the options o, and connects to it in process as a client that asks for the harness sets
// co.Sets names. ctx is the offering's lifetime as serve's is: when it ends, the processes the
// server started end. The harness binds sets by the IDs the offering gives (Remote.Sets), as it does
// for a box or an ssh remote; there is no local mode.
func InProcess(ctx context.Context, args []string, std Stdio, o Options, co connect.ConnectOptions) (*Offered, error) {
	dir, so, code := parseServe(args, std, o)
	if code >= 0 {
		return nil, fmt.Errorf("%s serve: the flags are not usable (usage status %d)", o.name(), code)
	}
	a, err := assemble(ctx, dir, o, so)
	if err != nil {
		return nil, err
	}
	st, ct := sdk.NewInMemoryTransports()
	if _, err := a.srv.Connect(ctx, st, nil); err != nil {
		return nil, errors.Join(err, a.close())
	}
	if co.Name == "" {
		co.Name = o.name()
	}
	r, err := connect.Connect(ctx, ct, co)
	if err != nil {
		return nil, errors.Join(err, a.close())
	}
	return &Offered{Remote: r, a: a}, nil
}

// Close ends the connection, then what InProcess started. It is safe to call once.
func (f *Offered) Close() error {
	return errors.Join(f.Remote.Close(), f.a.close())
}
