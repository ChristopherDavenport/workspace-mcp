# The box offering: a made place as one MCP server

Status: proposal, 2026-12-15. Builds on what workspace-mcp v0.0.2,
agentworkspace v0.0.16 and dax v0.0.77 ship.

## What it is

A workspace is a set of tools. A box workspace is one MCP server, package
`box`, whose session owns at most one place: a container that
agentworkspace's place maker makes over a directory. The server offers:

- **Lifecycle tools** (set `workspace-mcp/place`, version 1): `make`,
  `return`, `abandon`, `status`, `discards` and `sweep`. None takes a place
  id: the session's place is the place.
- **The standard tools, relayed into the place**: the sets the place's own
  offering serves (read, write, edit, glob, grep, ls, bash, background),
  with the same names, descriptions and schemas. Each call, facts claim and
  task goes to the place's offering, so a tool runs, and its claim reads,
  where it acts.
- **Tools for an agent with no network** (set `workspace-mcp/fetch`,
  version 1): `fetch`, the maker's fetch for the session's place.
- **Context**: the place statement as the resource `workspace:///place`,
  and the process methods and files resource of the place, relayed. A skill
  (`workspace-mcp box export-skill`) tells a client with no harness support
  how to drive it: make, work, return.

A harness with support (dax) connects in process, calls `make` at the
start and `return` at the end, and hides the lifecycle set from the model.
A client with no support uses the tools and the skill directly.

## How it is built: composition, no JSON-RPC proxy

workspace-mcp already holds both halves of a relay. `internal/bind` turns
an offering's tools into agenttool tools whose `Call`, facts claim and
tasks go through an `Executor` (`connect.Remote` is one), and `offer`
serves agenttool tools. So:

1. `box.Server` serves each MCP session (`Connect(ctx, transport)`) on an
   `offer.Server` of its own, built for that session. One place per
   session falls out of it.
2. The session's sets are:
   - the lifecycle set and the fetch set, bound to the session;
   - for each set of the place's offering, a relayed set: the same tool
     definitions, built once from the program's builders
     (`Options.Sets`, the same builders the place's offering serves),
     whose tools are `bind` adapters over the session's **lazy executor**.
     Before `make`, a call or claim through it fails with
     "no place: call make first". After `make` it is the place's
     `connect.Remote`.
3. The session's workspace (for `offer`'s files resource and process
   methods) is a lazy view too: before `make` every method fails the same
   way. After it, files and process starts go to the place's offering
   (`connect.Remote`'s `Start`, `Exec` and files).
4. The place statement is read when asked for (a new
   `offer.ServeOptions.Statement` func): before `make`, none; after it,
   `workspace.MergePlace(made.Place, observed)`. The made part is the
   maker's, which this process trusts. Only the observed and declared
   members (toolchains, ecosystems) come from the place's offering.
   That is the rule `MergePlace` already keeps.
5. The tool list is fixed for the session (`ListChanged: false`). After
   `make` connects to the place's offering, the server checks that the
   offering lists exactly the relayed tools. If not, `make` fails and
   abandons the place.

Stamps pass through unchanged. The client's decision stamps a call from the
claim that the place's offering made under its own key; the relay forwards
the arguments as they are, and the place's offering checks the stamp.

## The lifecycle

- `make {mode?, persistent?}`: `mode` is `clone` (the default) or `rw`.
  `persistent` keeps the place after the session. Location, image,
  runtime, limits, network and ecosystems are the server's
  (`Options.Request`; the network is the `workspace-mcp box` config's
  `network` field, and the ecosystems are detected from `--dir`); a client
  can choose only what `Options.Allow` permits (`rw`, `persistent`). With
  `persistent` it first looks for the location's running place
  (`Options.Persistent`) and takes it if it is free. Then it starts the
  place's offering (`Options.ExecArgv` of `Options.Offer`), connects,
  checks the tools, and answers the place statement, the `Made` and
  `found`. `found` is true when make took the
  location's running persistent place (which keeps the image, mode and
  network it was made with) rather than making one. A second `make` in a
  session is refused.
- `return`: lands the work (clone: `workspace/<id>/<branch>` branches; rw:
  a fast-forward of the start branch where it can). It runs as a task and
  answers `Returned`. The place's offering is closed first.
- `abandon`: drops the work. `status` and `discards` read.
- `sweep`: the maker's `Sweep`, for the places a crashed session left. A
  harness calls it before `make`.
- When a session ends with a place that is neither returned, abandoned nor
  persistent, the server **returns** it, so work is never lost. A
  persistent place is left running and its hold is released. A return or
  abandon that failed is not tried again at the session's end: the place is
  left to the next `sweep`, and `Close` names it (a persistent place too). That
  sweep must come from a process that does not hold the place: a maker holds
  its place while its process lives, so a long-lived server's own sweep does
  not settle it; `workspace-mcp box` and dax sweep at start.

**One holder for a persistent place.** Across processes the maker's lock
already refuses a second holder (`ErrLocked`). Within one process the
server keeps a hold per location: a second session's `make` of a held
persistent place is refused, naming the hold.

## Options (package `box`)

```go
type Options struct {
    Name, Version string
    Maker     workspace.Maker
    // ExecArgv is the command line that runs argv in a made place
    // (checkout.DockerMaker.ExecArgv with Interactive).
    ExecArgv  func(ctx context.Context, id string, argv []string) ([]string, error)
    // Persistent finds the location's running persistent place
    // (checkout.DockerMaker.Persistent).
    Persistent func(ctx context.Context, location string) (workspace.Made, bool, error)
    Request   workspace.MakeRequest // the server's: location, image, ...
    Allow     Allow                 // what a client's make may choose: RW, Persistent
    Offer     func(workspace.Made) []string // the place's offering's argv in the place
    Sets      []toolset.Builder     // the sets the place's offering serves
}
```

The functions keep `box` free of `checkout` and docker. The command
(`workspace-mcp box`) and dax wire `checkout.DockerMaker` into them.

## Parts

1. **workspace-mcp `offer`**: `ServeOptions.Statement func(ctx)
   (*workspace.Place, error)`, read at each `resources/read` of
   `workspace:///place` instead of the statement computed at build. The
   instructions stay what they are (none when no statement is fixed).
   Tests.
2. **workspace-mcp `box`, the relay**: the lazy executor, the relayed
   sets, the lazy workspace (files and process starts), tests over an
   in-process place offering (`sdk.NewInMemoryTransports`, `offer` over a
   temp-dir `Local`) and a fake maker.
3. **workspace-mcp `box`, the lifecycle**: the place set (make, return,
   abandon, status, discards, sweep), the fetch set (fetch, reusing
   `maker`'s decode and claims), session end (return unless returned,
   abandoned or persistent), and holds. Tests with the fake maker.
4. **workspace-mcp command and skill**: `workspace-mcp box` serves a box
   over stdio, with a box config file (image, runtime, limits, network,
   allow) and the place's offering as `workspace-mcp serve` in the place.
   `export-skill` writes the box skill. README and CHANGELOG. A real-docker
   test behind the `docker` tag. Done: the network (`network.internet`,
   `network.allow`) and the ecosystems detected from `--dir`, with the
   fetch proxy always set and the hidden `box egress` as the sidecar's
   program.
5. **dax**: the local box path runs `box.Server` in process over
   in-memory transports, with the place's offering as `dax execute` and
   `agent.ServedSets` as its sets. dax calls `sweep` and `make` at start
   and `return` or `abandon` at end (`/return`, `/abandon`, the
   persistent lifetime), drops the `workspace-mcp/place` set from the
   model's tools, and trusts the in-process server's statement wholly
   (an executor option). Deleted: `ext/boxfetch`,
   `extension.BoxFetcher`, `BoxFetch`, `BoxFetchPlan`, `Env.BoxFetcher`,
   `agent.Options.Place` and `BoxFetcher`, and boxplace's `Open`, `Place`,
   `Argv`, `Return`, `Abandon`, `Fetch` and `Fetcher`. `boxplace.Plan`
   (config to maker options and request) and `Summary` stay. `fetch`
   reaches the model as a dax-coding tool from the fetch set, asked of the
   person by default, its claim naming the packages.

Parts 1 to 4 are one workspace-mcp PR (v0.0.3); part 5 is a dax PR on
that release.

## Left for later

- Serving a box over HTTP (`offer.Handler`'s session per initialize).
- MCP units, `dax box host` over ssh, and deleting the old box host
  (stage 4 of dax's workspace-offering plan).
- A box whose place's offering serves sets the server was not given (a
  listing read at `make` with `list_changed`).
