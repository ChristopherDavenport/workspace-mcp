package tools

import (
	"github.com/ChristopherDavenport/agenttool"
	"github.com/ChristopherDavenport/agenttool/harness"
)

// ReadOutputArgs are read_output's arguments.
type ReadOutputArgs = harness.ReadOutputArgs

// ReadOutput returns read_output: agenttool's harness.ReadOutput, which
// reads the whole of a tool result the session cut to its cap and kept
// from the store of kept outputs on the call's context (the session's
// own alone, which the kit puts on every run), refusing a key that is a
// field in another case, as this package's tools do. It runs where the session
// does, not in the workspace.
func ReadOutput() agenttool.Tool {
	return exactArgs[ReadOutputArgs](nil, harness.ReadOutput())
}
