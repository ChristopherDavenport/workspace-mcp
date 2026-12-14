// Package bundle is the standard workspace tools as a toolbundle program:
// the command line form of read, write, edit, glob, grep, ls and bash, and
// the Agent Skill that teaches a model to call it. It is for a host that
// allows no MCP server but gives the model a shell, where the tools are
// reached as workspace-mcp <tool> <flags>, one call per process.
//
// background is left out. A bundle runs one call per process, so a
// background process would outlive the call that started it, and no later
// call could read it or stop it. A command that runs long is run in bash
// with a timeout instead. The tools that remain are the standard set's
// (tools.Builtins) without the background tool.
//
// No tool is pre-approved. toolbundle's PreApproved lists a command in the
// skill's allowed-tools, and a host that honours that field runs every call
// of the command without asking, whatever the call touches. bash's calls are
// not decided by name, so no command here is granted that way. The command
// line form is guarded by the host's own permissions alone. For a host that
// wants to decide a call on what it touches, the program's facts command
// says what a call would touch, and nothing here makes a host trust it.
//
// Each tool acts in dir, through a workspace.Local with this process's
// environment, minus its credential environment variables (tools.DefaultEnv,
// which removes only those). bash is not confined to dir: a command can reach
// anything the user can, such as files under ~/.ssh and ~/.aws, which is the
// host's to allow or refuse. Standard returns the workspace as well, which
// the caller closes after the program has run, so the processes a bash
// command left running end with the call. A stop signal ends a call as the
// end of its context does, and the processes it started with it. SIGKILL
// cannot be handled, so
// a host that sends it leaves them running. A process that starts its own
// session with setsid is outside the call's process group, and survives the
// call's end.
package bundle

import (
	"context"
	"io"

	"github.com/ChristopherDavenport/agenttool"
	workspace "github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/toolbundle"

	"github.com/ChristopherDavenport/workspace-mcp/tools"
)

// Name is the program's name, the name the binary is installed under and
// the skill's name.
const Name = "workspace-mcp"

// Description is the skill's description. It is what a model reads to
// choose the skill, so it says what the tools do, when to use them and
// that background is not one of them.
const Description = "Read, search, edit and write files in a working tree, and run bash commands in it. Use when a task needs the contents of a file, a search through the files, or a change to a file. There is no background tool: each call runs to its end, so a long command runs in bash with a timeout."

// Standard returns the standard set of tools over dir as a toolbundle
// program named Name, with commands beside export-skill and version, such
// as a serve command of the caller's. It also returns the workspace the
// tools act in, which the caller closes once the program has returned.
func Standard(dir string, commands ...toolbundle.Command) (toolbundle.Bundle, io.Closer, error) {
	ws, err := workspace.NewLocal(dir, tools.DefaultEnv(nil))
	if err != nil {
		return toolbundle.Bundle{}, nil, err
	}
	f := tools.NewFiles(ws)
	read := tools.Read(f, tools.WithMaxRead(tools.DefaultMaxRead))
	write := tools.Write(f)
	edit := tools.Edit(f, tools.WithMaxRead(tools.DefaultMaxRead))
	glob := tools.Glob(f)
	grep := tools.Grep(f)
	ls := tools.LS(f)
	bash := quiet(tools.Bash(f, tools.WithMaxFile(tools.DefaultMaxRead), tools.WithOneShot()))
	return toolbundle.Bundle{
		Name:        Name,
		Description: Description,
		Tools: []toolbundle.Tool{
			toolbundle.Use(read, toolbundle.Example("read --path go.mod", "Read a file")),
			toolbundle.Use(write),
			toolbundle.Use(edit),
			toolbundle.Use(glob, toolbundle.Example("glob --pattern '**/*.go'", "List the Go files")),
			toolbundle.Use(grep, toolbundle.Example("grep --pattern 'func main' --include '*.go'", "Find a pattern in the Go files")),
			toolbundle.Use(ls),
			toolbundle.Use(bash, toolbundle.Example("bash --command 'go test ./...'", "Run the tests")),
		},
		Commands: commands,
	}, ws, nil
}

// quiet is t with its progress left out. A command line call prints its
// result once, on standard output, and the progress t reports while it runs
// would print the same output again on standard error. Progress reaches a
// tool through the call on its context as well as through the call, so both
// are replaced.
func quiet(t agenttool.Tool) agenttool.Tool {
	return agenttool.Wrap(t, func(ctx context.Context, call agenttool.Call) (agenttool.Result, error) {
		call.OnUpdate = nil
		return t.Execute(agenttool.WithCall(ctx, call), call)
	})
}
