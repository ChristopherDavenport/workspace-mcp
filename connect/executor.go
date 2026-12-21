// Package connect is the client of a workspace offering: it reaches a
// server (offer) or runs the tool sets in this process, and binds what it
// reaches as agenttool tools for a session. Which tools are execution is
// fixed: every tool of the sets the session was given. Tools a harness
// adds beside the sets (its memory, its sub-agents) are the session's
// control and never come here.
//
// The binding itself is internal/bind; connect re-exports its public API,
// so a caller names the same types and functions here as before.
package connect

import (
	"github.com/ChristopherDavenport/workspace-mcp/internal/bind"
	"github.com/ChristopherDavenport/workspace-mcp/toolset"
)

// Executor runs a session's tools wherever they are (bind.Executor).
type Executor = bind.Executor

// Batcher is an Executor that reads the facts claims of several calls in
// one request (bind.Batcher).
type Batcher = bind.Batcher

// Tool is one tool an executor runs, as the session sees it (bind.Tool).
type Tool = bind.Tool

// Call is one call of the tool named Tool (bind.Call).
type Call = bind.Call

// TaskResumer is an executor that finds its tools' tasks again on resume
// (bind.TaskResumer).
type TaskResumer = bind.TaskResumer

// InProcessAsking is InProcess for a session that asks for the harness sets with the
// IDs asked, as a Remote's ConnectOptions.Sets does: the others are not served
// (bind.InProcessAsking).
func InProcessAsking(asked []string, env toolset.Env, sets ...toolset.Builder) (Executor, error) {
	return bind.InProcessAsking(asked, env, sets...)
}

// InProcess is the executor of the tools of sets, built over env, with the
// tools called in this process and no wire (bind.InProcess).
func InProcess(env toolset.Env, sets ...toolset.Builder) (Executor, error) {
	return bind.InProcess(env, sets...)
}
