# workspace-mcp design: the offering, its handshake and its client

This is the build plan for stage 1 of dax's workspace offering proposal
(`docs/plans/proposals/workspace-offering.md` in dax, PR #285). Stage 1
moves dax's executor (`internal/executor`) here as two packages, `offer`
and `connect`, with tool-set identity in place of dax's extension names,
and switches dax to them. The place resource is stage 2 and is not part
of this plan.

## Packages

- `tools` (built): the standard tools.
- `toolset`: what a set of tools is, apart from any harness.
  - `Env` is what a set is built for: `Workspace` (an agentworkspace
    `Workspace`), `Files` (`*tools.Files`), `MaxReadBytes`, `Served` (the
    tools are served over MCP to a client in another process) and
    `NoTasks` (the connection takes no MCP Tasks, as over HTTP). These
    are the fields of dax's `extension.ToolEnv` the executor sets.
  - `Set` is `ID` (such as `workspace-mcp/standard`), `Version` (such as
    `1`), `Tools []agenttool.Tool` in order, and `ReadOnly []string`.
  - `Builder` is `func(Env) (Set, error)`. The server builds each
    session's sets with the session's `Env`, as `build` builds the tools
    per session today.
  - `toolset` imports `tools` only for `*tools.Files`; `tools` never
    imports `toolset`.
- The standard set's builder is `toolset.Standard`, so `tools` stays
  free of `toolset`, with
  `StandardID = "workspace-mcp/standard"` and `StandardVersion = "1"`.
  It builds `tools.BuiltinsWith` with the options dax's coding extension
  passes today (`ext/coding/coding.go:68-89`: `WithoutTaskOutput` when
  `Served`, `WithoutTasks` when `NoTasks`), and its read-only list is
  `read, glob, grep, ls, bash` (`tools.ReadOnly`).
- `handshake`: the capability, standard library and
  `agentworkspace/mcpworkspace/wire` only, so a relay can name it.
  - `Key = "io.github.christopherdavenport.workspace/offering"`,
    `Version = 1`. `OldKey = "io.github.christopherdavenport.dax/executor"`,
    the key of dax's executor before the move, which `connect` recognises
    to refuse with a message naming the version to upgrade.
  - `Offering` (the server's capability): `Version`, `Descriptor`
    (`Kind`, `Ref`, `Host`, `Instance`, `Root`), `Project`, `Sets
    []SetID` (`ID`, `Version`; replaces `Extensions []string`), `Tools
    []Tool` (`Name`, `Set` (replaces `Extension`), `ReadOnly`, `Facts`,
    `Strict`), `Files` (`URITemplate`), `Start *wire.Bounds`, `Servers`,
    `MaxReadBytes`, and `Box json.RawMessage` (until dax's relay goes).
    JSON names: those of today's capability, with `extension` becoming
    `set` and `extensions` becoming `sets`.
  - `Asked` (the client's capability): `MaxReadBytes`, `Box`.
  - Helpers to put either in, and read either from, an initialize
    result or request's experimental capabilities, as `withCapability`
    and `askedOf` do today.
- `offer`: the server, from dax's `serve.go`, `http.go`, the server side
  of `files.go` and the server side of tasks.
  - `NewServer(ws, Options)` where `Options` carries the `Sets
    []toolset.Builder` (the standard set first, by convention), the
    `Project`, the `Descriptor` parts it cannot derive, `Processes bool`
    (serve mcpworkspace's process and server methods; off by default:
    the process extension is optional), the task options and the read
    limit. `Server.Run(ctx, transport)` and `Handler` for HTTP, as today.
  - Tools carry their set in `_meta` under
    `io.github.christopherdavenport.workspace/set` as `{"id", "version"}`
    as well as in the capability.
  - Two sets may not offer one tool name; the server refuses to start.
- `connect`: the client, from `remote.go`, `process.go` (with `Exec`),
  `tasks.go`, `set.go`, `executor.go` (the `Executor` seam, `InProcess`)
  and the client side of `files.go`.
  - `Remote.Sets() []handshake.SetID` replaces `Extensions()`; each
    bound tool's record names its `Set` (an ID) in place of
    `Extension`.
  - `InProcess(env toolset.Env, sets ...toolset.Builder)` binds the
    same sets over a local workspace with no wire.
  - `connect` keeps a client-side `DefaultMaxRead` constant equal to
    `tools.DefaultMaxRead` (a test pins them equal) only if importing
    `tools` would pull a dependency `connect` otherwise lacks; it may
    import `tools` if not.
  - A server whose capability is `OldKey` is refused: "an executor from
    dax before workspace-mcp; upgrade it". A server with neither key is
    refused as today.
- `cmd/workspace-mcp`: serves a directory's standard set over stdio,
  `workspace-mcp serve [--dir D] [--processes]`.

## Dependencies

New requires: `agenttool/mcpclient`, `agenttool/mcpserver`,
`agentworkspace/mcpworkspace` (and its `wire`), the MCP Go SDK, and
`agentturn` directly (`set.go`'s binding). `make deps` and AGENTS.md
change with them.

## In dax, after the switch

- `internal/executor` goes; dax imports `offer`, `connect`, `toolset`
  and `handshake`.
- Each dax extension with `Tools` is a `toolset.Builder`: dax-coding is
  `toolset.Standard`; any other is ID `dax/<extension name>`, version
  `1`, built by calling its `Tools(extension.ToolEnv{...})` from the
  `toolset.Env`. The session pairs a bound tool to the extension whose
  set ID it carries, for rules, matchers, renderers and read-only lists.
- A tool of a set no extension of the session claims is bound under a
  prefixed name, `<prefix>__<tool>`, where the prefix is the set ID with
  every character outside `[a-zA-Z0-9_-]` replaced by `_`, and no rule
  allows it unless one names it, so it is asked about.
- `box.go`'s use of the capability key moves to `handshake.Key`.
- The stamp field changes from `dax_stamp` to `stamp` (a `Changed:` line).
- `tool` becomes aliases of `workspace-mcp/tools` where dax still names
  it, and dax's copy of the tools goes.
