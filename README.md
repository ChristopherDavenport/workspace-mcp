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
workspace-mcp serve [--dir D] [--processes] [--max-read N] [--place F | --place-json J] [--observe]
                    [--kind K] [--ref R] [--host H] [--instance I] [--project P]
                    [--pass-env NAME]... [--servers F]
workspace-mcp box --config F [--dir D] [--max-read N] [--allow-rw] [--allow-persistent]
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
ecosystems of a local directory and the toolchains on its path. `--place-json J`
is the made part given inline, checked as the file is; give one of the two. The
server serves the statement as the resource `workspace:///place` and its rendering as
its instructions, and serves neither when the statement says nothing. The
server stops when the client hangs up or on a stop signal (SIGINT, SIGTERM,
SIGHUP or SIGQUIT); a stop signal ends a tool call the server is running, and
the processes that call started with it. `version` prints the version the
binary was built at, or `(devel)` for a build from a working tree. Running
`workspace-mcp` with no arguments prints the usage and exits with status 2.

A command `background` leaves running is a task, for a client that takes tasks.
While it runs, its output can be read (agenttool's `TaskOutput`: over MCP a
resource read from an offset, and through a box read from the place that runs
it); only the session the command runs in has the task. The output is let go
when the command ends, and what is delivered is the task's result: how it
ended, and the last 16 KiB it printed that no call had shown, with how much was
left out. A model that wants all of a long output writes it to a file. A command
the policy auto-allowed has a URL's credentials removed from both. A task is kept as long as it
runs, and then ten minutes for the client to fetch its result.

These flags say what a client's session records of the workspace. `--kind` is
`local` (the default), `container` or `remote`. `--ref` is what the workspace
was made from: for `container` the image's digest (`sha256:<64 hex>`), which is
required, and for `remote`, when it is not given, this machine's host name; a
`local` workspace has none, and `--ref` is refused with it. `--host` is the
machine, a host name or ssh alias and never `user@host`, since it lands in
session files a program may publish; a value holding `@`, white space or a
control character is refused. A `local` workspace with no `--host` records this
machine's host name. `--instance` is the file system's instance, such as a
container's ID, and `--project` the project's identity where `--ref` is not it.
A control character in `--ref`, `--instance` or `--project` is refused.

`--pass-env NAME`, repeated, passes a variable to the tools' processes although
it looks like a credential. A passed variable reaches every command the model
runs, so pass only what is not secret.

### Declared MCP servers

`--servers F` declares MCP servers that a client may start in the workspace and
speak to over the connection. It needs `--processes`. The file is one JSON
object, with no unknown field and nothing after it:

```json
{"servers": [
  {"name": "db", "description": "The project's database, read only.",
   "command": "/usr/bin/db-mcp", "args": ["--ro"], "env": {"MODE": "ro"}}
]}
```

A name is 1 to 32 lowercase letters, digits and inner hyphens, given once, and
`command` is required. Each server runs in `--dir`, with the environment the
tools' processes have and `env` over it. `env` holds no secret: a client of
this server can run commands in the same workspace and read it, so an entry
with `secrets` is refused. The file says which programs run, so it must lie
outside `--dir`, be a regular file and not a link, be owned by the user running
`serve`, and be writable by no group or other. The server's offering carries a
digest of the whole declaration (commands, arguments and variables included),
so that a client can tell when what it trusted has changed.

`command` is an absolute path, or a bare name looked up in the absolute entries
of the `PATH` the server runs with (`env`'s when it gives one, else the tools'
processes'). A relative path is refused, as is a name that is not found, and a
program that is inside `--dir` or links into it. The command is resolved once,
when `serve` starts, so a program written later into an earlier `PATH` entry is
not picked up.

A server runs in `--dir`, which the tools write, so a program that loads code
from its working directory (`python -m`, a config file there) runs what the
tools may have written: declare only programs that do not. A program that looks
up another by name, as a `#!/usr/bin/env` script does, searches the whole
`PATH`, so keep relative entries and entries inside `--dir` out of it.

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

The command is package `command`, for a program that offers it under a name of
its own: `command.Main`, with the program's name, version, tool sets and the
words that reach it (`command.Options`). Linking it brings in the box and the
docker code.

## The box

`workspace-mcp box` serves a box over MCP on standard input and output. A
box is a made place: each session makes one container over `--dir`, and
the place's own `workspace-mcp serve` runs in it, so the tools act in the
place and not on the machine. The place's work comes back to the person's
repositories with `return`, as git branches.

```
workspace-mcp box --config F [--dir D] [--max-read N] [--allow-rw] [--allow-persistent]
```

`--config` is required and names the JSON file below. `--dir` is the
location the places are made over, and defaults to the current directory.
`--max-read` is as for `serve`. `--allow-rw` and `--allow-persistent` let a
session's `make` choose mode `rw` or a persistent place; the config's
`allow` does the same.

The config is one JSON object, and an unknown field is refused:

| Field | Meaning |
| --- | --- |
| `image` | the container image every place runs (required) |
| `runtime` | `runsc`, `kata` or `runc`; empty is the maker's default, `runsc` |
| `limits.cpus` | the CPUs each place asks for |
| `limits.memory_bytes` | the memory each place asks for |
| `limits.pids` | the process limit each place asks for |
| `state_dir` | an absolute directory for the places' state |
| `lock_dir` | the directory for the containers' locks |
| `allow.rw` | a session's `make` may choose mode `rw` |
| `allow.persistent` | a session's `make` may choose a persistent place |
| `network.internet` | `off` (the default: no route out), `allow` (the hosts in `network.allow`) or `on` (any public host, on ports 80 and 443 only: the proxy's `*` names no port); `allow` and `on` go through an egress proxy |
| `network.allow` | the hosts an `allow` network reaches, as the proxy's allow list takes them: a host, `*.domain`, or `*`, each with an optional `:port`; required with `allow`, refused with any other `internet` |
| `servers` | the box's units, the MCP servers a client may start beside the place (see [Units](#units)) |
| `checks` | the named checks the model may run over a snapshot of its place (see [Checks](#checks)) |
| `language_servers` | the ecosystems whose language servers a session may start in its place, or `["all"]` (see [Language servers in a box](#language-servers-in-a-box)); none offers no language tools |
| `peers_max` | how many derived places a parent's session holds at once (offered, working or resting); zero is 4 (see [A peer's place](#a-peers-place)) |
| `language_servers_max` | the most language servers running at once in a place; zero is the library's default |
| `services` | containers that run beside each place, from the person's compose file: `{"file", "images", "ready_seconds", "volume_bytes", "max"}` (see [Services](#services)); `file` may be left out when the project's `workspace.md` names it; absent offers none |
| `project_file` | `"on"` (default) or `"off"`: whether a project's `workspace.md` is read (see [A project's own file](#a-projects-own-file-workspacemd)) |
| `check_kept_runs` | how many runs' output the maker keeps for each place; zero is the maker's default (8). The box reads the number back from the maker, which the result reports and `check_output` expires by |
| `check_clip_bytes` | how much of the end of a command's output a check's result carries; zero is 4096 |

A place's ecosystems are the shipped ones, and those the `--dir` project is
(its `go.mod`, for one), detected when the server starts and named in each
`make`. `fetch` brings in the dependencies of those ecosystems through the
fetch proxy, which is always set, whatever `network.internet` says. The
config names no ecosystem.

A session serves these tool sets, and two **sets for the harness** only when it asks for them
by ID (see below), a fourth when checks are configured, and the
language set (`workspace-mcp/language`) when language servers are.
`workspace-mcp/place` holds `make`,
`return`, `abandon`, `status`, `discards` and `drop`. `workspace-mcp/fetch`
holds `fetch`. `workspace-mcp/check` holds `check`, `check_status` and
`check_output` (see [Checks](#checks)). `workspace-mcp/service` holds `services`,
`service_logs` and `service_restart` when services are configured (see [Services](#services)). `workspace-mcp/standard` holds
the standard tools, relayed into the place. The place's statement is the
resource `workspace:///place`.

**Sets for the harness.** `workspace-mcp/peer-place` (`derive`, `reissue`) and `workspace-mcp/place-sweep` (`sweep`)
are marked for the harness in the offering (`harness: true` on the set's entry, `handshake.SetID.Harness`). A session
is served, listed and offered such a set only if its client named the set's ID at initialize (the `sets` member of
`handshake.Asked`; `connect.ConnectOptions.Sets`, or `connect.InProcessAsking` in process). A tool of a set the session
did not ask for is not listed, the offering does not name its set, and a call to it is refused with "this tool is not
available to this session", in words that name no set. A client that says nothing (an older one) is served everything that
is not for the harness. This is a declaration by the client, not a security boundary: what keeps a model from the
credential is that a model never holds a token, and it is the client's duty not to show these sets to a model. The box
also refuses a tool of the place's program that is named as one of the box's own (harness sets included, asked for or
not): it is not relayed, and the statement says so. The maker offering's `workspace-mcp/maker` set (every tool but
`fetch`) is for the harness too, with `fetch` in `workspace-mcp/maker-fetch`; `connect.Maker` needs `connect.MakerSetID`
asked for.

A session ends by returning its place, unless the place is persistent; a
persistent place keeps running and is released. The box does not sweep places
when it starts: a harness that asked for `workspace-mcp/place-sweep` calls `sweep`, before `make`, to recover or remove
what a crashed run left. It settles every dead run's place in the box's state
directory, which other programs of yours share unless the config gives the box
its own. `workspace-mcp box
export-skill DIR` writes `DIR/workspace-mcp-box/SKILL.md`, the Agent Skill
that teaches a client with no harness support to make, work and return.

The place runs this very binary as its offering (mounted read-only at
`/usr/local/bin/workspace-offer`), so it must run in the image: build it
with `CGO_ENABLED=0` for the image's OS and architecture. A binary that
cannot run there fails `make` at its connect. A `return` or `abandon`, and
the return at a session's end, runs to the maker's end or to the return
timeout (10 minutes): neither a cancel nor an interrupt cuts it short, so
an interrupted server may take that long to exit.

A place's egress and fetch proxies are sidecars that run this binary's
hidden `box egress` subcommand, which serves the proxy; it is not a command
to run by hand. The sidecar and the place's offering both run this same
binary inside linux containers, so it must be a static linux build
(`CGO_ENABLED=0`).

### Checks from the ecosystem

A project needs no check config to be checked. A box derives checks from the place's own projects
(agentecosystem's `checks` package, from the marker files: a `go.mod`, a `Cargo.toml`, a `package.json`
or `tsconfig.json`, a `pyproject.toml`...): a Go project gets `go-test` (`go test -json ./...`, read by the
`go-test-json` reader) and `go-vet`; a project in a directory gets `go-test-<dir>`; several modules each
their own. The config member `ecosystem_checks` is `"all"` (the default), `"off"`, or a list of ecosystems;
`box.Options.EcosystemChecks` is the same for a Go program (`Enabled`, and `Kinds` to keep `test` or `vet`).

The checks are derived at `make`, before any call of the model, from the place's tree through the place's own
files: for a place just made that is the tree as pinned. A persistent place found again is read as found, and
the statement says so; a place started below its location derives nothing, and says so. A check you
configure by the same name replaces the derived one. Each check's line in the statement and in `check_status`
says where it comes from and what protects it: `check go-test: <what it does> (from the go project in <dir>; your
tests are restored from the commit you started at: **/*_test.go, **/testdata/**)`. Restoring alone protects the
tests, so `refuse_writes` is off for a derived check; to turn it on, name the same check in `checks` with
`refuse_writes` and the plan you want. The tool description is fixed before the place exists, so it says that
derived checks are added at `make`; `check_status` lists every check.

A check's `reader` (`exit`, `go-test-json`, `tap`, `junit`) reads the run step's output here, outside the place:
the result gains `tests: {passed, failed, skipped, failures: [{package, test, output}], more_failures, truncated,
unparsed}`, at most 20 failures with the last 1 KiB of each one's output, cleaned of control and bidi characters
and in a `  | ` block; `check_status` carries the counts and the failing names. The exit status still judges: if
the reader and the status disagree, a note says so. If the place's image lacks the toolchain, a command's exit
127 becomes a note that the image has no `go`. In a place with no pin the derived check still runs, restoring
nothing, and says the tests were NOT restored and `definitive` is false. `serve --ecosystem-checks` does the same
over the served directory, in place (see Checks in place).

What a pass means, and what it does not: it means the commands ran over the tree it names with the person's tests laid
back, every test the person's files declare at the start was reported run, and none of them skipped itself. It does not defend
against a test process that deliberately forges the test tool's event stream, nor against a test whose own body can skip
(`t.Skip` in it) being made to skip by source the model changed; a test that skips through a helper the person wrote shows as
`skipped_unexpectedly` too, which is a visible false finding by design. A test that skips *itself* in the person's own body
is accepted. A pass is "definitive" only in the narrow sense the result says, never a proof of correctness.

A derived Go check holds a run to the tests the person's test files declare at the start (read from the tree as
pinned by agentecosystem, not from anything the run wrote): the pass needs the exit to be 0, the reader to report no
failure, and every one of those tests to have been reported as run. A test that did not run fails the check (`why`: "N
of the tests you started with did not run"; `tests.missing` lists them (and a test the person's own files declare that was skipped by something it calls goes in `tests.skipped_unexpectedly`, failing the check: "N of the tests you started with were skipped, which they do not do of themselves"), at most 20, `more_missing` counts the rest, with a
note on the usual causes: a `TestMain` that does not run them, a test binary that exits early, a build that left the package
out). If there is no list where there should be one (the note says why), or it could not be held to (more tests ran than are
kept, or the output could not be read), the pass is `definitive: false` with that reason. In `serve` the list is read from the
served directory at start, which the session can write later, and the reason says so. `go.work`, `go.work.sum` and a
`vendor/` the person did not have are removed for the run, and a result says so when one was there; `check_status` shows
`expects`, how many tests a check holds a run to. A check's manifests (`go.mod`, `go.sum`) come from the ecosystem.

A check whose reader reports failed tests **fails**, whatever the exit status: `why` says the commands exited 0 but the
output reports N failed tests (the exit reader is unchanged; a non-zero exit with no failure parsed stays failed). A
derived check's directory and ecosystem are written as one quoted, cleaned line. When the ecosystem's manifest (`go.mod`,
`go.sum`) is among a run's `changed`, the first note says so ("go.mod changed since the start: a pass may rest on its
replace or require lines") and so does the return's check line (`manifests_changed`). For a persistent place found
again, the box remembers the derived checks of its first make, with the tests each holds a run to (a found place is held to
that list, not to what the files list after earlier sessions' deletions; a list too large to keep, over 256 KiB, is kept as a count and
hash and the guard is off for the found place, with a note), in memory and under `<state_dir>/box-kept` when the
config has a `state_dir`; the record goes when the place is returned, abandoned or found over by a sweep, and records older
than 7 days or beyond 256 are pruned when the server starts (but not the peers record of a persistent place that still has its directory under `state_dir`); one that has gone (the model deleted `go.mod`) is said in the statement and appears in the
return's checks with state `missing`. In `serve`, a derived check's program is resolved at start to an absolute path on this
machine's `PATH` (serve is local, so the host's lookup is the one the commands use), the description says which program it
runs, and a program that resolves inside the served directory, or is not found, leaves that check out with a note.

### Checks

`checks` in the config names checks: `{ "<name>": {"plan": ..., "refuse_writes":
bool, "description": "..."} }`. A name is `[a-z][a-z0-9_-]{0,39}`. The plan is
agentworkspace's `Plan` as JSON: a `build` step (commands run in one container,
no project code meant to run in it), a `run` step (each command in a container
of its own, where the person's tests run), the `restore` patterns laid over the
tree from the pin, the `remove` patterns, and bounds. Paths are relative to the
location, and `{out}` names a directory the build step writes and the run step
reads. A restore pattern is agentworkspace's `RestorePattern`: a path, `**/name`
(a file name at any depth), `**/<glob>` (`**/*_test.go`: a glob in the final
segment), `dir/**` or `**/<dir>/**` (`**/testdata/**`); no brace and no `[!`.

The config is the server's own file. It is never read from the place's working
tree, so nothing the model writes can add a check or change what one restores.
The model names a check; it never gives a plan.

The check set is offered only when the maker can run plans and name trees
(agentworkspace's `PlanRunner` and `TreeNamer`, as the docker maker does) and a
check is configured. Its tool descriptions list the checks.

- `check {name}` runs the plan over a snapshot of the place. It is a task for a
  client that takes tasks, and the call returns when the run ends for one that
  does not. Runs of one place go in turn. The result is JSON: `check`, `run` (a
  number the session counts from 1, given only to a run that was made), `state`
  (`passed` or `failed`; `why` names the command), `definitive`, `trees`
  (the tree of each repository the run was of), `covers`, `restored`, `removed`,
  `changed` (paths that differ from the pin and were not restored: what the agent
  changed or added outside the restored set, and a new file under a restored
  pattern, which is kept: the agent's own test counts), `unsplit`,
  `no_pin`, `notes`, `kept_runs`, and under `steps` each command's `argv`, `dir`,
  `ran`, `exit`, `timed_out`, `overflow`, `bytes` and `output`, the end of the
  output clipped with a marker saying how much was cut. A run that could not be
  made (the cap on places, no pin, a place that cannot be snapshotted) is an
  error result saying what would clear it and has no number; a cancelled task
  is `cancelled`. No result holds a host path: the maker's errors are mapped
  to sentences of the box's own, and one it does not know becomes a fixed
  sentence with a reference, under which its full text goes to the server's
  standard error. A run's `notes` are only those of the forms the maker writes
  (the baseline, the missing tree name, the build container, `{out}` files not
  kept); the rest are dropped and counted in `notes_dropped`.
- `check_status` gives, for each check, whether one is running and `last_run`:
  its number, state and trees, and `tree_is_run`: `true` when the place's tree
  now is the tree that run was of, `false` when it is not, `unknown` (with a
  `reason`) when the tree is too large to compare in the time allowed or has no
  name. A refused or cancelled attempt made no run, so it does not change
  `last_run`: it is `last_attempt` (state, why, time), shown only while it is
  newer than the last run. `done` lists the checks whose last run passed and
  whose tree is still its run's.
- `check_output {run, step, command, offset, limit}` reads a command's kept
  output by byte range (16 KiB at most), with `size` and `next_offset`. A run the
  maker no longer keeps, or of a place that ended, is `expired`, as a result.

A pass is *definitive*: the maker ran the person's version of what the plan
restores, over the model's source, in containers the model does not control. It
covers *tracked files and untracked files not ignored when the place was made*
(the recorded ignore rules; a tracked `.gitignore` is the tree's own); a file
outside that was in neither the run nor the tree it names. `definitive` is false
for a run of a place with no pin, which restored nothing.

With `refuse_writes`, the box refuses the `write` and `edit` tools a path the
plan's `restore` patterns name, before the call reaches the place. When the maker
can read the pin (agentworkspace's `PinReader`, as the docker maker can) the
refusal is exact: it is made only for a file the person has at the pin, which
the run lays back (an edit does not count), and a new file under the pattern is
allowed with no refusal, because the run keeps it. A place with no pin
(`ErrNoPin`) restores nothing, so nothing is refused; any other error reading
the pin refuses, with a reference whose details go to the server's log. With a
maker that cannot read the pin, every path a pattern names is refused, and the
refusal says that a file the person has is replaced by the run and a new file
is kept. The tools' paths are
relative to the workspace root, the place's work directory, which is the
location's `workdir` directory; patterns are relative to the location, so the
box joins the two (and takes an absolute path below the root first). A path
that leaves the root names nothing. The guard does not follow symlinked
directories. `bash` is not policed: the run restores the path anyway, and the
result's `restored` names every path it laid over. The relayed tools'
definitions are the place's own; the refusal is made at call time.

`return`'s result gains a `checks` member, from each check's last run only: for each check, `last_run`, `state`
and `returned_tree_is_run` (the tree the return carried against the last run's,
no new snapshot), and any `unnamed` heads the return carried, "carried, not
covered by the check". The place statement lists the checks in its notes.

### Checks in place

`workspace-mcp serve --checks=FILE` offers the same three tools (`check`,
`check_status`, `check_output`, the set `workspace-mcp/check`) for a served directory,
with the same result shapes. FILE is a JSON object of the box config's shape:
`{"checks": {name: {"plan": ..., "description": ...}}, "check_kept_runs": N,
"check_clip_bytes": N}`, with no unknown member. It is read once at start, from this
machine's file system and not through the workspace, and it must lie outside `--dir`,
where the tools could rewrite it (no exception). A Go program passes the same in
`command.Options` (`Checks`, `CheckKeptRuns`, `CheckClipBytes`, and `CheckStateDir`);
a name may not be given by both.

A check runs in place: the plan's commands, the build step's and then the run step's,
run in order through the workspace in the served directory, with the plan's
`timeout_seconds` (default 10 minutes, at most an hour) and `max_output_bytes` (the
step's commands together; default 4 MiB). A build step that fails ends the plan. There
is no snapshot, restore or overlay, so every result says `definitive: false` and why in
`not_definitive`: the files the check ran over are ones the session can write. Plan
members only a made place can honour are refused at load, naming the member:
`restore`, `remove`, `baseline` and `refuse_writes` (an in-place pass would claim a
protection it does not give). Honoured exactly: the build and run steps, each
command's `dir` and `env`, the two bounds, and `{out}`, a directory of the run's own
that every command may write.

The state is named by a tree name of the directory when it is a git repository:
the commit HEAD is on and the content hash of every file `git ls-files` lists (the
tracked files and the untracked files the ignore rules do not hide), the text of a
symbolic link (never followed), listed from git with NUL separated names and hashed
here, through the workspace, so no filter, textconv or hook a repository names ever
runs and no file name passes a shell. It writes nothing. So `tree_is_run` flips when
a listed file is written between the run and the status. It does not cover: files git
ignores (fixtures, `.env`, anything `.gitignore`, `.git/info/exclude` or
`core.excludesFile` hides), changes inside a nested repository or submodule, or a
change of mode alone; and a tree of more than 20000 files, a file of more than 32 MiB
or more than 256 MiB in all is `unknown`. Every result, `check_status` and
`check_output` included, says `definitive: false` and why (`not_definitive`), so a
`done` in place is not a proof; `check_status` also says what the name covers. A
repository whose own configuration would run a program (a filter, a fsmonitor) is
not read, and a directory that is not a repository has no tree name: `tree_is_run` is
`unknown`, with the reason, and nothing is guessed. The tree is named before the run
starts, so a check that writes untracked files into the tree changes the name it is
compared with. Each run's output is kept in a private directory under the user's cache
directory keyed by the served directory, outside it, the last `check_kept_runs` runs
(default 8), and is read back by `check_output` through an `os.Root`; no result holds a
host path. Two serve processes on one directory share the state directory: run numbers are taken
by making the run's directory, and a process removes only the runs it made and those
nothing has written to for a day. The checks file and its commands are out of reach of the
file tools, not of bash, which runs as the same user on this machine, and one serve
process shares its check state across all its sessions. A `check` is a task for a client
that takes tasks. The tools claim
`check:run:<name>`, `check:status` and `check:output` (in a box, beside `place:<id>`).

### A peer's place

Machine 2 of agentworkspace's `docs/proposals/behaviours.md`: a peer works in a copy of the
parent's place as it stood, its work reaches the parent only when the parent brings it,
and the parent cannot read the copy. It needs a maker that keeps peers' places
(`workspace.Deriver`, `PeerPlaces` and `Bringer`; the docker maker does, on agentworkspace's
`peer-place` work, not yet released: this branch requires an unreleased commit of it).
Without them `derive` says the maker keeps none and the peer set is not offered.
A peer can run the checks over its own place, with the person's tests restored from the pin.

A `derive` gives two names. The **handle** (`p1`, `p2`, never reused in the session, nor, for a
persistent parent with a `state_dir`, while its place lives) is
public and means something only in the parent's session. The **place token** is made by the
harness (32 random bytes, base64url) and kept by it; `derive` is given only its **verifier**, the
lowercase hex SHA-256 of the token, and the box keeps that hash. The box never holds a token, so
none is in any result, ref name, statement, error or log line, and the harness presents the token
only as a connection's bearer (over HTTP) or as an argument of `Server.ConnectDerived` (in process),
never as a tool argument. The parent never learns the child's place id, and no tool takes a handle
and returns a file.

Harness tools, in the set `workspace-mcp/peer-place` (asked for by ID; the place set, `workspace-mcp/place`
version 3, holds `make`, `return`, `abandon`, `status`, `discards` and `drop`, which a harness hides
from its model beside `make` and `return`):

- `derive {verifier}` answers `{handle, tree, offered_for, connect}`, `tree` naming the tree the copy
  was taken from and `connect` (when the server listens) its address, never a credential or the path of
  a file that holds one. The verifier is refused, in a fixed sentence each, when it is not 64 lowercase
  hex characters, when it is the hash of the empty string, and when any child of this server already
  has it. A derived place derives nothing and is never wider than its parent. A parent
  holds at most `peers_max` places at once: offered, working, resting, and held until it is
  brought or dropped (a refusal names the handles holding slots and their states); a session
  derives at most 256 in all.
- `reissue {handle, verifier}` gives a derived place of this session a new token (the harness made it; only its
  verifier comes here, under `derive`'s checks and its "already taken" refusal) and answers `{handle, state}`. The
  old token opens nothing from then on. The handle is looked up among this session's own children only (another
  parent's handle is answered as an unknown one). Allowed while the place is offered or resting; refused in fixed
  sentences while a session holds it or its work waits to be brought, and once it is over. Where the parent's
  children are recorded (below) the record is written first, with the new verifier, and nothing changes if the
  write fails; for any other parent there is nothing to write and the step is skipped. The check, the write and
  the change are one step under the registry's lock, so an open that came first makes the reissue refuse and a
  reissue that came first makes the old token open nothing.
- `drop {handle}` ends the child in any state: a working peer's next call of any tool (the
  standard set relayed included) is refused, saying its parent dropped it, and its offering is
  closed; held heads are dropped and named. It answers `{handle, was, heads}`.
- A new session of the same server process opens a derived place with its token (`Server.ConnectDerived`,
  or a bearer over HTTP; `make` takes no secret): from offered (first open) or resting (reopened). A token
  that is unknown, forgotten, in use, or of a place in another state is refused in one sentence, "this token
  opens nothing". One session at a time per token. The peer's session is an ordinary one over the derived place;
  its statement says its `return` gives its work to the parent session, not to the person. Its
  `return` holds the heads (the parent sees held) and its `abandon` ends it. When its session
  ends unreturned the place rests, and the token opens it again. The verifier is forgotten at
  drop, expiry, the peer's return or abandon, and the parent's end.

Model tools, in the peer set (`workspace-mcp/peer`):

- `bring {handle}` works from held or brought: it writes the peer's heads as
  `refs/remotes/derived/<handle>/<branch>` in the parent's repositories and answers
  `{handle, repos: [{repo, heads: [{name, oid}]}], missing?, note?}`. The maker writes the refs
  under the handle itself (`BringAs`), so no name it holds for the derived place is ever in the
  parent's repository; it then frees what the derived place held, so a brought child holds
  neither a slot nor disk. A repeated bring answers from the maker's record with the same refs
  and checks they are still there: a ref that is missing or moved is written again from the
  work the maker still holds (`rewritten`), and one the maker no longer holds the work for is
  `missing` ("no longer in your repository at the oid that was brought"); each has a plain line in
  `notes`. `derived` says, for a brought place, whether its work can still be brought again
  (`can_bring_again`); the maker keeps that work for the few newest brought places only. From offered,
  working or resting it is refused, naming the state. Merging is the model's own git.
- `derived {}` lists each handle with its state (`offered`, `working`, `resting`, `held`,
  `brought` or `gone`, with how it ended: `abandoned`, `dropped`, `expired: not opened in
  time`, `parent returned`...) and, for held and brought places, the heads.

The parent's `return` and `abandon` are refused while any derived place is offered, working,
resting, or held and not brought: the refusal lists each handle with its state and, for a held
one, its heads, and says what would be lost. `drop_peers: true` ends the place anyway and drops
them, and the result says what was dropped; a brought or gone place never blocks. (A session that
simply ends drops them as before.) When a session takes over a persistent parent place, the derived places this server still knows
(their verifiers alive, or held or brought) are adopted: they move into its book with their handles,
handles go on after the highest adopted, an old token still opens its place, and a working peer's session
goes on untouched. A derived place no entry of this server knows was left by a server that ended (its
handle and verifier died with it, unless the record of a persistent parent names it: see below); it is dropped. The statement says how many of each. A persistent
parent's end keeps its children. A non-persistent parent whose session ends without a call
(the transport closed) while it holds a peer's work is not returned: the place is left for the sweep
as a failed end is, and closing the server reports the handles and states left. That place keeps its peers' slots on a timer: after `Peers.LeftMaxAge` (an hour) the server ends it with the peers dropped and records what was dropped (handles, states, held heads, no ids), so a session closed with live peers puts their work on that clock. A persistent place is unaffected. If an adopted handle is already taken in the adopting session, the child is renumbered and the statement says so.

The model never sees a place id of a child: the ids of every place the session was ever issued
are taken out of every result of the parent's session, the peer set's included, even after the
handle is forgotten. The heads `derived` lists are plain branch names.

Claims: `peer:derive`, `peer:reissue:<handle>`, `peer:drop:<handle>`, `peer:bring:<handle>`
and `peer:derived`, beside `place:<id>` once the place is made. A derived place not opened
within the bound (`box.Options.Peers.OfferedMaxAge`, ten minutes) is dropped. The parent's
`return` and `abandon` name each handle and what became of it (`derived`) in place of the
maker's list of place ids, and every other result of the parent's session has the children's
ids taken out of its text. A child's tools are refused with "the parent place ended
(returned)" once its parent has.

What survives a new process: only a **persistent** parent's peers, and only when the box has a
`state_dir`. Beside the place's kept record the box writes `box-kept/<place id>.peers.json` (0600,
on the host, never in a place): for each live child its handle, its verifier (the SHA-256 of its place token, never the token; none for a child that needs `reissue`), its place id, the state last known and when it was derived, under a format `version`, rewritten at every change. A
process that finds the parent again (`make` with `persistent`) rebuilds the children the maker still
holds: a resting one (a place nobody holds) opens with its token and has its work; a held one is
brought with `bring <handle>`; an offered one that nobody opened stays offered. A child the record
names and the maker lost is listed `gone` ("no longer held"); a child the maker holds and the record
does not name is dropped; a brought one is not kept. The record also holds the number of the last
handle given: with no child left it stays, holding that number alone, so that a later process does not
give a handle again. A parent that never derived writes none, and the record goes when the parent place
is returned, abandoned, found over by a sweep or reported ended to a child's session. If the maker cannot list the
place's derived places when it is found again, those the record names and this server does not hold are not listed by
`derived` in that session, and the record keeps them for a later one; while it may hold work, the parent's `return`
and `abandon` are refused without `drop_peers`. A `derive` for a persistent parent fails while the state directory
cannot be written. A throwaway parent writes no record, and its
children end with the process. The record is never in a result, and no token is in it. A record with no `version` (written before place
tokens) is still read, but none of its hashes is: each child it names is loaded with no hash, invisible to the
bearer lookup, and opens only after `reissue` (so a token from an old session record or export opens nothing); so
are both children of a record that gives two the same hash. The next write is in the current format. A record of a
later version is not read but for that number: nothing is adopted or dropped from it, the statement says so, and the file is left as it is.

One server process holds a parent and its children, because a place has one holder. A place's token
is presented at the server that made it, in a session of that server: `box.Server.Connect` once
for each parent session and `ConnectDerived` for each peer's, in process (`command.Options.NewBoxServer` makes the server a Go program serves
itself, as dax does), or over HTTP: see [Serving many connections](#serving-many-connections).

`serve --ecosystem-checks=<list|all>` (and `command.Options.EcosystemChecks`; `check.InPlaceOptions.Derived`
for a harness building the set in process) derives the checks of [Checks from the ecosystem](#checks-from-the-ecosystem)
from the served directory's projects when it starts. It is off by default, since it runs project code on this
machine as you. Each derived plan is passed through an in-place form: its `restore`, `remove` and `baseline` are
dropped (they are the ecosystem's, not yours, so not refused as yours would be), and its line says "runs your tests
as they are now; nothing is restored, so a pass is not definitive". A `--checks` entry of the same name replaces a
derived one. A derived check's run also claims `check:derived:<ecosystem>`, so a harness can ask before the first
run; the status and output claims are unchanged. A directory with no project offers no check set, and the
statement says so.

### Serving many connections

```
workspace-mcp box --config F --listen ADDR [--token-file FILE] [--session-idle 30m] [--max-sessions 16] [--no-stdio] [--exit-with-stdio=false]
```

`--listen` makes the one box server reachable by many connections at once, over MCP's
streamable HTTP, on this machine: `127.0.0.1:PORT`, `[::1]:PORT`, `localhost:PORT` (port 0 picks
one) or `unix:/absolute/path.sock`. Any other host is refused at start. Each connection that
initializes is a session of its own, with a place of its own, as a stdio session is; the server
process holds them all, so a peer's place can be opened by a connection of another process.

- **The bearer names the principal.** The listener's token opens a parent's session. A bearer whose
  SHA-256 is the verifier of a derived place that is offered or resting opens that place at once, before
  any tool call, as a session bound to that bearer; in it `make`, `derive`, `drop` and `sweep` are refused
  ("this connection was opened for a place"), and `status` and the place's tools work. A session is bound
  to the bearer that opened it: every later request must carry the same one, else 403 ("this session
  was opened with another credential"). Every request with an unknown bearer, of any method and on the
  probe path too, waits a fixed second for its 401, at most eight at once; beyond that it is answered
  429 at once. A known token that opens nothing now (in use, spent) waits the same second for its 403.
  A valid bearer is never stalled by the waiting ones. There is no header for a token.
- **Where it listens.** The address bound and the token file are written to stderr, one line each
  (`box: listening on http://127.0.0.1:41873/`, `box: token file /path`), and the harness-only
  `derive` result gains `connect: {url | socket}` so a harness can tell a peer where to
  connect. Never a token or the path of a file that holds one.
- **The token.** `--token-file` is required with a TCP address and optional with a unix socket (its
  mode, 0600, is then the gate). If the file does not exist it is made, 0600, holding 32 random
  bytes in base64url; if it exists it must be a regular file of your own, not readable or writable
  by group or others, and not empty. It must lie outside `--dir`. Every request must carry
  `Authorization: Bearer <token>` (compared in constant time) or is answered 401 with no body.
  Give the token to a peer's harness by the file, never in a place, a command line or a result.
- **Only this machine, and not a browser.** A request with an `Origin` header or a `Sec-Fetch-Site`
  other than `same-origin` or `none` is refused, and over TCP the `Host` must be `localhost` or a
  loopback address. A unix socket is created 0600 in a directory that exists, is yours and is not
  writable by group or others; not an abstract name, not a path over 100 bytes, not inside `--dir`;
  a stale socket file (one that refuses connections) is replaced, anything else at the path is
  refused; it is removed at the end.
- **When a connection ends.** A session ends when its client deletes it, or is idle for
  `--session-idle`. A session is active, and its idle clock stops, while any holds: a request of it
  is in flight (a POST, a DELETE, or its open GET event stream), a task it started still runs (a
  `check`, a `background` process, a return), or a process started through it is alive. The clock
  starts when none holds and again at any new activity; a session that only sent `initialize` is
  idle from then. Note that an SDK client keeps a GET stream open while it is connected, which is
  activity: a client that stays connected is not idle. At the bound a **peer's** session (opened
  with its place token) ends as any end of it does: its place rests, and the token opens it again.
  Any **other** session: a **persistent** place is *left* (no return, no abandon, as a harness that
  crashed leaves it) and found again by the next make; a **throwaway** place ends as a hang-up of a
  stdio client ends it, since an idle session has nothing running in it: its work is returned to the
  person as at any end (a parent that still holds derived places with work not brought is left, as
  at any end). Either way the `--max-sessions` slot is freed. Past `--max-sessions` a connection is answered 503. At SIGINT or
  SIGTERM (or the stdio client's end, below) the listener stops and every session ends as a
  stdio session's end does: its place is returned, or, for a peer's, rests, or is left for the
  sweep if it holds derived places or a return failed.
- **Standard input.** With `--listen`, a terminal or `/dev/null` as input is not served: the process
  serves the listener until SIGINT or SIGTERM. A piped input is served as one more session
  (the parent), and with `--exit-with-stdio` (the default) everything ends when that client does,
  and the process exits: a peer's place that was not brought is lost with it (its verifier
  lives in memory, so a resting place cannot be reopened after the exit). The box says so in one
  stderr line at exit, the count of such places and no id. `--exit-with-stdio=false` keeps the
  listener. `--no-stdio` never serves input.

A Go program serves the same over its own listener with `box.Server.HTTPHandler`.

### A child this process cannot open

A child the record names and the maker holds is rebuilt into the parent's book with its handle. If it was never opened
and the record has not the statement its first opening needs, or the maker could not rest a child a crashed process left
working, it is `kept`: `derived` lists it with that state, it holds a slot against `peers_max`, `reissue` and `bring`
refuse it with the reason `kept`, and `drop` ends it (the record keeps naming it until then, across restarts). A child
whose hash is gone, or was never usable, is `resting` and opens after `reissue`.

### Why a peer-place call was refused

A refusal of `derive`, `reissue`, `drop` and `bring` carries a fixed reason code beside its sentence, so a client does
not match text: `unknown-handle` (another session's handle too), `held` (the work waits to be brought), `in-use` (a
session holds the place), `gone`, `brought`, `verifier-taken`, `verifier-malformed`, `verifier-empty`,
`record-write-failed` (`reissue`: nothing was changed; `derive`: no place was derived, since a persistent parent's
handle is answered only once it is recorded), `cap`, `not-served` (the maker keeps no peers' places), `not-derivable`,
`not-returned` (bring before the peer returned) and `kept`. It is the `reason` member of the result's
failure record: `connect.Reason(err)` reads it from an executor's error, over the wire or in process. A place token that
opens nothing is `box.ErrSecret` from `Server.ConnectDerived`, which also answers `errors.Is` for the sentinel of its
reason (`box.ErrInUse`, `ErrGone`, ...), and over HTTP a 403 with the reason in `X-Workspace-Reason`. Once a place was
returned, brought or dropped its token is forgotten, and its reason is `unknown-token`: `derived` says the state.

### A peer's place is reached through a session of its own

There is no `place` argument (it was `place_argument` in the box config): a call acts in the place of the
session it is made in, and a parent reaches a peer's place only through `bring`, after the peer returned. The
one road into a derived place is a session of its own, opened with the place's token (a bearer over `--listen`,
or `Server.ConnectDerived`). A client that has one connection holds no peer places; its sub-agents share its
place. A derived place has the parent's checks that were fixed from the person's tree at the parent's make (the
ecosystem-derived ones, and the project's own from `workspace.md`, which carry an origin saying where they
come from; for a found persistent parent, as recorded at its first make); its statement shows the parent's
project text and project notes, and a check added to the parent's engine later is the parent's alone. A run is
over the peer's own place, with the person's tests restored from the pin.

For this release a config that still names `place_argument` or `place_idle_seconds` loads, whatever their
value, and the box says once on standard error that they are gone and do nothing; the release after refuses
them as unknown members.

### Services

`services` in the config starts containers beside each place: a database a test needs, with
no route out. They are machine 4 of agentworkspace's `docs/proposals/behaviours.md`
and `docs/services.md`; the box only reads the file, hands plain data to the maker and
offers the tools.

```json
{"image": "dax-workspace-go", "services": {"file": "compose.yaml", "images": ["postgres:*"], "ready_seconds": 60, "max": 4}}
```

- `file` is the PERSON's compose file, never the agent's. An absolute path outside `--dir`
  is read from disk as it is (the file must be yours, not a link, not writable by others,
  at most 1 MiB). A relative path, or one inside `--dir`, names a file of the repository and is
  read from its committed `HEAD` at each `make` in clone mode (git runs with none of the
  person's configuration; a change not committed is not seen, and a file not committed fails
  `make` saying so). In mode `rw` that is refused, since the place is the person's directory
  and the agent could change what the next session starts: put the file outside the directory.
- The file is read by agentworkspace's `compose` reader, which honours a closed list of keys
  and refuses the rest; its notes go in the place statement.
- `images` is the allow-list of images. Empty allows none. The maker never pulls: the
  person pulls the images on the host first.
- `make` fails whole if a service does not become ready. A failure of a service is told in fixed
  sentences by kind (agentworkspace's `ServiceError`): an image outside `images` (named, with the config
  member to change), an image not on the host ("pull it on the host first"), a service that did not
  become ready (its state and its last 2 KiB of output), too many services held. The same sentences
  tell a check run, a restart and a peer's derive. Any other failure is one sentence with a reference,
  and the maker's own words go to the server's log, which may name host paths.
- The claims of the service tools (`service:status`, `service:logs:<name>`, `service:restart:<name>`, and `place:<id>`) are for the harness's policy and are never shown to the model.
- The place's network is `internal` (the services and nothing else, no route out), and the
  statement lists the services by name and port.

The set `workspace-mcp/service` is offered when `services` is configured and the maker runs
services: `services` (each service's state, address, ports, image, starts, exit code, out of
memory and last health output), `service_logs` (`name`, `tail_bytes` up to 64 KiB, `cursor`)
and `service_restart` (`name`; the service starts EMPTY, since what it writes lives in memory,
and its dependents are not restarted). Nothing starts or restarts a service behind the model's
back, and no event is made when one ends.

#### A check with services

A check names the services its runs need in its own `services` member (never inside `plan`, which
is refused with `services`). Each run gets its OWN instances of them (fresh for each run, and shared by the commands of that run), on a network of its own, started
before the run steps and removed after; the commands reach them by name. Without `services` a check
has none, and the name does not resolve.

```json
{
  "services": {"file": "compose.yaml", "images": ["postgres:*"]},
  "checks": {
    "go-test": {
      "plan": {"run": [{"argv": ["go", "test", "-count=1", "./..."]}], "restore": ["**/*_test.go"]},
      "services": ["db"],
      "reader": "go-test-json"
    }
  }
}
```

A configured check of the same name replaces the one derived from the ecosystem, so this is how
`go-test` gets a database: derived checks name no services. A check that names a service the
compose file lacks is listed in the place statement as one that cannot run, and running it answers
with the services there are. The `check` result lists each service as the run steps left it (state,
exit code, out of memory) and a note for one that was not ready ("service db ended during the run
(exit 1)"); `check_status` lists a check's services. `serve --checks` refuses a check with `services`:
a served directory starts nothing.

### Language servers in a box

`box.Options.Language` is applied whole by `NewServer`: it adds the language set to the relayed
sets unless they hold it, and `--language-servers` (and `--language-servers-max`) to the argv
`Offer` gives unless that argv has the flag already. A harness that builds `box.Options` itself sets
`Language` and nothing else of it; the command's config does the same. `check.NewInPlaceEngine`
builds the in-place check set that `serve --checks` offers, words included, for a harness that
builds it in process.

A relayed tool's claim comes from the program inside the place, so a start refused by
the policy there is enforced only by the container, not by the box process.

`language_servers` in the config offers the set `workspace-mcp/language` (see
[Language servers](#language-servers)) from the place. The config is the server's
own, which the model cannot write, so naming an ecosystem there is the consent to
start its server, as `--language-servers` is for `serve`. The place's own program
(this binary) runs with the same flags, so the one code path of `serve` runs the
servers inside the place, over the place's files and with their standard input and
output inside the container, and the box relays the set like the standard one, its
definitions held to the place's. The start policy is that program's own: a program
built on this one (dax) puts its `AllowStart` in its options, which the place's copy
of it holds too. A place's program that does not serve the set (an older one) does not
fail the make: the place statement says the language servers are not offered, and a
call of a language tool says it is not available there. The box installs no server:
if the image has no `gopls`, the start fails and `language_server status` says why.
`return`, `abandon` and the session's end close the place's program, which ends its
servers, and the maker stops what is left; a resumed place starts with every server off.

### Units

`servers` in the config declares units: MCP servers a client may start through
the box, each in containers of its own, apart from the place. A unit has
nothing of the place (no mount of any kind: its work directory and `HOME` are
tmpfs) and no route to another unit or to the place, and it has no network
unless it names hosts. It is listed and started over the offering's server
methods (`connect.Remote.Servers` and `StartServer`), before `make` as after
it, and what it started ends with the session.

```json
{"image": "example/toolchains:latest",
 "servers": [
   {"name": "tracker", "description": "the issue tracker",
    "image": "example/tracker-mcp@sha256:…",
    "command": ["tracker-mcp", "--stdio"],
    "env": {"TRACKER_URL": "https://tracker.example.com"},
    "secrets": ["TRACKER_TOKEN"],
    "network": {"allow": ["tracker.example.com"]}}]}
```

| Field | Meaning |
| --- | --- |
| `name` | 1 to 32 lowercase letters, digits and inner hyphens (required) |
| `description` | what the server is for |
| `image` | the unit's image, on the docker host already: nothing is pulled (required) |
| `command` | the program and its arguments; a bare name is looked up on the image's `PATH` (required) |
| `env` | variables that are not secret, over the image's |
| `secrets` | names of variables of the box's environment whose values the unit is given |
| `network.allow` | the hosts the unit may reach, through the egress proxy; none is no network |
| `runtime` | `runsc` (the default), `kata` or `runc` |
| `user` | the `uid:gid` it runs as; empty is this process's, which may not be root |
| `limits` | `cpus`, `memory_bytes`, `pids`; a zero field takes 1, 1 GiB and 256 |

Pull each unit's image before the box starts (`docker pull`): the box never
does, and a unit whose image is missing fails at its start and may be started
again once it is pulled.

A box that is killed leaves its units' containers, egress proxies and networks.
The next box of the same program and lock directory removes them when it
starts, within two minutes and while it serves, so nothing waits for it; a
running box's are left.

A unit with `secrets`:

- needs `network.allow`, and not the host `*`, since the secret could be sent
  anywhere;
- names its image by digest (`name@sha256:…`) or by content id (`sha256:…`),
  since a tag could be moved to another program after you chose it;
- is given each value from the box's environment at its start: a variable that
  is not set, or is empty, ends the box. The box then removes the variables
  from its own environment, so the docker commands it runs do not inherit them.
  The value is in the environment of the one `docker create` that makes the
  unit's container, never in a command line, and `docker inspect` shows it to
  anyone who can use the docker socket.
- has its standard output and standard error filtered, each value replaced by
  `[REDACTED NAME]`. This is a backstop: a value the server encodes otherwise
  passes.

A config that declares units says which programs get secrets, so it must be a
file of yours, not a link and not writable by others, outside `--dir`.

Each unit's statement, its isolation, network, files, limits and secret
names, is the resource `workspace:///servers/<name>`, and the offering says a
digest of the units' declaration (`serversDigest`), which holds no secret's
value. A client believes the statement as far as it trusts the server: on an
in-process connection, or of a program it started itself. The secrets' values
stay in the box process, whose `/proc/<pid>/environ` still shows the
environment it began with to your user.

Not yet: serving over HTTP.

### A project's own file: workspace.md

A project can say its own rules in a `workspace.md` at its root (and one lower in the tree for a directory
of its own): Markdown with front matter that declares checks (`description`, `build`, `run`, `dir`, `env`,
`timeout`, `reader`, `restore`, `remove`, `services`), the compose file its services come from
(`services.file`, root file only), and a body of context. The format, its closed list of keys and the
readers' words are agentecosystem's `docs/workspace-md.md`; the design is "Where a machine's rules come from"
in agentworkspace's `docs/proposals/behaviours.md`.

- **Who wins, by name.** Your configuration replaces anything of the same name. A project adds checks and
  may not take a name an ecosystem ships (its `go-test` is refused, with a note in the statement). A
  project check that restores nothing is not definitive, and `check`, `check_status` and the statement say
  so ("restores nothing: the files it runs against are the working tree's"); it still runs in a throwaway
  place. `check_status` and the statement say which checks come from which file.
- **Where it is in force.** In a place cloned from your directory, the file the place's pin holds (your
  working tree as you left it, uncommitted edits included), read at `make`; the agent cannot change what was
  read, and a run restores every `workspace.md` from the pin. Not in force, with a note saying why, in mode
  `rw` (the file in your own directory may be an earlier session's), in a place resumed with `from`, and in a
  place that starts below its location. Its body is still shown as project text. A place found again uses what was recorded
  at its first make.
- **Services.** With `services.images` and no `services.file` in the box config, the root `workspace.md`
  names the compose file, read from your directory on disk (not through a link) as you left it; the images
  stay your list. Your own `services.file` wins and keeps its rule. With no `services` member the project's
  services are not started and the statement says so.
- **The body** is the statement's `project_text` member, one item for each file with a body (the root file
  first, then by path), source `declared`, cleaned and cut to 4096 bytes a file, 16 files and 16 KiB in all;
  a cut says `clipped`, and a note says how many files' text was left out. It is rendered after the members
  and before the notes, under a line that says the project wrote it, each line prefixed `  | ` so it cannot
  pass for the statement's own. Not in force or found again, the same text is shown.
- **Switch.** The box config `project_file` is `"on"` (the default) or `"off"` (nothing is read: no checks,
  no services file, no project text); `box.Options.ProjectFileOff` is the same for a Go program, and `(*command.ServicesConfig).ProjectReader(dir)` gives it the reader for `box.Services.Project` that reads the root `workspace.md` and the compose file it names from `dir`, never through a link or a `.git` directory.
- **In place.** `serve --project-file=on` (off by default: a served directory has no one to ask, so the
  setting is the consent) reads the served directory's files at start. Their checks run in place, are
  never definitive, claim `check:project:<first 16 hex of the file's hash>` beside `check:run:<name>`, and
  start no service (a check naming one is left out); the body goes in the statement as `project_text`.

## Language servers

`workspace-mcp serve --language-servers=go,rust [--language-servers-max=N]` (or `all`) offers the set
`workspace-mcp/language`: the tools a model asks a language server with. The
flag is empty by default and then the set is not offered; it is also only offered
over a workspace that can start a process. The ecosystems are those with a
shipped server (agentecosystem's `lsp.Shipped`: go, rust, typescript, python), and
the servers are found by looking through the place for their marker files
(`lsp.Discover`: a `go.mod`, a `Cargo.toml`, a `tsconfig.json` or `package.json`, a
`pyproject.toml`, `setup.py` or `requirements.txt`): each Go module is a server of its
own, except those a `go.work` at the root names, which are one at the root; for the
others the top-most project of a nest. Discovery reads the file system alone, once
when the manager is made (at the first use, or for the statement), and its cuts,
notes and unknown names are in the place statement and in `language_server status`,
a line each. Only gopls has been run against it. The
servers are the project's own tools, and a language server runs the project's
code to analyse it, so naming an ecosystem in the flag is the consent to start its
server. One manager serves the workspace, shared by every session of the server,
and ends with it.

- `language_server {action, ecosystem?, dir?}`: `status` lists every server (state
  off, starting, ready or failed, its command, how many times it was started, for
  a failed one what it printed, and for one stopped to make room what for) and what
  discovery cut or noted; `start` and `stop` act on the named one, or on all. A server
  that failed stays failed until `start`; nothing restarts it. `rescan` runs discovery
  again (after a project is added) and reports the servers added and removed. It stops
  nothing, and the manager cannot change its servers once made, so a changed set is
  refused while a server is starting or ready, with a message naming `stop`; then the
  manager is made again (a set that has not changed leaves everything as it is).
- At most `--language-servers-max` servers run at once (default 4, the library's; the Go
  option is `MaxRunning`): a start past it stops the one idle longest, and the result
  says so with a `stopped:` line, and `status` shows what it was stopped for.
- `definition`, `references {include_declaration?}`, `hover`, each
  `{file, line, column | symbol, occurrence?}`: the line is 1-based and the column
  is in characters; `symbol` is text to find on the line.
- `symbols {file | query}`: a file's symbols, or a search of the workspace's, across
  the servers that are running.
- `rename {file, line, column | symbol, new_name}`: returns the edits and applies
  nothing; the model applies each with `edit`.
- `diagnostics {file?}`: a file's, or with none those of every running server.
  Nothing is pushed: no event, and nothing is attached to the result of `write`,
  `edit` or `bash`. A file the server has not answered for since its last change is
  listed as `unsettled`.

A query starts the server that covers its file when the policy allows it, and
nothing else does (`symbols` with a query and `diagnostics` with no file start none);
a query that starts one says `started during this call: <ecosystem> <dir> (start N)` first (the servers are shared, so another session's start in the same moment is reported too). A start
that is not allowed says so, naming the flag. A Go program that serves the set
itself passes `command.Options.AllowStart` or builds a `language.Provider` with
its own `AllowStart`: it is asked for every start, explicit or a query's, and
under `serve` the flag is the consent. When it refuses a start a query asked for,
the refusal is remembered for that pair: later queries answer "not started: refused
(<reason>); language_server start asks again" without asking, and an explicit
`language_server start` always asks and clears the memory, whatever the answer.

The memory of a refused start belongs to the workspace too. The servers belong to the workspace, shared by every session of the server (they
are kept by the workspace's kind and root, so one root has one manager whatever
workspace value a session holds, and the first value's workspace runs the servers),
so `stop` and `start` act for every session.

Claims never say nothing (a policy reads an empty claim as one that could not say):
`language_server` claims `language_server:status`, `language_server:rescan` or
`language_server:<start|stop>:<ecosystem>:<dir>` for each server (or the bare action
when there is none, or the action is not ours), and the check tools claim
`check:run:<name>`, `check:status` and `check:output`, beside `place:<id>` once a
box's place is made. Claims: a claim may make the manager, which runs discovery (a bounded read of the file system that starts nothing). A query claims the file it reads, and, when the server that covers the
file is off or failed, `language_server:start:<ecosystem>:<dir>` beside it, so a
policy that allows reads does not thereby allow a start; `language_server` claims
`language_server:<action>:<ecosystem>:<dir>` (dir `.` is the root), for each pair
when none is named.

What a server wrote is never trusted to shape a result. It is cleaned of control
characters, DEL, C1 controls and bidi controls, shown on one line where it is a
name, a message or a file, and where it is longer (hover text, what a failed server
printed, a rename's new text of several lines) it is a block under a label of ours
with every line prefixed `  | `, so only the tool's own words begin a line.

Results are text, one location a line as `path:line:col: text`, with a first line
for what the model must know: `started during this call: <ecosystem> <dir> (start N)`, `stopped: <pair>
to start <pair>; at most N run at once`, `not answered: <why>` (and the state, and the
pairs when none covers the file), `the server may be behind`, `truncated: N more` (or
`truncated`), `unsettled: <files>`. A result is at most 100 KiB. The place statement lists the
servers. The box does not offer the set yet: it would need the same flag on the
place's own `serve`, a `language_servers` member in its config, and the server's
binary in the image.

## A remote over ssh

`connect.SSH` is a `Dialer` to the standard tools acting in a directory on
another machine: it runs `workspace-mcp serve` there over ssh, copying the
program there first when it needs to.

```go
target, err := connect.ParseSSH("ssh://me@host:2222/~/src/project")
self, err := os.Executable()
dial := connect.SSH(target, connect.Provision{
	File: self, Name: "dax", Version: version, Prefix: []string{"workspace-mcp"},
}, connect.SSHOptions{Log: log})
remote, err := connect.Dial(ctx, dial, connect.ConnectOptions{
	Name: "dax", Version: version,
	RedialTimeout: 5 * time.Minute, // a reconnection may copy the program again
})
```

The URL is `ssh://[user@]host[:port]/path`. `/~/` is the remote's home. The
path is taken as written, with no percent-decoding, and may not hold a
single quote, `!`, a backslash or a control character. A user or host may not
start with `-` or hold white space, a control character or a character a
shell reads. A URL with a password is refused, without repeating it: ssh takes
none from a URL. The host is what the session records, so an alias of your ssh
configuration keeps an address out of it. The URL carries no other ssh
setting: put `IdentityFile`, `ProxyJump` and the like in `~/.ssh/config`
under an alias.

**What ssh does.** It is your `ssh` with your configuration, and these options
over it: `-T`, `BatchMode=yes` (it asks for nothing), `ServerAliveInterval=15`,
`ForwardAgent=no`, `ForwardX11=no`, `ClearAllForwardings=yes`,
`RequestTTY=no`, `RemoteCommand=none`, `PermitLocalCommand=no` and
`ControlMaster=no` (it may use a connection master that is there, but never
becomes one, since a terminal sharing its connection would be ended with it).
Host keys and authentication are ssh's: a host whose key is not known fails, so
ssh to it once first. ssh is given `HOME`, `PATH`, `SSH_AUTH_SOCK`, `USER`,
the locale and `SSHOptions.Env`, and nothing else of this process's
environment. The `SendEnv` and `SetEnv` of your own configuration still apply,
so what they name reaches the remote.

**What is copied, and where.** The first connection probes the remote (its
platform, home, checksum program, cache and `PATH`) and then, in this order:

1. uses `~/.cache/workspace-mcp/<name>-<version>-<checksum>` when its SHA-256
   is that of `Provision.File` (a development build's name has no version);
2. copies `File` there, when the file is for the remote's platform: into a
   temporary file, whose SHA-256 is checked before it is made executable and
   moved into place;
3. uses the program of the same version on the remote's `PATH` (a development
   build takes none). That program is run only here, when no copy can be made:
   a second ssh command asks its version, within 30 s;
4. refuses, saying the platform and what to install.

The cache must be a directory of yours that no one else can write, and is made
with mode 0700. After a copy, copies of the same program unused for 30 days
are removed. Later connections run the program chosen at once, and probe again
only when it is gone, cannot be run there or, for a copy, has changed: a copy's
SHA-256 is checked before every run of it, so a changed one is not run but
copied again.

**What the remote needs.** A POSIX `sh`; `uname`; `bash` for the bash tool;
for a copy, a Linux or macOS machine on amd64 or arm64, `sha256sum` or
`shasum`, and `ls`, `id`, `mktemp` and `find`. Its login shell may be a POSIX
shell, fish or csh, and what its startup files print is passed over, up to
64 KiB. A program found on the `PATH` must be on the `PATH` of a command that
is not interactive (`ssh host command -v workspace-mcp` shows it).

**What runs there.** `<program> [prefix] serve --dir=<path> --processes
--kind=local --host=<host>`, with `--project` and `--pass-env` when
`SSHOptions` gives them, and `--servers` when the remote has
`~/.config/workspace-mcp/servers.json` (see [Declared MCP
servers](#declared-mcp-servers); it must lie outside the served directory, so
serving a home that holds it is refused). `SSHOptions.LanguageServers` and
`LanguageServersMax` add `--language-servers` and `--language-servers-max`: each
name is checked as an ecosystem name (`[a-z0-9-]+`, or `all`), and naming one is the
consent to start its server on the remote. The serve script first runs the remote
program's `serve -h`, which serves nothing, and a program whose flags do not name
`language-servers` is not run: the dial's error says the remote program does not
serve language tools. `SSHOptions.EcosystemChecks` adds `--ecosystem-checks=<comma list>`
(each name `[a-z0-9-]+`, not starting with `-`, or `all`), and `SSHOptions.Checks` adds
`--checks=<path>`: an absolute path on the remote (`~` is not expanded) to a checks file, never copied from this
machine, which the remote's serve refuses inside the served directory. The probe
looks for `ecosystem-checks` and the `-checks` flag line in `serve -h` only when the field is set (the remote's serve decides which ecosystem names it knows);
the checks run on the remote in place and are never definitive. `--project-file`
and `--servers` are not passed (a project's file needs an ask the remote cannot make).

**How it ends.** Closing the connection closes the server's standard input,
which ends it and the processes it started; an ssh that does not then exit is
terminated and then killed. A network that drops ends ssh at this end within
`ServerAliveInterval` times `ServerAliveCountMax` (about 45 seconds with the
defaults), and the server on the remote ends, with the processes it started,
when its sshd notices. A lost connection is made again at the next request.

One reconnection is given 30 s. One that has to copy the program again takes as
long as the copy does, so on a slow link set `ConnectOptions.RedialTimeout`
longer; five minutes is a reasonable value. A dead connection ends sooner, by
ssh's own `ServerAlive` bound.

## The maker offering

`maker` serves an `agentworkspace.Maker` as seven MCP tools: `make`, `fetch`,
`return`, `abandon`, `discards`, `status` and `sweep`, in that order. Each takes
the method's arguments (`make` the fields of a `MakeRequest`, `fetch` an id and
a `FetchRequest`, the others an id, `sweep` none), and checks its request
before the maker sees it. `make` carries no services (`MakeRequest.Services`) and the offering has no service tools: services are the box's (see [Services](#services)). A method's value comes back as JSON text. An error is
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
  completed with isError, as a failed inline call does: the result is the
  error's text, and the record beside it carries the partial result.

## Packages

- `tools`: the standard tools.
- `maker`: the maker offering, `Set`, over a `workspace.Maker`.
- `toolset`: a tool set's identity and its builder; `Standard` is the
  standard set, `workspace-mcp/standard`.
- `handshake`: the `io.github.christopherdavenport.workspace/offering`
  capability.
- `offer`: the server of an offering, over stdio MCP or streamable HTTP.
- `connect`: its client, and the same sets in process with no wire.
  `Remote.Place` reads the place statement a server serves, and `SSH` dials
  a directory on another machine.
- `place`: the place statement: `Render`, the one fixed text a model reads,
  `Declared`, the ecosystems a local project declares, and `Observe`, the
  toolchains on the place's path.
- `unit`: MCP servers in containers of their own, a box's units. `box` takes
  them through an interface and imports no docker code.
- `command`: `serve` and `box` as a library.
- `bundle`: the standard tools as a toolbundle program.

Changes are listed in [CHANGELOG.md](CHANGELOG.md). Development is in
[CONTRIBUTING.md](CONTRIBUTING.md).

## Reaching `serve` in process

`command.InProcess(ctx, command.ServeOptions{Dir: ..., Processes: ..., Checks: ..., Env: ..., Local: ...}, opts, connect.ConnectOptions{Sets: ...})`
returns the offering of `serve` for those options in this process as a `connect.Remote`: the same sets, tools, statement,
instructions and results as a `serve` in another process, since both are built over one assembly and `serve`'s flags only fill
the same struct. A harness binds sets by the IDs `Remote.Sets` gives and asks for harness sets in `ConnectOptions.Sets`; it
gives the environment of the tools' processes in `ServeOptions.Env` (required; nil is refused) (so that no variable it knows to be secret reaches a command
a model runs) and the local workspace's options in `ServeOptions.Local`. `ctx` ends the offering; `Close` ends it, waits, and
closes the language servers and the workspace.

What does not cross it, as it does not cross any MCP connection: values a caller puts in a call's context (its deadline and
cancellation, the elicitor and progress callbacks do; the elicitor not with `QuestionsAsResults`, below), the Go type of an error a tool returned (it is its text; the peer-place
refusals have `connect.Reason`), and the typed details of a result beyond the failure record.

## A server's questions

A question a server asks in a call goes to the elicitor in the call's context. A harness may have the model answer it
instead, with `connect.ConnectOptions.QuestionsAsResults` (agenttool's `mcpclient.WithQuestionsAsResults`, which says its
limits). It is off by default. The call then completes, not as an error, with the server's questions and a token as its
result, and no elicitor is asked. The model's next call of the tool, with the same arguments, answers them in the argument
`mcp_continue`. Only form questions are offered to the server. `RefuseQuestions` is asked about each question first: true
answers it decline, for what a server must not ask, such as a password. Setting it without `QuestionsAsResults` is an error.

- The option adds `mcp_continue` to every tool's definition. A relay leaves it off, so a question passes through to its own
  client and the definitions stay the server's. `box` does.
- A tool given `mcp_continue` is not marked strict by the client, since a strict schema may not have an optional property.
  The server still checks its arguments.
- A question of a call that runs as a task is answered cancel, and the task's message says so.
- It needs a connection of MCP 2026-07-28: a command's, ssh's or an in-memory one. Over streamable HTTP
  (`connect.HTTPTransport`, so `box --listen` too) the protocol is older and a server asks in the middle of the call.
  Every question is then answered cancel. The call's result says what was asked when the question can be tied to the
  call, which over HTTP is when it is the only tool call in flight on the connection; otherwise nothing says it was asked.
- A question waiting when the connection is lost is gone after a redial. The call that answers it gets an error saying
  the question is no longer waiting.
