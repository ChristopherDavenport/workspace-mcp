# workspace-mcp

The standard workspace tools as a library: read, write, edit, glob, grep,
ls, bash and background, with their facts claims, bash's analyzer and
stamp, and their tests. They act through an `agentworkspace` Workspace, so
the same tools run on this machine, in a container or on a remote runtime.
The package was moved from dax's `tool` package; dax keeps its own copy
until it is switched to this one.

## Module

- Module path: `github.com/ChristopherDavenport/workspace-mcp`. Go 1.26.
- One module, no nested modules yet. The root package is `tools`.
- The module depends on `agenttool` (its `mcpclient` and `mcpserver`,
  which `connect` and `offer` speak MCP through), `agentworkspace` (its
  `mcpworkspace` and that package's `wire`, which `handshake` imports, and
  its root place types, `Place`, `MergePlace` and `PlaceURI`, with its
  `ecosystem` package and that package's `fetch`, which `place` uses),
  `agentpolicy`, `agentecosystem`'s root package (the shipped ecosystems and
  `Detect`, which `place`, `offer` and `command` use) and `lsp` package (the language server client,
  which `language` serves; it imports the standard library and agentworkspace
  alone), `openresponses`, `toolbundle` (with `agentskill` and
  `go.yaml.in/yaml/v3`, which it brings, for `bundle`), the MCP Go SDK
  (`github.com/modelcontextprotocol/go-sdk`), `mvdan.cc/sh/v3`'s `syntax`
  package (with the `fileutil` it imports; `tools/shell.go` reads a bash line
  outside the safe subset with it) and the standard library.
  `agentturn` is required directly, by `internal/bind`'s binding of sets to
  agenttool tools, which `connect` and `offer` share, and by `tools`, whose
  background tool names the task tools in its `tools/tasks`' words, and comes
  in through `agentpolicy` too. `command` also imports agentworkspace's
  `checkout` and `container` (the box command's docker maker and its egress proxy) and
  `compose` (the nested module that reads a services file), with `box` and `unit`. `unit`
  imports agentworkspace's root and `container`. `internal/redact` alone
  imports agentredact's `secrets`
  module (`github.com/ChristopherDavenport/agentredact/secrets`, which
  imports the standard library alone; no other part of agentredact is
  allowed), which filters what a secret-holding server or unit writes. The SDK's own
  requirements (`google/jsonschema-go`, `segmentio/asm` and
  `segmentio/encoding`, `yosida95/uritemplate/v3`, and the
  `golang.org/x` modules `oauth2`, `sync`, `sys/cpu` and `time`) are
  allowed as the SDK's dependencies and no further. `make deps` enforces
  it for the packages a build uses. The tests also import
  `agentworkspace/tunnel` (the tunnel helper in `tools/helpers_test.go`),
  a test-only require that `make deps` does not check.
- Nothing here imports a harness's packages. A harness depends on this
  module, never the reverse.

## Layout

- `tools`: the eight standard tools (`Read`, `Write`, `Edit`, `Glob`,
  `Grep`, `LS`, `Bash`, `Process`), `Builtins`, `BuiltinsWith` and
  `ReadOnly`; `Files`, a tool's view of a workspace, and `NewFiles`; the
  analyzer (`Analyzer`, `BashSubjects`,
  `PathSubjects`, `Check` in `check.go`, `plan.go`, `safebash.go`,
  `shell.go`); the stamp (`stamp.go`); the confinement a box may cover
  (`confine.go`); the environment a child gets (`env.go`); `read_output`
  (`readoutput.go`, not in `Builtins`); the git config check bash's
  analysis runs (`gitconfig.go`); and the harness's git reads, which are
  read-only git queries a harness runs in a workspace for snapshots,
  status and checkout following (`checkout.go`, `gitdiff.go`,
  `gitstatus.go`).
- `toolset`: what a set of tools is, apart from any harness: `Env` (what
  a set is built for), `Set` and `Builder`, and `Standard`, the standard
  set (`StandardID`, `StandardVersion`). A `Set` may carry a `Close`, which the
  executor that built it calls once at its own close, and a `Beside`: what it gives a
  tool of another set when both are built (text to end its result), which `internal/bind` applies and neither set knows of. It imports `tools` only, and
  `tools` never imports it.
- `language`: the language server tools, machine 3 of agentworkspace's
  `docs/proposals/behaviours.md`, over agentecosystem's `lsp.Manager`: the set
  `workspace-mcp/language` (`language_server`, `definition`, `references`,
  `hover`, `symbols`, `rename`, `diagnostics`). A `Provider` holds one manager
  for each workspace, shared by every session of a server, made at first use
  and ended by `Provider.Close`; `discover` is the one function that decides which
  pairs there are at the start (`lsp.Discover`, once when the manager is made; `rescan` makes the
  manager again only while no server runs, discovery outside the provider's lock). The
  project of a file a call names (`lsp.Locate`), when it is deeper than the pair that covers
  the file or none does, is held to git (`tools.GitTop`: a repository in the workspace that
  does not ignore it) and added (`Manager.Add`), while the claim is made and as the call
  runs (`locate`). The tools about a symbol take its name alone (`find.go`). The set
  adds, by `toolset.Beside`, the errors not there at the last look to the result of an
  edit or a write (`edits.go`: bounded in time and size, starting no server, failing no
  edit, silent where a cut list could make an old error look new); no event is pushed. Its tools' text is one `path:line:col: text`
  a line with a first line for what the model must know. `command`'s `serve`
  offers it with `--language-servers`, and `command.Options.AllowStart` is a
  Go caller's start policy. A server's own words (hover text, what a failed
  server printed, symbol names, messages) are cleaned of control and bidi
  characters and shown on one line or as a block under a label of ours, each
  line prefixed `  | `, so only the tool's own words begin a line. It imports `tools` and `toolset`.
- `handshake`: the capability a server offers at initialize and a client
  asks (`Key`, `Version`, `OldKey`, `Offering`, `Asked`, and their
  helpers). A set may be marked for the harness (`SetID.Harness`): a server serves it
  only to a session whose `Asked.Sets` names its ID, and offers it only then, and the digest of the servers a workspace declares
  (`DeclaredServer`, `ServersDigest`). It imports the standard library and agentworkspace's
  `mcpworkspace/wire` only, and its test pins that, so a relay can name
  it without a server or a client.
- `connect`: the client of an offering, and its in-process form: `Connect`,
  `Dial` and `HTTPTransport` reach a server over MCP, `InProcess` runs the
  sets on this machine with no wire, and the `Executor` seam sits between
  them. It also holds the process and task methods a server offers
  (`process.go`, `tasks.go`, `files.go`), and `Maker`, the client of the
  maker offering (`maker.go`), which calls the tools by name through the
  executor and does not import `maker`. `Box` (`box.go`) is the client of a box server's own tools, over a `Caller`: a `Remote`,
  or an `mcpclient` connection (`CallerOf`), and `summary.go` the words of what a return brought back. Both clients
  call through `callOwn`. A new argument of the box's `make` or `derive` is a field of `BoxMake` or `BoxDerive`, sent only when set. A client names the harness sets it asks for
  (`ConnectOptions.Sets`, `InProcessAsking`, `MakerSetID`), and `Remote.Serves` answers from
  the filtered offering. Only a client that names one takes the failure records of the server's tools
  (`handshake.MakerRecordNS`), so `box`, which names none to the program in its place, passes none on. A server's question goes to the call's elicitor, or, with
  `ConnectOptions.QuestionsAsResults` (never for a relay such as `box`), is the call's result. Its `set.go` and `executor.go`
  re-export the binding in `internal/bind`. `SSH` is a `Dialer` over ssh
  that provisions the remote: the URL (`sshurl.go`), the command line and
  its quoting (`sshcmd.go`), running ssh and its errors (`sshrun.go`), the
  probe, cache and copy (`provision.go`) and the connection (`ssh.go`).
  Every script it sends is one line of POSIX sh inside `sh -c '...'`, with
  no `!` or backslash, so fish and csh read it too, and every value in it
  goes through `shellQuote`. `Remote.Workspace` (`workspace.go`) is the
  connection as a `workspace.Workspace`, read-only, whose commands and
  servers start in the executor. `hold.go` is the client's side of a hold
  (`ConnectOptions.Hold`): `Close`, which leaves it, and `End`, a task that follows its handle onto
  the next connection (`connTask.rejoin`), and which failures of joining again
  are final (`finalError`: its tasks end detached, or lost where the hold is
  gone) and which are tried again, for the open tasks until `RejoinFor` has
  passed, which loses them and leaves the Remote. `link.go` is how a connection
  with a hold is given up on when nothing comes back: the SDK closes a session
  only once its calls are answered, so the transport is wrapped, and the Remote
  pings it. A Remote with no hold is neither cut nor pinged by it.
- `servers`: the one start of an MCP server that is a command in a workspace:
  `Transport` (one, anew at each connect) and `Offer` (several, by name), over
  a `workspace.Starter`, which is this machine's or a `connect.Workspace`. A
  server's secrets are looked up in this process and refused unless the
  workspace is a `workspace.Local` (`Unwrap` is followed): names of variables
  never go over the wire, or a client could ask for any. It imports neither
  `connect` nor `offer`, and holds no permission: a harness decides before it calls.
- `internal/redact`: what `servers`, `unit` and `command` (`--servers`) offer their servers through,
  and the one reading of a server's secrets from a lookup (`Env`): the
  secrets filter on standard output, and for standard error a writer
  (`writer.go`) that cleans (`internal/clean`), then redacts, and holds back only
  an end that may be the start of a secret, in any spelling the filter knows. It
  never waits for who reads: its queue is bounded, and a server's end by a grace.
- `offer`: the server of an offering. `NewServer` serves each session its
  own tool sets, built over an `Env` at the read limit the session asked
  for, and `Handler` serves the same over streamable HTTP (`serve.go`,
  `http.go`). The session's tools are built when its initialize arrives, so the ask is known:
  a set marked for the harness that the session did not ask for is never added to its MCP server
  (not listed, not offered), and the builder's `gate` refuses a call to such a tool in words that
  name no set. The key is the tool of its set (`bind.Local.Hidden`), never the request's bare name;
  one implementation serves `box`, the maker offering and `serve`. Its non-test code does not import `connect`, and `connect`
  does not import `offer`. With `ServeOptions.Holds` (`hold.go`) a session that names a hold (`Asked.Hold`) has the
  hold's tools, which outlast its connection: a later connection is a new MCP session over them, whose `findTask`
  finds the hold's tasks under their own ids. No message of one connection is relayed to another. One connection has a
  hold at a time; what is the connection's (its calls in flight, the process methods' processes) ends with it.
- `place`: the place statement's text and its observations. `Render` is
  the one fixed rendering of a `workspace.Place` (one line per member, text
  made one line and capped; a project's text, `Place.ProjectText`, is the exception: each
  line prefixed `  | `, under its own cap), `Declared` reads the ecosystems a local project
  declares at its root and below (the one reading `command`'s box names its ecosystems by),
  `Ecosystems` is the shipped ecosystems with the hosts the person's `fetch_allow` adds,
  and `Observe` runs each ecosystem's version command through the
  workspace's `Exec` from `/`. `offer` serves the statement and `connect`
  reads it. It imports no harness's package.
- `rules`: the matchers a harness gives agentpolicy for the tools served here. A
  table and no server's statement, so a rule holds while the server is away. It
  imports agentpolicy alone, so its list of tools is spelled out, and its test holds
  it against what is served: a new tool is added to it.
- `internal/bind`: the binding both sides share. A `Local` builds a
  session's sets in one process (`Build`, with `Sets`, `Records` and
  `Inner`), and `ToolOf` and `Bind` turn an executor's tools into agenttool
  tools whose calls go through the executor (`executor.go`, `set.go`). Only
  this module may import it.
- `internal/taskwrap`: a wrapper of a task with exactly the optional interfaces of the task it
  wraps (`TaskAnswerer`, `TaskOutput`, `TaskNotifier`), for `connect`'s tracked tasks and `box`'s relayed ones.
- `check`: machine 1 of agentworkspace's `docs/proposals/behaviours.md`: the
  engine of the checks and their three tools (`check`, `check_status`,
  `check_output`, the set `workspace-mcp/check`), over a `Source` that runs a
  plan and names the tree. The box's source is the maker; serve's is `InPlace`
  (`inplace.go`), which runs the plan's commands through the workspace and
  refuses what only a made place can honour (`ValidateInPlace`). Every result says
  whether it is definitive, and none holds a host path (output files are read
  through an `os.Root`, never following a link). A check's `reader` reads the run's
  output here (agentecosystem's `reader`), and `derived.go` derives checks from a
  tree's projects (agentecosystem's `checks`), added to an engine made `Late` at `make`
  (box) or at start (serve), or in place when `check_status` is asked about a `dir` (`found.go`: git first, then
  agentecosystem's `checks.Locate`; the engine keeps them by project, at most 16). `project.go` reads a project's `workspace.md` files (agentecosystem's
  `project`, read by its nested module `workspacemd`, which brings only `go.yaml.in/yaml/v3`) into checks. Project text is cleaned by `internal/clean`, which
  `language` shares. It imports `tools` and `toolset`.
- `box`: a made place as one MCP server (`docs/plans/box-offering.md`), with
  the units it offers beside the place (`Options.Units`, an interface, so
  that `box` imports no docker code and not `unit`). Its checks (`checks.go`,
  machine 1 of agentworkspace's `docs/proposals/behaviours.md`)
  are the set `workspace-mcp/check`: `Options.Checks` are the server's own
  plans, run through the maker's optional `PlanRunner` and `TreeNamer`; the
  write guard matches with agentworkspace's `RestorePattern` and asks an
  optional `PinReader` which files the person has. No result may hold a host path: a run's output files are
  read through an `os.Root` on its directory, never following a link.
  The box relays `workspace-mcp/language` from the place when `Options.Language`
  names servers: the place's own program runs them (`serve --language-servers`),
  and a place whose program lacks the set is tolerated by `sameListing`, with the
  language tools refused by name (`guardLanguage`).
  The relay keeps two listings (`relay.tooling`), for a session whose client takes tasks and for one whose client does not; the place is connected to with the same (`ConnectOptions.NoTasks`).
  The relay refuses (`relay.refused`, noted in the statement) a tool of the place's program named as any of the box's own tools (`ownTools`, harness sets included).
  No place belongs to another session or place (`places.go`): a session has one, by `make`, `derive {from}`
  (the maker's `Deriver`, from a place a session holds) or `reopen {place}` (`PeerPlaces`), all three through
  `arrive`, which starts the offering and on failure abandons, drops or rests it. The server keeps no list of
  derived places, no token and no record of them. `Server.holds` (`box.go`) says which session has each
  persistent location and each place id (12 hex digits against an absolute path, so they never collide):
  `reopen`, `drop`, `bring` and `land` claim the id before the maker is called, and at most `Options.MaxDerived`
  derived places are held at once. The harness set `workspace-mcp/places` (`derive`, `reopen`, `bring`, `land`,
  `drop`, `derived`, `sweep`) is served only when asked for by ID. A derived or reopened place rests at its
  session's end, and its `return` holds its work. `derive` copies the source's kept record (its derived checks,
  whole, and project files) to the new id. A place found again runs the recorded checks (`ecochecks.go`), never ones
  read from its own tree; with no record they are read from the tree and no pass is definitive. The record is written
  only from a place just made. A refusal of these calls carries
  a stable reason (`reason.go`, `connect.Reason`). `Server.Dial` is the server's in-process connection.
  `http.go` serves the server over HTTP (`Server.HTTPHandler`): one box session for each MCP
  session (`connection.go`'s `Conn`, ended with it), the listener's token as every request's bearer (any other
  waits a second for its 401, at most eight at once, then 429), loopback Host and no Origin; `command`'s
  `listen.go` holds `--listen`'s flags, the token file, the unix socket and the serving loop.
  The box config members `place_argument` and `place_idle_seconds` are accepted and ignored, with a note at start.
  No statement or note a session's model reads names another place.
  Services (`services.go`, machine 4): `Options.Services` has a `ServiceReader` (the host program reads the
  person's compose file; box imports no docker code) and the caps; a make reads and checks them, a make that
  had services reports its failures in fixed sentences (a reference to `OnError`), and the set
  `workspace-mcp/service` (`services`, `service_logs`, `service_restart`) runs over the maker's `ServiceRunner`.
- `unit`: MCP servers in containers of their own (a box's units): a `Set` of
  `Unit`s over `container.Starter`, offered through `internal/redact`, with each unit's place statement and the
  digest of the declaration. A unit's one starter is kept, and its secrets (`Secret`, a function) are read at each start
  into an offering of that start alone, so a process is redacted of what it was given. `Sweep` (`sweep.go`) removes what
  dead units with the program's labels left; `command` and harnesses call it. It imports agentworkspace's root and
  `container`, and nothing of `box`.
- `maker`: the maker offering: a `workspace.Maker`'s methods as seven MCP
  tools, served outside the place: `Set` (a set for the harness: `make`, `return`,
  `abandon`, `discards`, `status`, `sweep`, served only to a session that asked for
  `SetID`) and `FetchSet` (`fetch`, in a set of its own: the one tool offered to a model). It imports `agenttool`,
  `agentworkspace`, `handshake` and `toolset`, and copies `tools`' key check rather than
  importing it; its client is `connect.Maker`.
- `bundle`: the standard tools but `background` as a toolbundle `Bundle`
  named `workspace-mcp`, run one call per process in the current
  directory. Nothing in it is pre-approved; keep it so.
- `command`: the command as a package (`InProcess` takes a `ServeOptions`, which is what `serve`'s flags fill plus the child `Env` and the local workspace options only a Go caller can give, and opens what `serve` offers as a `connect.Remote` over an in-memory connection: both check the struct with `validate` and share one assembly, `assemble`, so a harness has no local mode of its own; its context and `Close` end the session, the language servers and the workspace), for a program that offers it under
  a name of its own (`Main`, `Serve`, `Box`, `Bridge`, with its name, version, tool
  sets and the words that reach it, in `Options`): `serve`, which serves a
  directory's sets over MCP on standard input and output, with the MCP
  servers `--servers` declares (`proxy.go` serves their tools too with `--serve-servers`, for a client that
  starts none: started once for all sessions, their own words kept to the log and out of the statement, and
  nothing they say of their tools or ask passed on as serve's; an entry's `secrets` are read from serve's own
  environment in `validate`, which `InProcess` shares (`serverSecrets`), given to that server alone and taken
  out of the tools' environment (`withoutSecrets`), and no value goes into a statement, digest or error; one
  that is not set stops its server alone (`withServers.lacking`), and only standard error names it). With `serve --holds` (`holder.go`) the program a
  client starts only passes its standard streams, byte for byte, over a unix socket to one holder process for the
  directory, which it looks for at both places its socket may be (`holderSockets`) and starts
  (`serve --holder=SOCKET`, no flag) when there is none: a flock makes it one, it keeps
  of its starter's environment `holderEnv` and the variables its servers name as secrets, and no descriptor, and
  ends when it has no connection and no hold. A serve
  of other options or another program it refuses, which that serve tells its client as a `handshake.Refusal`
  (`refuse`), or, with no connection and no work running, gives way to. A serve that cannot reach or start a
  holder answers its client with why too (`hold-unreachable`, which is tried again). And `box`, which
  serves package `box` the same way from a JSON config, with its hidden
  `box egress`, the place's egress proxy, and `box export-skill`. Linking
  it brings in `box` and agentworkspace's `checkout` and `container`, the
  docker code. `bridge` (`bridge.go`, `bridgerelay.go`) relays MCP between standard input and output and
  a streamable HTTP server, passing JSON-RPC messages and never being a client and a server back to back:
  the SDK's `StreamableClientTransport` sends each message and reads its answer, and the protocol version
  header and the standing GET stream, which that connection leaves to the SDK's own client, are
  `bridge`'s (`bridgeHTTP`, `listen`): the stream is opened before the initialized note is passed on
  (`openStream`), a failed `tools/call` says whether it may have run (`pendingCall`, `fate`), and a
  connect the server refuses stays long enough to answer `initialize` with why (`refuse`). The token leaves for the URL's origin alone
  (`bridgeHTTP.RoundTrip`), what goes to the client is redacted of it (`redact.New`), and no error prints
  a URL past its origin (`originsOnly`). It imports neither `bundle` nor `toolbundle`. `NewBoxServer` is the one assembly of a box server
  (`boxserver.go`): from a `BoxConfig` value and what only a Go caller can give (`BoxServerOptions`). A config
  file is `boxFile`: the value, and the members a file alone has, held to its own checks by `loadBox`. A harness
  maps its own config to the value and builds no `box.Options` itself.
- `cmd/workspace-mcp`: the command, through `toolbundle.Main` over `bundle`:
  each tool as a subcommand, `export-skill`, `facts`, `schema`, `help` and
  `version`, with `command`'s `serve` and `box` beside them.

## Conventions

- `make check` must pass before any commit. Run it as
  `GOWORK=off GOFLAGS=-mod=readonly make check`; the user's Go environment
  sets `-mod=mod`, which this module rejects.
- Tools act only through the `workspace.Workspace` a `Files` holds
  (`ReadFile`, `WriteFile`, `Update`, `Stat`, `ReadDir`) and its `Exec`.
  Never `os` or `os/exec` on a model-supplied path or command.
- A bash command is auto-allowed only through the analyzer's safe subset,
  `safeWords` and `readOnlyArgs` in `safebash.go`. Widening either needs
  a test in the analyzer's tests that runs it through real bash
  (`diff_test.go`), and a reason in the commit.
- The stamp field is `StampField` (`stamp`), fixed for every tool. Each
  argument struct declares it with the same description, so the schema
  names it and agenttool checks the arguments; there is no per-harness
  name.
- A new file tool gets a claim (`WithFacts`) that names only its own
  tool's subjects, and, if it prints what a file holds, an implied `read`
  of each file it is pointed at (`grepFacts`); and a case in the
  cross-workspace tests
  (`tools/helpers_test.go`'s `served` and `tunneled`).
- Tests are table-driven and offline. The ssh dialer's run against a fake
  ssh (`connect/sshfake_test.go`), never a real host; the test binary is
  the program they provision (`connect/main_test.go`). `TestSSHLive` and
  `TestSSHLiveHold`, behind the `ssh` build tag and off without
  `WORKSPACE_MCP_SSH_TARGET`, dial a real sshd, as the `SSH (sshd)` CI job
  does. The `docker` build tag holds
  the tests that need a docker daemon, skipped without
  `AGENTWORKSPACE_CHECKOUT_IMAGE`; the `Units (docker)` CI job runs
  `TestDockerUnits` and `TestDockerUnitsSweep`.
- Changes go under `## Unreleased` in `CHANGELOG.md`. The user merges and
  releases: `make release VERSION=vX.Y.Z` is the user's command.
