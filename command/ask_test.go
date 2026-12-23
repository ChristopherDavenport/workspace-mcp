package command

import "github.com/ChristopherDavenport/workspace-mcp/box"

// askHarness is the harness sets a test client asks a box for: the places set
// are served only to a session that names their sets.
var askHarness = []string{box.PlacesSetID}
