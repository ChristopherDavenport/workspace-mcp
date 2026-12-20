package command

import "github.com/ChristopherDavenport/workspace-mcp/box"

// askHarness is the harness sets a test client asks a box for: derive, reissue and sweep
// are served only to a session that names their sets.
var askHarness = []string{box.PeerPlaceSetID, box.SweepSetID}
