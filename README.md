# workspace-mcp

The standard workspace tools for a coding agent: `read`, `write`, `edit`,
`glob`, `grep`, `ls`, `bash` and `background`, built over an
`agentworkspace` `Workspace`. The same tool set runs wherever the
workspace is: this machine's directory, a container or a remote runtime.
Each tool carries its facts claim (what a call would touch, which a policy
decides on without reading the machine itself), and bash carries its
analyzer and stamp, so a command the policy allowed runs only as it was
allowed.

The package is `github.com/ChristopherDavenport/workspace-mcp/tools`. It
was moved from dax's tool package. To use it:

```go
files := tools.NewFiles(ws)
set := tools.Builtins(files, tools.DefaultMaxRead)
```

The field the harness sets on an allowed call is always `stamp`
(`tools.StampField`). Environments for a local workspace's processes come
from `DefaultEnv` (or `ChildEnv`); the names a harness passes beyond the
built-in credential rules are the variadic `secrets`.

## Command

`cmd/workspace-mcp` serves a directory's standard tools over MCP on standard
input and output, for programs other than dax, and runs them one call at a
time from a shell, for a host that gives a model a shell but no MCP.

```
workspace-mcp serve [--dir D] [--processes] [--max-read N] [--place F] [--observe]
workspace-mcp <tool> [flags]        read, write, edit, glob, grep, ls or bash
workspace-mcp export-skill <dir>    write <dir>/workspace-mcp/SKILL.md
workspace-mcp facts <tool> [flags]  what a call would touch
workspace-mcp schema | help [tool] | version
```

`serve` takes these flags. `--dir` is the directory the tools act in, and
defaults to the current directory. `--processes` serves the process methods,
so that a client may start a process; without it a client's start is refused.
`--max-read` limits how much of a file `read` scans, `edit` rewrites and
bash's analyzer reads, and zero is the tools' default. A call's output is
bounded separately. The processes the tools start run with the environment from
`tools.DefaultEnv`, which removes only the credential environment variables.
bash can still read files such as `~/.ssh` and `~/.aws`. `--place F` serves
the made part of the place statement that the JSON file F holds. The file must
validate, and it may carry only made items: an observed or declared item is
the place's own word, which `--observe` finds. `--observe` adds the declared
ecosystems of a local directory and the toolchains on its path. The server
serves the statement as the resource `workspace:///place` and its rendering as
its instructions, and serves neither when the statement says nothing. The
server stops when the client hangs up or on a stop signal (SIGINT, SIGTERM,
SIGHUP or SIGQUIT); a stop signal ends a tool call the server is running, and
the processes that call started with it. `version` prints the version the
binary was built at, or `(devel)` for a build from a working tree. Running
`workspace-mcp` with no arguments prints the usage and exits with status 2.

The one-call form is a toolbundle program (package `bundle`). It acts in the
current directory, and each call is its own process, so `background` is left
out: a process it started would outlive anything that could read or stop it,
and the workspace is closed, with what the call started, when the call
returns. Nothing in it is pre-approved, and its skill says so: the host's own
permissions are its only guard, since pre-approving a command by name allows
whatever that command touches. A bash call given no stamp runs as typed; a
stamp from another process is refused. `facts` answers, but no host consults
it unless it is built to.

A stop signal (SIGINT, SIGTERM, SIGHUP or SIGQUIT) ends a call as the end of
its context does: the command it runs is ended, and so are the processes it
started. SIGKILL cannot be handled, so a host that sends SIGKILL leaves those
processes running. A process that starts its own session (`setsid`) is outside
the call's process group and survives the call's end.

## The maker offering

`maker` serves an `agentworkspace.Maker` as seven MCP tools: `make`, `fetch`,
`return`, `abandon`, `discards`, `status` and `sweep`, in that order. Each takes
the method's arguments (`make` the fields of a `MakeRequest`, `fetch` an id and
a `FetchRequest`, the others an id, `sweep` none), and checks its request
before the maker sees it. A method's value comes back as JSON text. An error is
an error result whose text is the error; a method's value beside an error (a
partial result, when it is not zero: `return` and `abandon` return one, and so
do `fetch`, `sweep` and the others) and the mode flag travel with it in the
result's record, which is how an MCP client reads them. `discards` and `status`
only look; `fetch` and `return` run as tasks where the caller takes them.

The harness calls `make`, `return`, `abandon` and `sweep` itself at fixed
points, and only `fetch` is offered to a model. The offering is served outside
the place. `connect.Maker` is the client: it calls the tools by name and returns
the `Maker`'s values and errors, so a harness uses the maker the same way in
process or over MCP.

The model must not pick the place. The harness removes `id` from the `fetch`
schema it gives the model, sets it to the session's own place, and judges the
`place:<id>` subject the call claims. Every place tool checks its id first: it
is non-empty, at most 128 bytes, made only of letters, digits, `.`, `_` and
`-`, and not `.` or `..`. A call whose id fails claims nothing, and its run
refuses it before the maker sees it.

A `fetch`'s `dir` must be clean: `""` and `.` are the location itself, and any
other must be local, hold no control character or newline, and be what
`filepath.Clean` gives it. `x/../secret`, `./secret` and `secret/` are refused,
and so is a dir with a newline in it, before the maker sees them.

Three things a host must know about the offering:

- A maker server serves the workspace its `Env` gives it: its files, and its
  processes when `offer.ServeOptions.Processes` is set. The offering limits
  neither, so a host that serves it under a forced command (`dax box host`)
  gives it an empty directory and no processes.
- The offering does not serialise calls on one place: `fetch` declares no call
  resource, so an executor may run two at once. A `Maker` serialises its own
  calls on one place, as checkout's `DockerMaker` does, or the host does not
  issue them together.
- Under a task store, a `fetch` or `return` that fails ends its task
  completed, not failed: the result is the error's text, and the record
  beside it carries the partial result, since a task that ends with an error
  keeps only the text.

## Packages

- `tools`: the standard tools.
- `maker`: the maker offering, `Set`, over a `workspace.Maker`.
- `toolset`: a tool set's identity and its builder; `Standard` is the
  standard set, `workspace-mcp/standard`.
- `handshake`: the `io.github.christopherdavenport.workspace/offering`
  capability.
- `offer`: the server of an offering, over stdio MCP or streamable HTTP.
- `connect`: its client, and the same sets in process with no wire.
  `Remote.Place` reads the place statement a server serves.
- `place`: the place statement: `Render`, the one fixed text a model reads,
  `Declared`, the ecosystems a local project declares, and `Observe`, the
  toolchains on the place's path.
- `bundle`: the standard tools as a toolbundle program.

Changes are listed in [CHANGELOG.md](CHANGELOG.md). Development is in
[CONTRIBUTING.md](CONTRIBUTING.md).
