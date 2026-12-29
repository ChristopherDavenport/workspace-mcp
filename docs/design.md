# workspace-mcp design: the offering, its handshake and its client

This is the build plan for stage 1 of dax's workspace offering proposal
(`docs/plans/proposals/workspace-offering.md` in dax, PR #285). Stage 1
moves dax's executor (`internal/executor`) here as two packages, `offer`
and `connect`, with tool-set identity in place of dax's extension names,
and switches dax to them. The place statement, served as the resource
`workspace:///place`, was stage 2. It is built on the stage 1 packages and
is described in [The place statement](#the-place-statement) below, not in
the stage 1 plan above.

## Packages

- `tools` (built): the standard tools.
- `toolset`: what a set of tools is, apart from any harness.
  - `Env` is what a set is built for: `Workspace` (an agentworkspace
    `Workspace`), `Files` (`*tools.Files`), `MaxReadBytes`, `Served` (the
    tools are served over MCP to a client in another process) and
    `NoTasks` (the connection takes no MCP Tasks, as over HTTP, so the
    background tool offers `list`, `output`, `wait` and `stop` too). These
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
  It builds `tools.BuiltinsWith` with `WithoutTasks` when `NoTasks` (the
  background tool offers every action, not `start` alone), and
  the harness's `Env.Process` options, and its read-only list is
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
- `command`: the command as a package. `serve` serves a directory's
  standard set, or a program's own sets, over stdio; `box` serves a box.
- `cmd/workspace-mcp`: `command`, beside the tools as a command line.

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

## The place statement

The place statement is agentworkspace's RFC 0001 §13 description of the
place where a workspace's tools act: its isolation, network, files,
secrets, limits, ecosystems, toolchains and notes, each member carrying
its source. The types, the members and the merge (`workspace.Place`,
`MergePlace`) are agentworkspace's. This module serves the statement, reads
it and renders it. The `place` package holds the three sources this module
computes, and `offer` and `connect` serve and read the statement.

### The resource and the instructions

An offering serves the statement as the MCP resource `workspace:///place`
(`workspace.PlaceURI`), with MIME type `application/json` and the statement
as its JSON text. The server's MCP instructions are the text `place.Render`
gives the same statement, so a client shows every model the same words.
A server serves neither when the statement says nothing: no resource and no
instructions. The statement is computed once, when the server is built, and
a server that is refused its made part does not start.

`connect.Remote.Place` reads the resource. It returns nil when the server
lists no place resource. The read is bounded to 256 KiB of text and the
resource listing to 64 pages, since the server is not trusted to keep either
short.

### The three sources

- **Made**: the part the harness builds the place with. `offer.ServeOptions.Place`
  takes it, and it must pass `Validate` and `place.CheckMade`, or the server
  is refused: every member and list item in it is made, and it has no
  toolchains, since an observed or declared item is the place's own word.
  `serve` reads it from a file given as `--place`, which must lie outside
  `--dir`, where the tools could rewrite it for the next start.
- **Declared**: `place.Declared` reads the ecosystems a local project
  declares. It asks the project's root only whether each ecosystem's detect
  names are regular files there (`Recognise`, `Lstat`), and opens none. A
  shipped ecosystem carries, as its `Detected`, the detect name that named
  it. Only a local workspace has a directory this process can read, so a
  remote workspace declares nothing here.
- **Observed**: `place.Observe` runs each ecosystem's version command to
  find the toolchains on the place's path. `offer.ServeOptions.Observe`
  turns on the declared and observed parts, and `Ecosystems` names the
  ecosystems considered (nil is the ecosystem defaults).

`place.Statement` builds the whole statement: it checks the made part, adds
the declared and observed parts when asked, and joins them with
`workspace.MergePlace`. `offer` uses it, and so can a harness that runs its
sets in process and has no server. `workspace.MergePlace` joins the made part and the other two. The made
members come from the made part alone, and the declared and observed items
sit beside them.

### The fixed renderer

`place.Render` is the only renderer. It writes a heading line, then one line
per member present, in the RFC's order, each naming its source in brackets.
An absent member gets no line, and a statement with no members renders as
nothing. Every text a project or the place wrote (a note, a version, a
name) is made one line: control and format characters and runs of white
space become single spaces, invalid UTF-8 becomes the replacement character,
brackets become parentheses, so a text cannot pass for a source label, and
the text is capped at 200 bytes at a character's end. So nothing in a
statement can add a line to the model's instructions. Each list shows at
most 20 items and then says how many more it leaves out. A text over 8 KiB
keeps the lines that fit, skipping a line that would take it past the cap
rather than stopping there, and says once that some of the statement is left
out, so a server's statement cannot fill a prompt. An ecosystem shows the
names of the variables it sets, never their values. A toolchain is named
after its program, the first word of its version command. The same statement
renders the same text in every program that uses the package.

### The trust rule

Only a made statement from the party that built the place may relax policy
(RFC 0001 §13, Trust). This module relaxes none. The made part reaches it
from the harness that built the place, or from the maker's own file given to
`serve --place`. Anything that arrives over the wire informs the model and
nothing else, and the place resource is one of those: it is written inside
the place, so its source labels are the place's own word. `Remote.Place`
returns what the server sent, unvalidated and unfiltered. A reader that acts
on a made member takes it from its own maker's statement through
`MergePlace`, which keeps only what the maker may vouch for, and never from
what a server sent.

### What Observe runs, and why from `/`

Each version command runs through the workspace's `Exec` as

	/bin/sh -c 'cd / && exec "$@"' sh <argv...>

The shell is named by its absolute path, so no `PATH` lookup finds a shell
the workspace holds. The command starts in `/`. A project's own pins, such as
a `go.mod` toolchain line, `rust-toolchain.toml`, `.nvmrc` or corepack, are
read from the project's directory, and `/` is not one. A pin therefore cannot
make the probe download a toolchain or run project code.

The probe's `PATH` is the workspace's own `PATH` with each entry dropped that
is relative, that lies inside the workspace's root as its path reads or as its
symbolic links resolve, or that holds one of the probed programs as a symbolic
link which resolves inside the root. The probed programs are the program of
each version command, which has no separator in it, with `env`, `node` and
`sh` added, since the probe's shell and the version commands run them by name.
A whole directory is dropped for one such link, so a program the workspace
holds, such as an activated virtual environment's `bin/go` reached through a
link from a directory outside it, does not run when the workspace is observed.

The probe's `LD_LIBRARY_PATH` and `DYLD_LIBRARY_PATH` are the workspace's own,
with each entry dropped that is empty, relative or inside the root, and each
is set empty when none is left. The probe always sets `LD_PRELOAD` and
`DYLD_INSERT_LIBRARIES` empty, so no preload the workspace names is loaded, and
an ecosystem's offline variables cannot name any of these four. The probe
also gets the ecosystem's offline variables, with `{home}` expanded to the
workspace's `HOME`, and a variable whose `{home}` cannot be expanded is left
out. A workspace with no `PATH`, no root, or no `PATH` entry left after the
filter gets no observation at all.

The links are resolved on this machine, so the filter holds for a local
workspace. A remote or container workspace's links are not resolved where
they are, and the filter gives no guarantee for its entries.

Each command has five seconds, and all of them fifteen together. A command
that fails, exits non-zero, times out or is missing leaves its toolchain out,
with no error. Its version is the first line of its standard output, made one
line and capped as `Render` caps text. `Observe` runs only the ecosystems' own
version commands and nothing else, and it works for any workspace, since it
goes through `Exec`.
