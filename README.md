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
input and output, for programs other than dax. A client connects to it as to
any MCP server, and the tools act in the directory.

```
workspace-mcp serve [--dir D] [--processes] [--max-read N]
workspace-mcp version
workspace-mcp help
```

`serve` takes these flags. `--dir` is the directory the tools act in, and
defaults to the current directory. `--processes` serves the process methods,
so that a client may start a process; without it a client's start is refused.
`--max-read` is the most bytes of a file a read returns, and zero is the
tools' default. The processes the tools start run with the environment from
`tools.DefaultEnv`, without this machine's credentials. The server stops when
the client hangs up or on SIGINT or SIGTERM. `version` prints the version the
binary was built at, or `(devel)` for a build from a working tree. Running
`workspace-mcp` with no arguments prints the usage and exits with status 2.

Still to come, per the workspace offering plan: serving the set as an MCP
offering to dax (`offer`), and connecting to one (`connect`).

Changes are listed in [CHANGELOG.md](CHANGELOG.md). Development is in
[CONTRIBUTING.md](CONTRIBUTING.md).
