# Changelog

All user-visible changes to this library. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and the project
uses [Semantic Versioning](https://semver.org/); before v1.0.0 minor
versions may break the API.

## Unreleased

- Fixed: `offer.Server.Run` over an `sdk.IOTransport` or an `sdk.StdioTransport` (as `serve` runs) refuses a JSON-RPC batch after an initialize at 2025-06-18, as the SDK does. Its wrapper for the context's end used to hide the protocol version, so such a batch was accepted. Other transports still get the wrapper and accept batches.
- Fixed: `serve` and the command line catch SIGHUP only when it is not ignored when they start, so `nohup workspace-mcp ...` keeps running. Catching it ended the program at once.
- Fixed: the one-shot description of bash and the note a held call gets say that anything a command leaves running, including a job started with `&`, is killed when the call returns, and that a command should not use setsid or nohup to escape that.
- Fixed: the command line form prints a `bash` call's output once, on standard output. Its progress used to be written to standard error as well, so the output appeared twice.
- Added: `tools.WithOneShot`, for a bash tool whose calls are each their own process. Its description and the note a call gets when a process it left running holds the output say that the processes end when the call returns, and the command line form uses it. Without the option, bash's note still says a process keeps running after the call.
- Changed: the read, glob, grep and ls descriptions name the workspace's read roots only when it has some. The command line and `serve` have none, so their descriptions no longer mention them.
- Fixed: the docs say that a process the tools start loses only the credential environment variables (`tools.DefaultEnv`). bash can still read files such as `~/.ssh` and `~/.aws`; the docs said it ran without the machine's credentials.
- Fixed: the `--max-read` help and the README say what the limit bounds: how much of a file `read` scans, `edit` rewrites and bash's analyzer reads. A call's output is bounded separately.
- Fixed: `serve` and the command line end a running tool call on SIGINT, SIGTERM, SIGHUP and SIGQUIT, with the processes the call started. SIGTERM, SIGHUP and SIGQUIT used to end the program and leave those processes running, and `serve` did not stop while a call ran.
- Changed: `workspace-mcp help` and `workspace-mcp` with no command add a line naming `serve` and `export-skill`, which the usage's tool index does not list.
- Changed: `offer.Server.Run` ends when its context ends, as the end of its input does: the requests in flight are cancelled, the session closes, and Run returns nil rather than the context's error.
- Added: the standard workspace tools (read, write, edit, glob, grep, ls, bash, background), moved from dax's tool package with their facts claims, bash's analyzer and stamp, and their tests.
- Added: command `cmd/workspace-mcp`, which serves a directory's standard tools over MCP on standard input and output (`serve` with `--dir`, `--processes` and `--max-read`), and runs each of them but `background` as one call from a shell (`workspace-mcp <tool> [flags]`), with `export-skill`, `facts`, `schema`, `help` and `version`.
- Added: package `bundle`, the standard tools but `background` as a toolbundle program, for a host that gives a model a shell but no MCP. Nothing in it is pre-approved.
- Added: `background` sets its task's status message to the last line of its output, so a client that cannot read the output sees where it is.
- Added: `WithoutTaskOutput` and `WithoutTasks` options for `Process`, for a tool served over MCP or over HTTP, whose description and started guidance match what the model is offered there; `taskguide.StartedNoOutput` is the started guidance for a task that keeps no output.
- Added: package `toolset`, the standard set of tools as a `Builder` (`Standard`, with `StandardID` and `StandardVersion`), over an `Env` of the workspace, its files, the read limit and how the tools are reached, and a `Set` of identity, tools and read-only names.
- Added: package `offer`, the server of a workspace offering, moved from dax's executor: `NewServer` serves each session its own tool sets, built over an `Env` at the read limit the session asked for, with the process extension opt-in through `ServeOptions.Processes`, and `Handler` serves the same over streamable HTTP. Each listed tool names its set in `_meta` under `io.github.christopherdavenport.workspace/set`.
- Added: package `connect`, the client of a workspace offering, moved from dax's executor: `Connect`, `Dial` and `HTTPTransport` reach a server over MCP, and `InProcess` runs the same tool sets in this process with no wire. Both sides advertise and read the `io.github.christopherdavenport.workspace/offering` handshake.
- Added: package `handshake`, the capability a server offers at initialize (`Offering`, with `Key`, `Version` and the tool sets, tools and workspace it names) and a client asks (`Asked`), with helpers to put either into and read either from an experimental capabilities map. Reading refuses the old dax key (`OldKey`, `ErrOldExecutor`) and a server with neither key (`ErrNoOffering`). Its imports are the standard library and `mcpworkspace/wire`.
- Added: the harness's git reads, moved from dax's tool package with their tests: `ReadCheckout` (with `GitCheckout`, `ErrGone` and `ErrNoGit`) reads a checkout's repository, branch, commit, upstream and dirty state, `GitHead` (with `Git`) reads the branch and dirty flag for a status line, `GitDiff` and `GitDiffIn` (with `GitChange`) read a workspace's change against a commit, and `GitMoves` names the directories a command line's git commands that can move a checkout run in. They run read-only git in a workspace and withhold a repository whose own configuration would run a program.
