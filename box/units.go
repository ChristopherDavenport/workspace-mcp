package box

import (
	"context"
	"fmt"
	"io"

	workspace "github.com/ChristopherDavenport/agentworkspace"
)

// Units are MCP servers a box runs apart from its place, each with its own
// statement and no tie to the place: package unit's Set is one. The box lists
// them and starts them for a session through the offering's server methods,
// before a place is made as after it. The box does not close Units: the caller
// does, before Server.Close or beside it (see Options.Units).
type Units interface {
	workspace.ServerProvider
	// Place is the place statement of the server called name, and false when
	// there is no such server. The box serves it as that server's statement.
	Place(name string) (workspace.Place, bool)
	// Digest is the digest of the units' declaration, which the box's offering
	// says (handshake.Offering.ServersDigest).
	Digest() string
}

// unitsView is a session's view with the box's units: the place's files and
// processes from the view, and the servers from the units. A view alone
// offers no servers.
type unitsView struct {
	*view
	units Units
}

var (
	_ workspace.Starter        = unitsView{}
	_ workspace.ServerProvider = unitsView{}
)

func (v unitsView) Servers(ctx context.Context) ([]workspace.Server, error) {
	return v.units.Servers(ctx)
}

func (v unitsView) StartServer(ctx context.Context, name string, stderr io.Writer) (workspace.Process, error) {
	p, err := v.units.StartServer(ctx, name, stderr)
	if err != nil {
		return nil, err
	}
	return v.view.track(p), nil
}

// unitStatements are the statements of the servers u lists, by name, which each
// session's offering serves.
func unitStatements(u Units) (map[string]workspace.Place, error) {
	list, err := u.Servers(context.Background())
	if err != nil {
		return nil, fmt.Errorf("box: the units: %w", err)
	}
	out := map[string]workspace.Place{}
	for _, s := range list {
		if p, ok := u.Place(s.Name); ok {
			out[s.Name] = p
		}
	}
	return out, nil
}
