package command

// The box server's sweep at start (NewBoxServer): the containers, egress proxies and networks
// of units that a box that died left behind are removed by the next one.
//
// It does not sweep the maker's places. Their state directory is shared by
// every program of the user that makes checkouts, and recovering a dead run's
// place can take as long as a return, so it is the harness's to ask for, with
// the sweep tool.

import (
	"github.com/ChristopherDavenport/workspace-mcp/unit"
)

// unitLabel is the docker label a box's units' containers and egress sidecars
// carry, with the program's name as its value.
const unitLabel = "io.github.christopherdavenport.workspace-mcp.box.unit"

// unitOptions are what the box's units are made with, but for their proxy, and
// what dead ones are swept by.
func (o Options) unitOptions(lockDir string) unit.Options {
	return unit.Options{LockDir: lockDir, Labels: map[string]string{unitLabel: o.name()}, Docker: o.Docker}
}
