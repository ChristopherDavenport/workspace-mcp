// Package toolset is what a set of tools is, apart from any harness: the
// Env a set is built for, the Set a Builder makes of it, and the standard
// set of workspace-mcp's tools. A server builds each session's sets with
// that session's Env; a client binds what a server offers under the set's
// identity. Nothing here names a harness, so a harness's own tools are a
// set the same way the standard tools are.
package toolset

import (
	"context"
	"encoding/json"
	"errors"
	"slices"

	"github.com/ChristopherDavenport/agenttool"
	workspace "github.com/ChristopherDavenport/agentworkspace"

	"github.com/ChristopherDavenport/workspace-mcp/tools"
)

// StandardID and StandardVersion identify the standard set: the tools
// Standard builds. A change to what the set holds, or to how its tools
// behave, that a client built for the version before cannot work with
// changes StandardVersion: a client refuses a server at another version.
const (
	StandardID      = "workspace-mcp/standard"
	StandardVersion = "1"
)

// Env is what a set is built for: where its tools act and how they are
// reached. It is the session's, so the same sets are built again for each
// session.
type Env struct {
	// Workspace is where the tools act: their files and their processes
	// go through it, never through this machine unless it is the
	// workspace.
	Workspace workspace.Workspace
	// Files is the tools' view of Workspace for paths as the model writes
	// them, with the write lock every writing tool of the session shares.
	// Nil makes the standard set build one with tools.NewFiles(Workspace),
	// which then holds its own lock.
	Files *tools.Files
	// MaxReadBytes is the most of a file a tool should read; zero is
	// tools.DefaultMaxRead.
	MaxReadBytes int64
	// Served is set when the tools are served over MCP to a client in
	// another process. The standard set is the same either way.
	Served bool
	// NoTasks is set when the connection takes no MCP Tasks, as over HTTP:
	// a call makes no task, so the background tool offers its own list,
	// output, wait and stop (tools.WithoutTasks).
	NoTasks bool
	// Process are extra options a harness passes to the background tool,
	// such as an exit notice or a process list. Standard appends them after
	// the option it sets for NoTasks, so they come last.
	Process []tools.ProcessOption
}

// Set is one set of tools a Builder made: its identity, its tools in
// order, and the names of the ones that only look, which a sub-agent is
// given for an investigation.
type Set struct {
	// ID names the set, such as StandardID, and Version its revision, such
	// as StandardVersion. A client binds a set's tools under these.
	ID      string
	Version string
	// Tools are the set's tools, in the order the set lists them.
	Tools []agenttool.Tool
	// ReadOnly are the names of the set's tools that only look.
	ReadOnly []string
	// Harness says the set is the harness's: a server serves it to a session
	// only when the session asked for it by ID (handshake.Asked.Sets), and
	// an offering a session is given names it only then.
	Harness bool
	// Beside is what the set gives tools of the other sets it is offered with.
	Beside []Beside
	// Close, when set, is called once when the executor that built the set closes,
	// after its tools are closed, and when a set is refused. It is for what the set
	// owns alone. A builder that serves each session of a server (offer builds the
	// sets again for each session) must not set it for what the sessions share;
	// language.Provider.OwnedBuilder is the builder that sets it, for a harness that
	// builds the language set in process.
	Close func() error
}

// Beside is what one set gives a tool of another when an executor has both, so
// that neither knows the other: a language server's set ends an edit's result with
// the errors it brought. A tool no set has is passed over.
type Beside struct {
	// Tool is the other set's tool.
	Tool string
	// Around is called with the arguments of each call of the tool before it runs,
	// so it should be quick: the call may fail. What it returns, unless nil, is
	// called once the tool has answered with no error, and the text it gives,
	// unless empty, ends the result. It decides nothing about the call and cannot
	// fail it.
	Around func(ctx context.Context, args json.RawMessage) func(ctx context.Context) string
}

// Builder makes a set for an Env. It is called once for each session, so
// each session's tools act in that session's workspace.
type Builder func(Env) (Set, error)

// standardReadOnly are the standard set's read-only tools. bash is among
// them though a command may write, because the policy holds bash to
// looking: only a command the analyzer finds read-only runs unasked. It
// is listed here rather than taken from tools.ReadOnly, which leaves bash
// out.
var standardReadOnly = []string{"read", "glob", "grep", "ls", "bash"}

// Standard is the standard set's Builder: read, write, edit, glob, grep,
// ls, bash and background, in that order, built with tools.BuiltinsWith.
// The background tool is built WithoutTasks when Env.NoTasks.
// Its ID is StandardID and its Version StandardVersion.
func Standard() Builder {
	return func(e Env) (Set, error) {
		f := e.Files
		if f == nil {
			if e.Workspace == nil {
				return Set{}, errors.New("the standard tools need a workspace or its Files")
			}
			f = tools.NewFiles(e.Workspace)
		}
		var process []tools.ProcessOption
		if e.NoTasks {
			process = append(process, tools.WithoutTasks())
		}
		process = append(process, e.Process...)
		return Set{
			ID:       StandardID,
			Version:  StandardVersion,
			Tools:    tools.BuiltinsWith(f, e.MaxReadBytes, process),
			ReadOnly: slices.Clone(standardReadOnly),
		}, nil
	}
}
