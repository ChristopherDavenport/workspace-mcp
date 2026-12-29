package command

// The box command's sweep at start: the containers, egress proxies and networks
// of units that a box that died left behind are removed by the next one.
//
// It does not sweep the maker's places. Their state directory is shared by
// every program of the user that makes checkouts, and recovering a dead run's
// place can take as long as a return, so it is the harness's to ask for, with
// the sweep tool.

import (
	"context"
	"fmt"
	"io"

	"github.com/ChristopherDavenport/workspace-mcp/unit"
)

// unitLabel is the docker label a box's units' containers and egress sidecars
// carry, with the program's name as its value.
const unitLabel = "io.github.christopherdavenport.workspace-mcp.box.unit"

// unitOptions are what the box's units are made with, but for their proxy, and
// what dead ones are swept by.
func (o Options) unitOptions(lockDir string) unit.Options {
	return unit.Options{LockDir: lockDir, Labels: map[string]string{unitLabel: o.name()}, Docker: o.docker}
}

// sweepStart removes what dead boxes' units left (unit.Sweep), and writes to w
// what it removed and what failed. It fails nothing: the box serves whatever
// happens here, and nothing waits for it, as a make's containers do not carry the
// label.
func (o Options) sweepStart(ctx context.Context, lockDir string, w io.Writer) {
	unit.Sweep(ctx, o.unitOptions(lockDir), func(line string) {
		fmt.Fprintf(w, "%s box: sweep: %s\n", o.name(), line)
	})
}
