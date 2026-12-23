# The box offering: a made place as one MCP server

Status: parts 1 to 5 built (workspace-mcp v0.0.3 to v0.0.5, dax v0.0.78
and v0.0.79). Stage 4, at the end, is a proposal (2026-12-15).

## What it is

A workspace is a set of tools. A box workspace is one MCP server, package
`box`, whose session owns at most one place: a container that
agentworkspace's place maker makes over a directory. The server offers:

- **Lifecycle tools** (set `workspace-mcp/place`, version 4): `make`,
  `return`, `abandon`, `status` and `discards`. None takes a place
  id: the session's place is the place.
- **The standard tools, relayed into the place**: the sets the place's own
  offering serves (read, write, edit, glob, grep, ls, bash, background),
  with the same names, descriptions and schemas. Each call, facts claim and
  task goes to the place's offering, so a tool runs, and its claim reads,
  where it acts.
- **Tools for an agent with no network** (set `workspace-mcp/fetch`,
  version 1): `fetch`, the maker's fetch for the session's place.
- **Language servers** (set `workspace-mcp/language`, when the config names
  them): relayed from the place like the standard set; the place's program runs
  the servers inside the place, and the config is the consent.
- **Places by id** (set `workspace-mcp/places`, for a harness: `derive`,
  `reopen`, `bring`, `land`, `drop`, `derived`, `sweep`): a session may get its
  place from a snapshot of another session's, or reopen one at rest. No place
  belongs to another session or place; a derived place's work waits until it is
  brought or landed. See the README's "Derived places".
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
  not settle it; a later run's does. The box sweeps no place at start: the
  places' state directory is shared by every program of the user that makes
  checkouts, and recovering a dead run's place can take as long as a return,
  so it is the harness's to ask for. At start the box removes only what a
  dead box's units left (D2).

**One holder for a persistent place.** Across processes the maker's lock
already refuses a second holder (`ErrLocked`). Within one process the
server keeps a hold per location: a second session's `make` of a held
persistent place is refused, in words that name no location and no session.

**Places.** The same map holds each session's place id, from the moment the
session has the place until its return or abandon succeeded or its end settled
it. An id is 12 lowercase hex digits (the tools that take one check it) and a
location is an absolute path, so the two never collide. `reopen`, `drop`,
`bring` and `land` claim the id before the maker is called, since the maker's
`Drop` and `Rest` do not ask who holds a place; `derive` needs its source
held. A derived or reopened place rests at its session's end.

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

## Stage 4: a remote over ssh, servers through a workspace, the old host gone

Status: agreed, 2026-12-15, on workspace-mcp v0.0.5 and dax v0.0.79.
Part 1 is released (agentworkspace v0.0.17). Part 3 (workspace-mcp's A, B,
D1 and D2) is built and not released.

### Decided

- **No docker over ssh.** dax's remote box host (`box.host: ssh://`,
  `--box-host ssh://`: dax over ssh making containers on another machine)
  is dropped. A remote machine is a **workspace with tools**: the standard
  tools acting in a directory there, served by workspace-mcp over an ssh
  connection. A container stays a local box.
- **workspace-mcp owns the remote, not dax's executor.** The ssh dialer,
  the copy of the program and the serving end are workspace-mcp code. dax
  links workspace-mcp as a library, so dax has no program barrier. Where a
  process is needed on the far side, dax itself can be that program
  (`dax workspace-mcp …`). workspace-mcp's own binary does the same for
  any other client.
- **MCP servers on both sides.** The harness keeps its own servers (the
  user's config, `"in": "host"`, `--servers-workspace`). A workspace
  offers its own: the standard tools, custom tool sets, and MCP servers
  reachable through it. A workspace's servers are offered for **direct MCP
  interaction**, a full MCP connection (tools, resources, prompts,
  notifications, elicitation, tasks) carried through workspace-mcp. They
  are not flattened into relayed tools.
- **Clashes are labelled.** Only the clashing name is renamed, and the
  label says where the server came from.
- **General MCP server rules.** A workspace's servers are admitted as
  project servers are, by trust of the exact set. They start at first use,
  and their tools are deferred like skills and `tool_search`.

### What already exists

- agentworkspace: `ServerProvider` and `Offer` (secrets named on the
  offer, an `OutputFilter`, failing closed without one). mcpworkspace
  carries `servers.list` and `servers.start` over a connection, and
  `ServerTransport` is an MCP transport to a server started there. One
  server keeps one interface over every wire.
- workspace-mcp `offer`: it serves the server methods when the workspace
  is a `ServerProvider` and `--processes` is on (offer/serve.go:272-275).
  `serve` has no way to declare a server yet.
- dax: a session connects its workspace's offered servers
  (`offeredServers`, agent/agent.go:1257) and a servers workspace's
  servers (agent.go:1283), with no trust. It connects them at open and
  defers their tools by size (`mcpdefer.go`). A clash fails the session
  (agent.go:1313, 1405) because `box.confine` claims a unit's tools by
  name (confine.go:371).

What is missing:

- A remote dialer.
- A way to declare a workspace's servers.
- A container that runs a unit with its secrets kept out of docker's
  argv. Today `container.Config.Env` becomes `-e NAME=value`
  (container/argv.go:181). The host being deleted passed the name only.
- Trust for offered servers.
- A lazy start. agentkit's `tool_search` lists held tools, and a server
  that has not started has none (toolsearch.go:56, 616).
  `AddMCPTransport` starts eagerly.
- Labels.

### Parts and repositories

**1. agentworkspace: a unit runs in a container.**

- A `Starter` over `container`'s lifecycle (already in its Planned list):
  `container.NewStarter(ctx, cfg, opts...)`.
- One container per started process. Ending the process ends everything
  it started, and the image needs no shell.
- `Config.SecretEnv` names the secret variables. `Offer` hands the starter
  a `Command.Env` holding `NAME=value` for each secret
  (servers.go:158-185). An entry so named is passed as `-e NAME`, with its
  value in the docker process's own environment, through an optional
  `EnvDocker` interface.
- The exported argv builders refuse a secret entry, so a value cannot get
  into argv through them.
- A value is never in argv. The container's environment is still visible
  to `docker inspect`, as any container's is.
- A test pins that no argv the starter builds (`docker run` included)
  holds a secret value.
- Conformance with `workspacetest.RunStarter`.

**2. agentkit: servers that start at first use.**

- A deferred server source: a name, a description and a start func. Until
  it is started, `tool_search` lists the server as one entry (its name and
  description), not as tools.
- Loading `mcp__<name>` (or any of its tool names, once known) starts the
  server through the same path as `AddMCPTransport`. The load then
  continues as a load of its tools, all of them or the ones asked for.
- Resume: a seeded name under a deferred server's prefix starts that
  server before the conversation's first request, so the request offers
  what the last one did (`ToolSearchSeed` today keeps such a name and
  offers nothing).
- MCP instructions arrive at start. A deferred server is labelled by name
  in `WithTrustedMCPInstructions` and in `deferred(source, …)`, since
  lazy starts change the order. Eager servers keep their position labels.
  The changelog says so (`Changed:`).
- A server that fails to start on resume, or whose tools changed, lets
  the first request go out without them. The product is told (an error
  from the start func), so it can warn and record it.
- The cache prefix changes at a start: the listing entry goes and the
  tools come. This is accepted, the same cost as any load.
- `docs/manual.md` line and `TestTheManualPathIsTheSamePath` per the kit's
  rule.

**3. workspace-mcp v0.0.6.**

*A. The command as a package.*

- `serve`, `box`, `box egress` and `export-skill` move into an exported
  package `command`: `command.Main(ctx, args, Stdio, Options) int`.
  `Options` holds the name, the version and the sets.
- `cmd/workspace-mcp` becomes a short wrapper.
- `AGENTS.md` (layout, module) says that linking `command` brings in the
  docker code (`box`, `checkout`, `container`).
- `serve` gains:
  - `--kind`, `--host`, `--instance`, `--project` and `--ref`, which build
    the descriptor `offer.ServeOptions` takes. `--host` is a host name or
    ssh alias, never `user@`, since it lands in session files a program
    may publish.
  - `--pass-env NAME` (repeated). The help and README say that a passed
    variable reaches every command the model runs, so it is for
    non-secrets.
  - `--place-json`, the place statement inline. `serve` takes it as a file
    (`--place`) where `dax execute` takes it inline, and the box place's
    command passes it inline.
- `serve` still has no `--listen`. dax's `executor.url` relies on
  `dax execute --listen`. It comes with the later HTTP work, so
  `dax execute` stays (part C).

*B. `connect`: an ssh dialer with provisioning.*

- `connect.ParseSSH("ssh://[user@]host[:port]/path")`:
  - It refuses a user or host that starts with `-` or holds whitespace or
    control characters, a non-numeric port, and a path holding `'`, `!`,
    a newline, NUL or a control character.
  - `/~/` means under the remote's home, resolved from the probe's
    `$HOME`, never by a remote expansion.
  - Extra ssh settings (`-i`, `ProxyJump`, `-F`) go in `~/.ssh/config`
    under an alias. The URL carries none.
- `connect.SSH(target, Provision) Dialer` runs:

  `ssh -T -o BatchMode=yes -o ServerAliveInterval=15 -o ForwardAgent=no -o ForwardX11=no -o ClearAllForwardings=yes -o RequestTTY=no -o RemoteCommand=none -o ControlMaster=no [-p port] -- [user@]host '<cmd>'`

  - Arguments are passed as `--flag=value`, single-quoted by a helper in
    `connect`. The path rules above keep the quoting valid in any login
    shell.
  - The local ssh process gets a minimal environment: `HOME`, `PATH`,
    `SSH_AUTH_SOCK`, `USER`, the locale, and the variables the caller
    adds (dax: a user-config list, for a `ProxyCommand` or a cloud
    profile). It never gets the harness's credentials otherwise.
  - Host keys and auth are ssh's own. An unknown host fails, with a
    message to ssh to it once.
  - Standard error is kept, bounded, for the error message.
  - Before the handshake, leading lines that are not JSON-RPC (a login
    shell's output) are skipped up to a bound. Past the bound, the error
    names the noise.
- `Provision` names a local program file, its version, and the command
  prefix (`workspace-mcp`, or `dax workspace-mcp`). At the first dial,
  and again whenever a redial finds the chosen program gone:
  1. A probe: `uname -sm`, `$HOME`, `command -v <name>`, and which of
     `sha256sum` or `shasum -a 256` exists. Its output sits between
     markers, so a login shell's output is ignored.
     - `uname` maps to GOOS/GOARCH: `Linux`→linux, `Darwin`→darwin,
       `x86_64`→amd64, `aarch64`/`arm64`→arm64.
     - The local file's platform comes from the caller (its own
       `runtime.GOOS/GOARCH` for its own binary), or from the file's
       header when that is given instead.
  2. The cache `~/.cache/workspace-mcp/` must be a directory, not a
     symlink, owned by the user and not group- or world-writable. If it
     is not, refuse, and make it `0700` when it is absent. If it holds
     `<name>-<version>-<sha12>` with a matching full SHA-256, use it.
  3. Otherwise, if the platforms match, run one `&&` chain under
     `umask 077`:
     - `mktemp` in the cache directory;
     - `cat` the file over the same ssh;
     - check the temp file's full SHA-256;
     - `chmod 0700`;
     - `mv` it into place.

     Nothing unverified is run.
  4. Otherwise, use a program of the same version on the remote's PATH,
     checked with `--version`.
  5. Otherwise refuse, naming the remote's platform and how to install a
     program for it. A Mac harness and a Linux remote end here unless the
     remote has one. Building one there is left for later.

  A development build (`(devel)`) is named by its checksum alone, and the
  handshake check compares checksums, not versions.
- The command run there:

  `<prog> [prefix] serve --dir=<path> --processes --kind=local --host=<alias> [--project=…] [--pass-env=…] [--servers=<file>]`

  - `--project` and `--pass-env` come from the caller.
  - `--servers` is given only when the remote has a servers file at the
    fixed default `~/.config/workspace-mcp/servers.json`, which the probe
    looks for. `serve` itself checks it on read: outside `--dir`, owned
    by the user, not group- or world-writable, not a symlink.
- Tests:
  - A fake `ssh` on PATH that runs the command locally, for parsing,
    refusals, quoting, the ladder and a redial after the cache is
    emptied.
  - An opt-in test against a localhost sshd, behind a build tag.

*D1. Declared servers, generic.*

- `serve --servers <file>`:
  - The file must lie outside `--dir`, checked with `within` as `--place`
    is, so the model's `write` cannot change it.
  - It is refused without `--processes`, which the server methods need.
  - Each entry has a name, description, command, args and env (literal,
    not secret, not filtered).
  - It is decoded strictly (unknown fields refused).
- `serve` refuses a server with secrets: a `secrets` key gets an error
  saying to use a box unit. Its client can run commands and write in the
  same workspace, so per agentworkspace's rule it may offer only servers
  without secrets.
- The servers are added by a wrapper that embeds the `Local` workspace and
  adds `Servers` and `StartServer` from an `Offering`. The tools still see
  `ReadRooted`, `Real` and `FollowLinks`.
- The handshake carries a digest of the full declaration (commands, args,
  env names) in `handshake.Offering`, so a client can trust the exact set,
  not the listing alone.
- Custom tool sets need no third mechanism:
  - A program that links `command` serves its own sets in process (dax's;
    anyone's `Options.Sets`).
  - A declared server is a set too, and a toolbundle program's `mcp`
    command is the shape to write one in.

*D2. The box's units.*

- A box config `servers` member declares units: image (pinned), command,
  network (none, or an allow-list through an egress proxy), and secret
  names. A secret needs an allow-list.
- Each unit runs in its own container through part 1's starter. It has no
  mount of the place and no route to another unit or to the place, and it
  starts at `servers.start` and ends with the session. What a box that died
  left of its units is removed by the next box at its start.
- Secret values are given by the caller (`Options`), not read by the
  library from its environment. `workspace-mcp box` reads the named
  variables, and dax passes them under its own rules (the model's key is
  never one).
- The filter is agentredact's `secrets`, which is added to workspace-mcp's
  allowed dependencies and `make deps`.
- Tests pin that no process method or file of the session reaches a
  unit's container, and that a unit has no network route to the place or
  to another unit.
- Units are defined in the user's own config only. A project may narrow
  them (`box.mcp`), never add one.
- Each unit's statement (runtime, internet, files, secrets) is a box
  resource, `workspace:///servers/<name>`. It is trusted as the place
  statement is: only on dax's in-process connection (`TrustPlace`). An
  out-of-process `workspace-mcp box` over stdio is not trusted, so
  confinement is claimed only on the in-process path.

**4. dax.**

*C. The remote workspace and the box switch.*

- A hidden `dax workspace-mcp …` calls `command.Main` with
  `agent.ServedSets`.
- The box place's offering becomes `dax workspace-mcp serve …`. The egress
  sidecar becomes `dax workspace-mcp box egress` (`boxplace.go:72`).
  `dax execute` stays as a hidden alias until `workspace-mcp serve` has
  HTTP, which may be more than one release. Two gaps keep it:
  - `serve` has no `--listen`, which dax's `executor.url` relies on
    (`dax execute --listen`). It comes with the later HTTP work.
  - `serve` takes the place statement as a file (`--place`) where
    `dax execute` takes it inline (`--place-json`). `serve` gains
    `--place-json` in v0.0.6, since the box place's command passes it
    inline.
- `--workspace ssh://user@host/path` is the spelling, `/~/` for the
  remote's home and other ssh settings in `~/.ssh/config`:
  - The `workspace` config field is user config only. A project's
    `.dax/config.json` may not set it.
  - It dials through `connect.SSH`, with dax's own binary as the
    provision, and records kind `local` with the host alias.
- `box.host: ssh://…` and `--box-host ssh://…` are refused with a pointer
  to `--workspace ssh://`.
- Live check: a remote over ssh to localhost, and the box place on the new
  offering.

*D3. Admission, first use, labels, confinement.*

- **Trust.** A workspace's servers whose declaration dax did not read from
  the user's own config are admitted as project servers are:
  - `~/.dax/mcp-trust.json` holds the trust, keyed by the workspace's
    descriptor (kind, host, ref, root) and the handshake's declaration
    digest;
  - `--trust-mcp` admits;
  - otherwise warn and drop;
  - a changed declaration asks again.

  A box's units are the user's own config.

  The digest detects a changed declaration on an honest remote. It does
  not protect against a hostile one, which can say anything.

  The servers workspace falls under the same rule, which is a change
  (today naming it admits all its servers):
  - It is agentworkspace `remote`, with no declaration digest, so its key
    hashes the listing (names, descriptions, secrets flag). That is
    weaker: a changed command under the same name does not ask again.
  - An unattended `-p` run then drops its servers unless they are
    trusted or `--trust-mcp` is given.

  Admission is the permission decision for a start. A lazy start through
  `tool_search` (read-only, allowed) asks nothing more, a unit with
  secrets included.
- **First use.** Offered servers go through part 2's deferred source.
  `deferMCP` treats an unstarted server as deferred, so the size rule
  applies only after it starts. `heldTool`, and a sub-agent's `tools`
  list naming a tool of an unstarted server, start it first. Resume starts
  the servers that `s.loadedTools()` names before the first request. If
  one was dropped by admission, fails to start, or its tools changed, the
  request goes out without them, and dax warns and records an entry.
- **Labels.**
  - Every clash check runs on final names. The user's own config keeps its
    names.
  - An offered server that clashes becomes `<name>-<label>`. The label is
    `ws` for the session's workspace's servers, and the servers
    workspace's name for its servers.
  - If the labelled name is still taken, or fails
    `workspace.ValidServerName` (a config name with an underscore, or
    over 32 characters), the session refuses, naming both servers.
  - On resume, a newly offered server that takes a name already in the
    recorded map is refused too.
  - The final name is what reaches `s.offered`, `s.reserved`, `AddMCP`,
    the editor, `collidesWithOffered` and confinement.
  - The header records a map from declared name to final name for every
    offered server. Resume applies the recorded name even when the clash
    is gone, since the recorded tools in force use it, and refuses when
    the recorded name now clashes.
- **Confinement.**
  - `box.confine` keys units by their final session name and reads each
    unit's envelope from part D2's statement resource.
  - On the place path, `--box-confine` gets its box statement from there.
    Today it is inert (`Box` stays nil), which fails safe.
  - `box.confine: workspace` claims the workspace's tools on the place path
    from the mode's own protection (a clone or rw place made by the
    maker). Today it needs the old host's `Guard` to be `GuardOn` (dax
    `agent/confine.go:292`).
  - A test pins a user server and a unit of one name: the user's tools are
    not claimed as the unit's, and the unit's stay confined.
- `boxplace.Plan` stops refusing units (`boxplace.go:65`) and maps them to
  the box's `servers`.

*E. The old host deleted* (a PR after C and D3 are merged, in the same dax
release or the next; D2 is already released by then, as workspace-mcp
v0.0.6, since E removes the only other unit path):

- The config and image types that `internal/config` and
  `internal/boxplace` take from `internal/box` move into
  `internal/boxplace`. These are the host config, `Request`, `Resolve`,
  `PrepareImage`, `CheckMounts`, `HasUnits`, `Tighten` and the
  validation.
- The old guard goes (`internal/box` `guard.go`, `box.guard`, `GuardOn`).
  The place path keeps no separate guard. agentworkspace's rw mode has its
  own protection (`docs/checkout.md`, "rw mode"): the place gets its own
  git directory mounted over `.git`, with hooks and fsmonitor off;
  configured hook and include paths are mounted read-only; the return
  checks each git directory's identity before host git runs, and disables
  any git entry the plan did not record.
- `dax box up` is dropped. It only makes an old-host box and prints an
  `--executor` command for it.
- `dax box status`, `ls` and `down` are rebuilt on the maker.
- Deleted: `internal/box`'s host, relay, launcher, units, unit process,
  proxy, serve and ssh, plus `boxPath` in root `box.go`, and their tests.

### Release order

1. agentworkspace: the container starter and secret names (part 1).
2. agentkit: the deferred server source (part 2).
3. workspace-mcp v0.0.6: A, B, D1 and D2.
4. dax: C, D3 and E, as PRs on one release, or C first as its own
   release. E is merged after C and D3, in the same release or the next;
   D2 is released by then (item 3).

Size: more than three times this session's batch. Parts 2, D2 and D3 are
the large ones.

### Settled

Answered 2026-12-15:

1. rw mode keeps no separate guard. Its own protection covers the place
   path (part E), and `box.confine: workspace` claims from it (D3).
2. `dax box up` is dropped (part E).
3. The spelling is `--workspace ssh://user@host/path`, `/~/` for the
   remote's home, other ssh settings in `~/.ssh/config`.
4. A started server runs until the session ends. Stopping an idle one
   would lose its state; an idle limit is left for later.
5. `dax execute` stays as a hidden alias until `workspace-mcp serve` has
   HTTP, which may be more than one release (part C).
6. Both behaviour changes are accepted. The servers workspace's servers
   need trust, keyed by a hash of the listing, so an unattended `-p` run
   drops them unless trusted, and the warning names `--trust-mcp`. Loading
   a server through `tool_search` asks nothing beyond admission, a unit
   with secrets included.

Settled in review: a server the workspace says has no network and no
files does not skip trust. The declaration is the workspace's own word.

## Left for later

- Serving a box over HTTP (`offer.Handler`'s session per initialize).
- A box whose place's offering serves sets the server was not given (a
  listing read at `make` with `list_changed`).
- Servers the place's own offering declares, relayed by the box beside its
  units.
- A remote with no program for its platform (building one there).
- An idle limit for a started server (stopping it when idle loses its
  state).
