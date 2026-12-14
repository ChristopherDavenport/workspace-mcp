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
files := tools.NewFiles(ws, tools.WithStamp("dax_stamp", "Set by dax; leave it out"))
set := tools.Builtins(files, tools.DefaultMaxRead)
```

`WithStamp` names the field the harness sets on an allowed call; the
default is `stamp`. Environments for a local workspace's processes come
from `DefaultEnv` (or `ChildEnv`); the names a harness passes beyond the
built-in credential rules are the variadic `secrets`.

Still to come, per the workspace offering plan: serving the set as an MCP
offering (`offer`), and connecting to one (`connect`).

Changes are listed in [CHANGELOG.md](CHANGELOG.md). Development is in
[CONTRIBUTING.md](CONTRIBUTING.md).
