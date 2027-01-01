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

## What a rule sees in a bash line

The bash tool's claim (`tools.BashSubjects`) says what a line names, for a
policy to decide on:

- each command anywhere in it, and what a command starts (`env`, `sudo`,
  `xargs`, `bash -c`, `eval`, `find -exec`), for rules on `bash`;
- each file an output redirect writes, for rules on `write`;
- for rules on `read`: each file an input redirect opens (`<`, `3<`, `<>`,
  `$(<file)`), the file `source` or `.` runs, the files given to `cat`,
  `head`, `tail`, `wc`, `grep`, `egrep` and `fgrep`, and those that `git`
  names to `diff` (`--no-index` too), `log`, `show`, `blame` and `annotate`
  (`--contents` too), `cat-file` and `grep`, as a path or as `<rev>:<path>`,
  with `-C` and git's other flags before the subcommand. `<<` and `<<<` open
  no file. A file name written as `$'...'` with an escape that is not read
  (`\56`, `\0`) refuses the line.

A leading `$PWD/` or `${PWD}/` is the directory the command runs in. After a
`cd`, `pushd` or `popd` that the check does not follow (`cd ..`, `cd -- sub`,
`eval`, any in a line that names `CDPATH`), and under `env -C`, where the
command is is not known: a file is then read from the workspace's root too, a
leading `..` dropped. The bash tool runs a line with `CDPATH` empty, so the
person's own does not move a `cd`.

Not covered:

- git output that names no file: `git log -p`, `git show HEAD`, `git grep x`,
  `git stash show -p`, `git format-patch`;
- a directory or a pathspec given to git (`git diff <rev> -- .`), and
  `git archive`;
- a script fed by a here-document, aliases, function arguments, loop words and
  variables, `$(pwd)`, `~+`, `$OLDPWD` and globs (`.en*`);
- `grep -r` over a directory, the files `find -exec` and `xargs` find, and a
  long flag of `grep` cut short (`--reg=x`);
- a link made in the same line, a path through a link outside the workspace,
  `BASH_ENV`, another program's option for a directory (`sudo -D`), and
  whatever another program opens (`sed`, `sort x`, a script).

This holds the plain ways to read a file. A box, not a rule, is what keeps a
command from one.

## What a rule for read sees in a grep

`grep` prints the lines of what it searches, so its claim names a read of
`path` and of each of `paths`, and of where a link among them leads: a deny or
ask rule for `read` reaches it. The read is marked implied, to be held to deny
and ask rules alone, so no allow of `read` is needed. (agentpolicy v0.0.25,
reading a claim itself, also puts such a call to the policy's default.) An
`include` that is one name, no `*?[{\`, is a read of that name under each path,
or from the root if it holds a `/`.

Not covered:

- a search from above a file, with no path or a directory over it, which prints
  the file with the rest, a link to it too;
- an `include` that is a glob or a brace list, and what one name with no `/`
  matches deeper than directly under a path;
- a hard link to the file, which is another file by name, for `read` too;
- the other tools that show a file's lines: `edit` and the language tools.

`exclude` is not taken off, so a rule may ask or refuse over a file the search
would skip. `glob` and `ls` give names, not contents, and claim no read.

## Command

`cmd/workspace-mcp` serves a directory's standard tools over MCP on standard
input and output, for programs other than dax, and runs them one call at a
time from a shell, for a host that gives a model a shell but no MCP.

```
workspace-mcp serve [--dir D] [--processes] [--max-read N] [--place F | --place-json J] [--observe]
                    [--kind K] [--ref R] [--host H] [--instance I] [--project P]
                    [--pass-env NAME]... [--servers F [--serve-servers]]
                    [--holds]
workspace-mcp box --config F [--dir D] [--max-read N] [--allow-rw] [--allow-persistent]
workspace-mcp bridge [--token-env NAME | --token-file F] URL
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

A client that takes no tasks, as any over HTTP, is offered the tool with more
actions: `list`, `output` (what the command printed since the last read), `wait`
(at most 120 seconds) and `stop`, beside `start`. No message comes when the
command ends. A client that takes tasks is offered `start` alone, since its task
tools do the rest. Which it is, the server reads from the session's first
request, so a client that takes tasks declares them there (on `server/discover`)
as well as on its calls.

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

### Holds

A connection's end ends what its session runs. With `--holds` a client may ask
for a **hold** instead (`connect.ConnectOptions.Hold`, an id it chooses): the
session's tools, the processes they started and their tasks then outlast the
connection, and a later connection that asks for the same id finds them. A call
in the foreground still ends with its connection.

The program a client starts is then only the connection. It passes its standard
input and output, byte for byte, to one **holder** process for `--dir`, however
that is spelled, which the first such `serve` starts and which ends once it has
no connection and no hold. The holder is in a session of its own, with none of
its starter's descriptors, and listens on a unix socket in a directory only you
enter (`workspace-mcp/hold` under your cache directory, or
`/tmp/workspace-mcp-hold-<uid>` where nothing can be made there, as for a
container's user with no home, or the path is too long for a socket; beside the
socket are its lock, with its process id, and its log). A `serve` that cannot
reach or start a holder tells its client why (`hold-unreachable`). What to know
of it:

- **One place for each directory.** A `serve` passes to a holder that runs in
  either of those two places before it starts one, so one whose cache directory
  can no longer be written still finds it. Where the cache directory is goes by
  `HOME` and `XDG_CACHE_HOME`, and a `serve` with others cannot know where it
  was: **they are to be the same for every `serve --holds` of a directory**, or
  there are two holders, each with its own holds. Where another user has made
  `/tmp/workspace-mcp-hold-<uid>` first, it is not used, and a `serve` that
  needs it fails, saying so.
- **Environment.** Held work has the environment of the `serve` that started the
  holder, as every `serve`'s commands have it (`tools.DefaultEnv`, without
  credentials), less what belongs to one connection or terminal: `SSH_*`,
  `DISPLAY`, `WAYLAND_DISPLAY`, `XAUTHORITY`, `XDG_SESSION_*`,
  `XDG_RUNTIME_DIR`, `XDG_SEAT`, `XDG_VTNR`, `DBUS_SESSION_BUS_ADDRESS`,
  `TERM`, `TMUX` and the like. A workspace's own variables, such as a
  container's `GOFLAGS`, are there. A `serve` cannot tell them from its
  starter's, so **whoever starts one with `--holds` passes it nothing of its
  own**: what is passed stays with the held work, for every later connection.
  `connect.SSH` passes none; an ssh configuration's `SendEnv` (on many systems
  `LANG` and `LC_*`) and `SetEnv` do. `--pass-env` does not go with `--holds`.
- **A server's secrets.** Of credentials, the holder has only the variables its
  `--servers` file names as [secrets](#a-servers-secrets), from the environment
  of the `serve` that starts it, and each goes to its server alone. A value is
  in the environment of the holder, a process of your user, so a command can
  find it there, as without a hold. A later `serve` is taken whatever its
  values. It says on standard error, by name, a variable with another value,
  whose server keeps the old one until the holder ends, and one the holder was
  started without, whose server does not start until then; one the later `serve`
  lacks is no difference. The holder ends after its last hold, which a client
  that left keeps for an hour or longer, or when you stop it, with its work. No
  value is sent to compare: an HMAC of it under a key new each time. That a
  server cannot be given its secrets is said in the holder's log.
- **One set of options.** A `serve` of the same directory must ask with the same
  flags, and the same contents of the files they name, as the one that started
  the holder, and be the same program. A holder that has no connection and no
  work running gives way to one that differs, as after an upgrade: it ends,
  with its holds and the results they kept, ones nobody has read among them,
  and the new one starts its own. A
  holder in use refuses it, as a refusal of the hold a client reads
  (`hold-server`), with what differs and the holder's process id. Files read at
  start (`--checks`, `--servers`, `--project-file`) are as the holder read them.
- **Bounds.** A hold with no connection is kept for an hour with nothing to keep,
  and for 24 hours while its work runs. A result is seen once a connection that
  has the hold sends a request after it ended, which one that is only not yet
  known to be dead does not: a seen result is kept for an hour after the last
  connection leaves, any other for 24 hours from its end, and none longer than
  that under a connection that stays. At 64 holds a new one ends the one left
  longest with no running work. A Go program sets these
  (`offer.HoldOptions`); `serve` has no flags for them.
- **Ending.** A client ends its hold (`connect.Remote.End`). A stop signal to
  the holder ends every hold and its work. The holds of a directory that has
  been removed can be ended only so: a `serve` of it does not start.
- A container wants an init (`docker run --init`): the holder outlives the
  `serve` that started it, and without an init nothing reaps it when it ends.
- **The boundary is your account.** A hold's id is no secret, and the socket
  asks for none: whoever runs as you, the commands a model runs among them, can
  reach the holder, take or end any hold whose id it has, and start work in it.
- A system whose systemd kills a user's processes at logout
  (`KillUserProcesses=yes`, without linger) ends the holder with the connection.
- The process methods' processes (`--processes`) are still the connection's.

`Close` leaves the hold and `Remote.End` ends it. A `connect.Remote` that joins
again and is refused (`connect.ErrRefused`), the hold taken
(`connect.ErrTaken`) or a holder that does not take it among them, does not try
again: its open tasks end detached, since the workspace has them, or lost where
there is no room for the hold, which is then gone. While the workspace cannot
be reached (`connect.ErrUnreachable`) its open tasks wait, for
`ConnectOptions.RejoinFor`, by default as long as the hold keeps running work
(24 hours), counted from when the workspace was last reached, and then end as
lost, saying that it was not reached. That bounds the tasks and not the
`Remote`: its next call dials again, as the same client, so a hold another
program has joined meanwhile is still refused (`connect.ErrTaken`), and one
that has ended is made anew. A call or a command that was not sent because the
workspace is away says that it did not run.

A join that finds the hold gone ends the tasks as lost, and ends what their
records name as still running. Cancelling a task, or answering its question,
waits no longer than `ConnectOptions.RedialTimeout` (30 seconds) for the
workspace, and then says that it was not done, or may not have been.

Work called lost that way may still be running. It stays in the hold with
nothing following it, until it ends by itself, `Remote.End` ends the hold, or
the hold's bound for running work passes with no connection. `ResumeTask` with
its record finds it again; a session that takes tasks has no other way to it
through `background`, which only starts.

A holder that is alive and says nothing is noticed. The `Remote` pings a
connection that has a hold (`ConnectOptions.KeepAlive`, every 15 seconds by
default) and gives up on one that answers nothing for a minute, calls in flight
or not: long, since giving up fails the calls in flight, and an executor may be
slow under what it builds. `Close` and `End` wait on such a link no longer than
bounds of their own. Over HTTP a silent holder is not noticed.

A `Remote` without a hold is pinged only when `KeepAlive` is set, and then only
over HTTP or where the protocol is older than 2026-07-28: the SDK does not
start its pings under that one.

### Declared MCP servers

`--servers F` declares MCP servers that a client may start in the workspace and
speak to over the connection. It needs `--processes`, or `--serve-servers`
([below](#their-tools-for-any-client)). The file is one JSON
object, with no unknown field and nothing after it:

```json
{"servers": [
  {"name": "db", "description": "The project's database, read only.",
   "command": "/usr/bin/db-mcp", "args": ["--ro"], "env": {"MODE": "ro"}}
]}
```

A name is 1 to 32 lowercase letters, digits and inner hyphens, given once, and
`command` is required. Each server runs in `--dir`, with the environment the
tools' processes have and `env` over it. `env` is for what is not secret, since
it is part of the declaration; a token goes in `secrets`
([below](#a-servers-secrets)). The file says which programs run, so it must lie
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

#### A server's secrets

`secrets` names variables of `serve`'s own environment that one server needs:

```json
{"servers": [
  {"name": "tracker", "command": "/usr/bin/tracker-mcp", "secrets": ["TRACKER_TOKEN"]}
]}
```

- Each is read when `serve` starts. One that is not set, or has no line of 8
  bytes or more, stops its server alone: the server is still declared, starting
  it fails with an error that names the variable, and `serve` says so once on
  standard error (with `--serve-servers`, in the place statement too, among the
  servers left out). What is wrong in the file ends `serve`: a name that is no
  variable's, one named twice, one in `env` too, one `--pass-env` names.
- That server is given it. The tools' commands, the process methods and the
  other servers are not, whatever the name looks like, so `--pass-env` may not
  name it; nor may the entry's `env`.
- What the server writes, on standard output and standard error, has each value
  replaced by `[REDACTED NAME]`. This is a backstop: a value it encodes
  otherwise passes.
- The digest covers the names, and no value.
- With `--holds` the variables go to the holder, and a renewed value waits for
  the holder to end ([Holds](#holds)).

A client that can run commands here runs them as the same user as the servers, so
a command that looks for a value can still find it, in `/proc` for one. `secrets`
keeps it from being handed out and from the record, and promises no more.

#### Their tools for any client

A client starts a declared server through this module's own methods, which a
client that knows only MCP does not have. For such a client `--serve-servers`
starts the servers with `serve` and offers their tools beside the others, each as
`<server>__<tool>`. It is off by default, and with it `--servers` does not need
`--processes`.

- The client's first answer waits for the servers to start, all at once and for
  20 seconds at the most. One that does not start is left out, and a line of the
  place statement (the server's instructions) names it. Why goes to standard
  error, with what the servers write there, each line after its server's name.
- A tool that cannot be served is left out too, and counted in that statement: one
  whose whole name is not 1 to 64 of `A-Z a-z 0-9 _ -`, one listed twice, one
  with a schema that is not an object's or with more than 32 KiB of description and
  schema, and what comes after a server's first 256.
- The tools are those listed at the start. A server that ends is started again by
  the next call, whose result says so. Where several sessions share one `serve`,
  only that call's hears it, though what the server held is gone for all. A tool
  that its server has changed since is refused until `serve` starts again.
- What a server says for itself does not reach the client, which would take it as
  this server's word: its questions, instructions, titles, and the hints and claims
  of its tools. Every tool is listed as one that may destroy, reads what others
  wrote and sends what it is given. Its descriptions, its schema's among them, are
  the server's text, without control and direction characters; a tool that names a
  property with one is left out. The values of its schema (`const`, `default`,
  `enum`, `examples`) and what a call answers are as the server gave them. Its resources,
  prompts, events and tasks are not served either: a call answers when its work is
  done. A client that can start the servers itself loses none of these, so do not
  give it the option.
- To the client's permissions a server's tool is one more tool of this server.
- The servers end with `serve`, and what they started with them, but for a process
  that left its server's process group (`setsid`), which is left running. A `serve`
  that is killed (`SIGKILL`) ends none of them.

#### A server reached by URL

`workspace-mcp bridge URL` is an MCP server over standard input and output that
is the streamable HTTP server at URL. Declared with `--servers`, it makes that
server one of the workspace's: the requests leave from the workspace, over its
network, and the token is read there.

```json
{"servers": [
  {"name": "tracker", "command": "workspace-mcp",
   "args": ["bridge", "--token-env", "TRACKER_TOKEN", "https://mcp.example.com/mcp"],
   "secrets": ["TRACKER_TOKEN"]}
]}
```

The bridge passes the messages on as they are, both ways: calls, progress,
cancels, the server's questions, list changes and what it does not know. It is
not a client of its own, so the program that starts it is what the server
speaks to.

- The token is read at each start, as a rule from `--token-env NAME`, a variable
  of the workspace's environment, and else from `--token-file F`. A `--servers`
  entry gets the variable as one of its [`secrets`](#a-servers-secrets). One
  newline at the token's end is cut, and sent as `Authorization: Bearer`. It is at
  least 8 bytes, with no control character. Without either flag none is sent.
- The token goes to the URL's scheme, host and port only. A redirect to another
  origin is refused, and nothing is sent there.
- The token is replaced by `[REDACTED token]` in what the bridge writes, should
  the server quote it. A value the server writes in another encoding passes.
- The bridge's errors name the URL's origin, never its path or query, which may
  hold keys. The URL is a plain argument of the entry, so a key in it is in the
  declaration and in the process list: give a secret as the token.
- `http` and `https` are both taken. Over `http` the token travels in the
  clear, to a proxy too. The proxy variables of the environment
  (`HTTPS_PROXY`, `HTTP_PROXY`, `NO_PROXY`) hold, which in a box are the network.
- On a 401 the bridge ends, and a client that is still connecting is given the
  reason as the answer to its `initialize`. What reads a new token depends on
  where the old one came from: a `--token-file` is read by the next start, but a
  variable is what the bridge was started with, so a new value takes effect only
  when what serves the workspace is started again with it.
- The bridge also ends when the server no longer has the session, when the
  stream of a call is cut and cannot be resumed, and when standard input ends, after ending the session. Calls still open then are
  dropped, unanswered.
- The bridge sends nothing a second time; a server's own 307 or 308 to its own
  origin has the POST sent again. A tool call that failed says which it was: not
  sent to the server, refused by it (so it did not run), or possibly run, when
  its answer was lost on the way.
- Calls are sent beside one another, so they may reach the server in another
  order than they were made.
- What the server says with no call open comes on a stream of its own, opened
  before the server is told that the session is initialized. A server that
  offers none (405) is left alone; another refusal is logged once. An event too
  long to take is logged and skipped.
- It does no sign-in (OAuth) and speaks no HTTP+SSE of before 2025-03-26.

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
processes running. Of `serve`'s `background` a client can have them ended later:
it keeps the ref the process's task has and looks for the task again on the next
server over the directory (`connect.Remote.ResumeTask`). Only a process that shows
in its environment the mark `serve` started it with (`AGENTWORKSPACE_PROCESS`) is
ended so. A process that starts its own session (`setsid`) is outside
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
| `allow.groups` | a session's `make` or `derive` may put its place in a group (see [Groups](#groups)); the config must then be a file of yours, as one with `fetch_allow` must |
| `network.internet` | `off` (the default: no route out), `allow` (the hosts in `network.allow`) or `on` (any public host, on ports 80 and 443 only: the proxy's `*` names no port); `allow` and `on` go through an egress proxy |
| `network.allow` | the hosts an `allow` network reaches, as the proxy's allow list takes them: a host, `*.domain`, or `*`, each with an optional `:port`; required with `allow`, refused with any other `internet` |
| `fetch_allow` | hosts a `fetch` may reach beside those its ecosystem ships with, by ecosystem: `{"go": ["storage.example.com"]}`; none by default (see below) |
| `servers` | the box's units, the MCP servers a client may start beside the place (see [Units](#units)) |
| `checks` | the named checks the model may run over a snapshot of its place (see [Checks](#checks)) |
| `language_servers` | the ecosystems whose language servers a session may start in its place, or `["all"]` (see [Language servers in a box](#language-servers-in-a-box)); none offers no language tools |
| `peers_max` | how many derived places the server's sessions hold at once; zero is 4 (see [Derived places](#derived-places)) |
| `language_servers_max` | the most language servers running at once in a place; zero is the library's default |
| `services` | containers that run beside each place, from the person's compose file: `{"file", "images", "ready_seconds", "volume_bytes", "max"}` (see [Services](#services)); `file` may be left out when the project's `workspace.md` names it; absent offers none |
| `project_file` | `"on"` (default) or `"off"`: whether a project's `workspace.md` is read (see [A project's own file](#a-projects-own-file-workspacemd)) |
| `check_kept_runs` | how many runs' output the maker keeps for each place; zero is the maker's default (8). The box reads the number back from the maker, which the result reports and `check_output` expires by |
| `check_clip_bytes` | how much of the end of a command's output a check's result carries; zero is 4096 |

A place's ecosystems are those of the shipped ones that the `--dir` project is
(its `go.mod`, for one), at its root or in a directory below it (agentecosystem's
`Detect`), found when the server starts. A project below the root brings what
one at the root does: the host's caches of its ecosystem are laid into the
place, its offline variables are set there, and `fetch` may ask its registry's
hosts. The search goes level by level, at most 12 directories down and 5000 in
all, skips `node_modules`, `vendor`, `target`, `dist`, `build`, `venv`,
`__pycache__`, `testdata` and names starting with `.`, and of a nest counts only
the top; files git ignores or does not track count too, as do those in an example
directory. The
names are in each `make`'s request, in the place statement and, with their
files, on a line of the server's log at start, for you to see. A persistent
place found again keeps the ecosystems of its first make; return or abandon it
for new ones. `fetch` brings in the dependencies of those ecosystems through the
fetch proxy, which is always set, whatever `network.internet` says.

A fetch reaches only its ecosystem's registry (`proxy.golang.org` and
`sum.golang.org` for go). One that fails at another host names at most five hosts at
which it may have been refused, and the setting that allows one, `fetch_allow`: a map
of ecosystem to hosts, empty by default. The hosts are read from what the tool
printed, which a project's files can shape, so a host is named there because the
project asked for it and not because it is safe. An entry opens the whole host, on
ports 80 and 443. It is one plain name in lower case: no wildcard, scheme, port,
path or IP address, and no name ending in `localhost`, `localdomain`, `local`,
`internal` or `svc`. A name with other letters than a to z is taken, and shown, in its
`xn--` form alone, so one that only looks like a name you know shows as `xn--`. The
names are checked at start; that a name leads to a public address is checked by the
proxy at each connection. An ecosystem that is not a shipped one is an error at
start. Allow only a host you trust with what the project holds: a fetch runs the
ecosystem's tools over the project's manifests, which could name an address there.
For that reason a config with `fetch_allow` must be a file of yours, not a link,
with no second hard link, not writable by others and outside `--dir`, and no file
of a project can set it. It holds for places made after it: a persistent place
keeps the hosts of its first make.

A session serves these tool sets, one **set for the harness** only when it asks for it
by ID (see below), one more when checks are configured, and the
language set (`workspace-mcp/language`) when language servers are.
`workspace-mcp/place` holds `make`,
`return`, `abandon`, `status` and `discards`. `workspace-mcp/fetch`
holds `fetch`. `workspace-mcp/check` holds `check`, `check_status` and
`check_output` (see [Checks](#checks)). `workspace-mcp/service` holds `services`,
`service_logs` and `service_restart` when services are configured (see [Services](#services)). `workspace-mcp/standard` holds
the standard tools, relayed into the place. The place's statement is the
resource `workspace:///place`.

**Sets for the harness.** `workspace-mcp/places` (`derive`, `reopen`, `bring`, `land`, `drop`, `derived` and
`sweep`: see [Derived places](#derived-places)) is marked for the harness in the offering (`harness: true` on the set's
entry, `handshake.SetID.Harness`). A session is served, listed and offered such a set only if its client named the set's
ID at initialize (the `sets` member of `handshake.Asked`; `connect.ConnectOptions.Sets`, or `connect.InProcessAsking` in
process). A tool of a set the session did not ask for is not listed, the offering does not name its set, and a call to it
is refused with "this tool is not available to this session", in words that name no set. A client that says nothing (an
older one) is served everything that is not for the harness. This is a declaration by the client, not a security
boundary: a place's id is a name and not a secret, and it is the client's duty not to show these tools to a model. The box
also refuses a tool of the place's program that is named as one of the box's own (harness sets included, asked for or
not): it is not relayed, and the statement says so. The maker offering's `workspace-mcp/maker` set (every tool but
`fetch`) is for the harness too, with `fetch` in `workspace-mcp/maker-fetch`; `connect.Maker` needs `connect.MakerSetID`
asked for.

A session ends by returning its place, unless the place is persistent (it keeps
running and is released) or was derived or reopened (it rests). The box does not sweep places
when it starts: a harness that asked for `workspace-mcp/places` calls `sweep`, before `make`, to recover or remove
what a crashed run left. It settles every dead run's place in the box's state
directory, which other programs of yours share unless the config gives the box
its own.

Give a box time to end. It returns its place after its input closes, once the calls still under way have answered, or at
once at SIGINT or SIGTERM; a further signal does not cut the return short, but SIGKILL does. A stdio client that sends
SIGKILL a few seconds after it closes the input, as many do, can leave the place's container running, or its work not
yet landed. Nothing is lost by it: the place's state directory says how far its return came, and the next `sweep` of a
box with that state directory finishes it. A harness that cares calls `return` itself, waits for its answer and then
hangs up.

`workspace-mcp box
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
their own, but one with no Go file. The config member `ecosystem_checks` is `"all"` (the default), `"off"`, or a list of ecosystems;
`box.Options.EcosystemChecks` is the same for a Go program (`Enabled`, and `Kinds` to keep `test` or `vet`).

The checks are derived at `make`, before any call of the model, from the place's tree through the place's own
files: for a place just made that is the tree as pinned. A persistent place found again, a derived one and a reopened
one run the checks recorded when the place was first made, not what their own files say now (see below for when there
is no record); a place started below its location derives nothing, and says so. In a place resumed from a branch
(`from`) they are read from what an agent may have written there, and no pass of one is definitive. A check you
configure by the same name replaces the derived one. Each check's line in the statement and in `check_status`
says where it comes from and what protects it: `check go-test: <what it does> (from the go project in <dir>; your
tests are restored from the commit you started at: **/*_test.go, **/testdata/**)`. Restoring alone protects the
tests, so `refuse_writes` is off for a derived check; to turn it on, name the same check in `checks` with
`refuse_writes` and the plan you want. The tool description is fixed before the place exists, so it says that
derived checks are added at `make`; `check_status` names every check.

A check's `reader` (`exit`, `go-test-json`, `cargo-test`, `js-test`, `pytest`, `tap`, `junit`) reads the run step's output here, outside the place:
the result gains `tests: {passed, failed, skipped, failures: [{package, test, output}], more_failures, truncated,
unparsed}`, at most 20 failures with the last 1 KiB of each one's output, cleaned of control and bidi characters
and in a `  | ` block; `check_status` carries the counts and the failing names. The exit status still judges: if
the reader and the status disagree, a note says so. If the place's image lacks the toolchain, a command's exit
127 becomes a note that the image has no `go`. In a place with no pin the derived check still runs, restoring
nothing, and says the tests were NOT restored and `definitive` is false. `serve --ecosystem-checks` does the same
over the served directory, in place (see Checks in place).

What a pass means, and what it does not: it means the commands ran over the tree it names with the person's tests laid
back, every test the person's files declare at the start was reported run (for Python the list is of test files, each to report a test), and none of them skipped itself. It does not defend
against a test process that deliberately forges the test tool's event stream, nor against a test whose own body can skip
(`t.Skip` in it) being made to skip by source the model changed; a test that skips through a helper the person wrote shows as
`skipped_unexpectedly` too, which is a visible false finding by design. A test that skips *itself* in the person's own body
is accepted. A pass is "definitive" only in the narrow sense the result says, never a proof of correctness.

A Go check runs on the Go version the project asks for: the installed go, or the newer one its `go.mod` (or `go.work`)
names, taken from the module cache or downloaded where `GOPROXY` allows. A box sets `GOPROXY=off`, so there the
shared module cache has to hold the newer one, or the check fails.

A Rust project gets `rust-test`. A Node project with a lockfile of npm's or pnpm's, or with none, gets `typescript-test`: vitest, jest or
`node --test`, as its `test` script names (agentecosystem's `docs/node-checks.md` has the rules); one with a lockfile of
yarn's or bun's gets none. With no lockfile a pass is not definitive: the versions are whichever the cache holds. In a box the
dependencies are first installed from the lockfile, offline, so the packages have to be in the cache of the server's
machine or brought by a `fetch` into the place (with pnpm 11 and later a fetch does not help yet). In `serve` nothing is installed, since `npm ci` removes `node_modules`. The build step then runs the `build`
script of the workspace members the tests need, or the project's `pretest`: project code, which in `serve` writes your own
`dist`. A build script runs with your tests already laid back. In a box a test it changed is put back before the tests
run, and a note says so; in `serve` it is not. Either way its other output is what the tests run over, so read a changed
build script as you would a changed test. Where no `test` script is understood, `npm test` or `pnpm test` runs as it is; one member's that is not
is left out. Either way a pass is not definitive, with the reason, as it is where a `package.json` changed or appeared
that no check was made from. An
install that fails fails the check, and is not definitive, unless the lockfile is out of step with `package.json`.

A uv project whose `uv.lock` holds pytest gets `python-test`: pytest in the project's `.venv`, judged by the report it writes.
In a box `uv sync` first installs every package, extra and group from the lockfile, offline, so the packages have to be in
the machine's uv cache or brought by a `fetch`. In `serve` nothing is installed: run `uv sync` yourself, or the check fails
with no interpreter at `.venv/bin/python`. In a box a `pytest.ini` or `pytest.toml` you did not have is removed for the run,
since it would outrank `pyproject.toml`. Each test file has to report a test, run or skipped; which tests a file holds is
not read. Where the project's pytest settings choose among its tests no such list is made, and a pass is not definitive.
A pip or poetry project, a lockfile without pytest and one with conflicting extras or groups get no check.

A project that was found and gets no check is named with why.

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
replace or require lines") and so does the return's check line (`manifests_changed`). The box records the derived
checks of a place's make, whole (commands, the paths restored and removed, the tests each holds a run to): a place found
again, a reopened one and a place derived from it (which gets a copy of the record) run those, of the ecosystems and
kinds enabled now, whatever the agent has since changed in the files (lists of tests over 256 KiB in all are not kept:
such a check is not held to a list there, and says so). A project that has no check in the record gets none and is
named in the statement, and a recorded check whose project marker is gone (the model deleted `go.mod`) stays, and the
statement says the marker is gone. With no record (an earlier version's place, a record pruned, or no `state_dir` and a
server restarted) the checks are derived from the place's own files and no pass of one is definitive. The record is in
memory and under `<state_dir>/box-kept` when the config has a `state_dir`; it goes when the place is returned,
abandoned, dropped, landed, brought or found over by a sweep, and when the server starts the records of places that are
gone (with `PlaceExists`, as `box` sets it; without it, those older than 7 days) and the oldest beyond 256 are pruned.
With ecosystem checks on, a project's `workspace.md` check in a place found again with no recorded checks is not
definitive either, since its environment is then read from the place's own files.
In `serve`, a derived check's program is resolved at start to an absolute path on this
machine's `PATH` (serve is local, so the host's lookup is the one the commands use), the description says which program it
runs, and a program that resolves inside the served directory, or is not found, leaves that check out with a note.

### Checks

`checks` in the config names checks: `{ "<name>": {"plan": ..., "refuse_writes":
bool, "description": "..."} }`. A name is `[a-z][a-z0-9_-]{0,39}`. The plan is
agentworkspace's `Plan` as JSON: a `build` step (commands run in one container,
which may run project code), a `run` step (each command in a container
of its own, where the person's tests run), the `restore` patterns laid over the
tree from the pin, before the build and again before the run step, the `remove`
patterns, and bounds. What else a build writes stays, so a hostile one can still
forge a pass. Paths are relative to the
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
- With more than 12 checks, `check_status` gives in full only those that ran,
  are running or were tried in this session. `not_run` names the others and
  `note` says how to see them. `check_status {dir}` gives in full the checks
  with a command that runs at or below `dir` (a command with no `dir` runs at
  the root), and no others. The report repeats `dir`, and its `done` and
  `definitive` are of those checks alone, which `note` says. A `dir` with no
  check gives an empty list, and `note` says so. The list
  in the `check` tool's description and in the place statement names at most 12
  checks, the first by name, and says how many more there are. The same holds in place.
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

A run is named by the git repository that holds the directories its commands run
in (`dir`, the root when empty), so a served folder that is no repository can hold
several. One behind a link the workspace follows (`workspace.WithFollowLinks`) is
named by the link, and a command there runs with `PWD` set to its path by the link,
so that `go` finds a `go.work` beside the link. Its `trees` give that repository's path and tree name:
the commit HEAD is on and the content hash of every file `git ls-files` lists (the
tracked files and the untracked files the ignore rules do not hide), the text of a
symbolic link (never followed), listed from git with NUL separated names and hashed
here, through the workspace, so no filter, textconv or hook a repository names ever
runs and no file name passes a shell. It writes nothing. So `tree_is_run` flips when
a listed file is written between the run and the status. It does not cover: files git
ignores (fixtures, `.env`, anything `.gitignore`, `.git/info/exclude` or
`core.excludesFile` hides), changes inside a nested repository or submodule, a
sibling repository reached by a `replace` or a `go.work`, or a
change of mode alone; and a tree of more than 20000 files, a file of more than 32 MiB
or more than 256 MiB in all is `unknown`. Every result, `check_status` and
`check_output` included, says `definitive: false` and why (`not_definitive`), so a
`done` in place is not a proof; `check_status` also says what the name covers. A
repository whose own configuration would run a program (a filter, a fsmonitor) is
not read. A submodule is named by its own repository. A repository whose work
tree (`core.worktree`) is not the directory that holds its `.git` is not named. A
run has no tree name when its commands run in several repositories,
in a directory that is in none, or in one its repository ignores (a tracked file
there does not change that); the run's `notes` say which. A repository whose top is
above the served directory is not read for a name. `tree_is_run` is then
`unknown`, with the reason, and nothing is guessed. A directory that is ignored
after its run is `unknown` too. The tree is named before the run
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

### Derived places

No place belongs to another session or place. A session has one place, and gets it by one of three calls:

- `make`: a new place over the location the server serves.
- `derive {from}`: a new place from a snapshot of the place `from`, which a session of this server holds. It is never
  wider than its source, and a derived place can be a source. The source goes on, returns or is abandoned without
  regard to it, and the derived place works on.
- `reopen {place}`: a derived place that rests, which no session holds.

`derive` and `reopen` answer as `make` does (`made`, `found`, `place`) and are refused, as a second `make` is, in a
session that has a place. A derived or reopened place rests when its session ends, its `abandon` ends it, and its
`return` holds its work: nothing lands in the person's repository until it is brought or landed, which its statement and
the return's notes say. They need a maker that derives and keeps places (`workspace.Deriver` and `PeerPlaces`;
`BringerAs` for `bring` and `HeldLander` for `land`; the docker maker has all four). A maker without one is refused
naming what it does not support.

The other tools of the set `workspace-mcp/places` work in a session with or without a place, `bring` excepted:

| Tool | Does |
| --- | --- |
| `bring {from, as}` | brings the held work of the returned place `from` into this session's place as branches `brought/<as>/<branch>`, and ends `from`; merging them is git's. It answers the maker's `Brought`: the repositories, refs and oids |
| `land {place}` | lands a returned place's held work in the person's repository now, on branches, as a return does, and ends the place. It answers the maker's `Returned` |
| `drop {place}` | ends a place nobody holds, with its work. It answers the maker's `Dropped` |
| `derived {of}` | lists the places derived from `of`, as the maker has them: ids, states, held heads |
| `sweep` | finds the places left behind and recovers or removes them |

The ids are the client's to keep, in its own record. An id is a name and not a secret: what limits an agent is which
tools it is shown, so these tools are for a harness alone. `drop`, `bring`, `land` and `reopen` are refused while a
session holds the place; `derive` needs its source held. The server holds at most `peers_max`
(`box.Options.MaxDerived`, 4) derived places at once; the maker's own cap bounds the places nobody holds. A derived or
reopened place has the checks and project text recorded for its source or itself, not what its own tree says, and a
run is over the place itself with the person's tests restored from the pin. Each call claims
`place:<id>` and `places:<tool>`.

A refusal of these tools carries a fixed reason code beside its sentence, so a client does not match text: `in-use` (a
session holds the place, or it is not resting), `gone`, `cap`, `not-served` (the maker does not support the call) and
`not-derivable`. It is the `reason` member of the result's failure record: `connect.Reason(err)` reads it from an
executor's error, over the wire or in process. A client made with `mcpclient` asks for the record: see
[Connecting with mcpclient](#connecting-with-mcpclient).

A config that still names `place_argument` or `place_idle_seconds` loads, whatever their value, and the box says once on
standard error that they are gone and do nothing; a later release refuses them as unknown members.

`serve --ecosystem-checks=<list|all>` (and `command.Options.EcosystemChecks`; `check.InPlaceOptions.Derived`
for a harness building the set in process) derives the checks of [Checks from the ecosystem](#checks-from-the-ecosystem)
from the served directory's projects when it starts. It is off by default, since it runs project code on this
machine as you. Each derived plan is passed through an in-place form: its `restore`, `remove` and `baseline` are
dropped (they are the ecosystem's, not yours, so not refused as yours would be), and its line says "runs your tests
as they are now; nothing is restored, so a pass is not definitive". A `--checks` entry of the same name replaces a
derived one. A derived check's run also claims `check:derived:<ecosystem>`, so a harness can ask before the first
run; the output claim is unchanged. A directory with no project offers the set all the same, and the statement
says so.

#### Checks found when asked for

A folder of many repositories or worktrees holds more projects than are listed at the start. `check_status {dir}`
with a `dir` in which no derived check runs finds the project that holds it, adds its checks and gives them in
the same answer; `check` then runs them by name. `dir` is relative to the root. A Go program sets
`check.InPlaceOptions.Find` to the ecosystems. A box only filters by `dir`.

- The directory must be in a git repository of the workspace that does not ignore it, and one whose
  configuration would not run a program. The project is the nearest at or above it in that repository. `note`
  says which directory it is in, or in one sentence why nothing was found.
- A Node project is not found, since its check is read from a script that may have changed since the start.
- A found check's run claims `check:found:<dir>:<kind>` (`.` is the root), not `check:derived:<ecosystem>`, so a
  yes to the listed ones does not cover it. A run of a name the server does not know yet claims
  `check:found:?:<name>`. To allow found checks for good, write a rule for `check:found:*`.
- `check_status` claims `check:status:<dir>` with a `dir`, since finding reads the directory. A rule names the
  directory asked about, not the project it lies in. A project whose directory holds `*`, `?`, `(`, `)` or `:`, or
  would not read in a question as it is named, is not added.
- The programs are those looked up at the start. A check's tests are listed when it is found, and its line says
  when. A name stays with its directory for as long as the server runs.
- The checks of at most 16 found projects are kept: past that those of the oldest with none running are dropped,
  and `note` names them. Asking for their directory finds them again.

### Groups

Places can share a network of their own, so that a server one agent runs is reached from another's place. With
`allow.groups` in the config, `make` and `derive` take two arguments, given together:

- `group`: the group's name, which every member's call gives.
- `member`: this place's own name in it. The others reach it at `<member>.internal`, on any port a server there listens
  on at `0.0.0.0` (not `localhost`). A name another member has is refused.

Members reach each other and nothing else that way: not this machine, the home network, another group or the internet. What
each reaches besides, `network` above, is its own, and the egress proxy of one serves no other. A member that was
taken over can attack the rest of its group, which is what a group accepts; two that work together can also share what one
of them may reach.

Each session has one place, so a group needs a server with several sessions, `--listen` below, and lives within that
one server: another server's group of the same name is another network. Within the server it is not one client's:
**any session `--listen` admits may join any group by its name**, and so reach its members. Give clients that are not to
reach each other a server each, or leave `allow.groups` off. The first member makes it, the last to leave
takes it away, and `sweep` removes one that a killed server left. It needs the runtime `runc` and mode `clone`, not
persistent. A place derived from a member is in no group unless its own `derive` names one, and a place that rested is
in none when it is reopened. The place's statement names its group and its own name, never another member's: tell an
agent whom to call. A call that names a group claims `group:<name>` besides what it claims otherwise.

### Serving many connections

```
workspace-mcp box --config F --listen ADDR [--token-file FILE] [--session-idle 30m] [--max-sessions 16] [--no-stdio] [--exit-with-stdio=false]
```

`--listen` makes the one box server reachable by many connections at once, over MCP's
streamable HTTP, on this machine: `127.0.0.1:PORT`, `[::1]:PORT`, `localhost:PORT` (port 0 picks
one) or `unix:/absolute/path.sock`. Any other host is refused at start. Each connection that
initializes is a session of its own, with a place of its own, as a stdio session is; the server
process holds them all, so a place one connection holds can be derived from by another.

- **Where it listens.** The address bound and the token file are written to stderr, one line each
  (`box: listening on http://127.0.0.1:41873/`, `box: token file /path`). Never a token.
- **The token.** `--token-file` is required with a TCP address and optional with a unix socket (its
  mode, 0600, is then the gate). If the file does not exist it is made, 0600, holding 32 random
  bytes in base64url; if it exists it must be a regular file of your own, not readable or writable
  by group or others, and not empty. It must lie outside `--dir`. Every request must carry
  `Authorization: Bearer <token>` (compared in constant time) or waits a fixed second for its 401 with no body, on
  the probe path too, at most eight at once; beyond that it is answered 429 at once. A valid bearer is never stalled by
  the waiting ones.
  Give the token to another harness by the file, never in a place, a command line or a result.
- **Only this machine, and not a browser.** A request with an `Origin` header or a `Sec-Fetch-Site`
  other than `same-origin` or `none` is refused, and over TCP the `Host` must be `localhost` or a
  loopback address. A unix socket is created 0600 in a directory that exists, is yours and is not
  writable by group or others; not an abstract name, not a path over 100 bytes, not inside `--dir`;
  a stale socket file (one that refuses connections) is replaced, anything else at the path is
  refused; it is removed at the end.
- **When a connection ends.** A session ends when its client deletes it, or is idle for
  `--session-idle`. A session is active, and its idle clock stops, while any holds: a request of it
  is in flight (a POST, a DELETE, or its open GET event stream), a task it started still runs (a
  `check`, a `background` process, a return), or a process started through it with the process
  methods is alive. Only a client that takes tasks has tasks, and over HTTP none does: there a `check`
  or a return is a request in flight until it ends, but a `background` process does not keep the
  session active, and it ends with the session. The clock
  starts when none holds and again at any new activity; a session that only sent `initialize` is
  idle from then. Note that an SDK client keeps a GET stream open while it is connected, which is
  activity: a client that stays connected is not idle. At the bound a **persistent** place is *left* (no return, no
  abandon, as a harness that crashed leaves it) and found again by the next make; a derived or reopened place rests; a
  **throwaway** place ends as a hang-up of a stdio client ends it, since an idle session has nothing running in it: its
  work is returned to the person as at any end. Either way the `--max-sessions` slot is freed. Past `--max-sessions` a
  connection is answered 503. At SIGINT or SIGTERM (or the stdio client's end, below) the listener stops and every
  session ends as a stdio session's end does.
- **Standard input.** With `--listen`, a terminal or `/dev/null` as input is not served: the process
  serves the listener until SIGINT or SIGTERM. A piped input is served as one more session,
  and with `--exit-with-stdio` (the default) everything ends when that client does,
  and the process exits. A place at rest stays with the maker, to be reopened, or returned and later landed by a sweep.
  `--exit-with-stdio=false` keeps the listener. `--no-stdio` never serves input.

A Go program serves the same over its own listener with `box.Server.HTTPHandler`, and
connects to a server of its own in process with `box.Server.Dial`.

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
  tell a check run, a restart and a derive. Any other failure is one sentence with a reference,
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
| `secrets` | names of variables of the box's environment whose values the unit is given; a value needs a line of 8 bytes or more, a PEM block's BEGIN and END lines not counted, or the unit does not start; neither those two lines nor a shorter one is redacted by itself |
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
when the manager is made (at the first use, or for the statement), lists 16 projects
at most, the least deep, skips directories whose names start with a dot, and its cuts,
notes and unknown names are in the place statement and in `language_server status`,
a line each. Only gopls has been run against it. The
servers are the project's own tools, and a language server runs the project's
code to analyse it, so naming an ecosystem in the flag is the consent to start its
server. One manager serves the workspace, shared by every session of the server,
and ends with it.

A call of a query that names a file looks for the project that holds it in its git
repository, the nearest `.git` above it (`lsp.Locate`), and adds its server when it
lies deeper than the server that covers the file now, or none does: a worktree or a
nested repository under a project at the root, or a module discovery did not
reach. A file of a listed project adds nothing. A project is added only when git
says its directory is in a repository inside the workspace that does not ignore it, and
whose configuration the tree naming would read (see Checks in place); any other
answer, an error or five seconds gone among them, adds none. A file in no
repository, such as one of a module cache, adds none. The project is added while
the call's claim is made, so its start is asked about as
`language_server:start:<ecosystem>:<dir>` like any other; for a client that never
claims, as the call runs. When the repository is not taken because its
configuration would run a program (git-lfs installed in it, say), the answer says
so. A project git would not have is remembered, so git is asked once, until a
`rescan`. A directory whose name would not read in a question as it is (a newline,
a control character, a run of spaces) gets no server. `status` marks an added
server, `start` and `stop` name it, and `rescan` keeps it while its directory is
there. A server above an added one may still list its files in the diagnostics of
the whole place. The servers are shared, so every session sees it, also when the
claim that added it was denied. An answer that no server covers a file lists 12
servers at most.

- `language_server {action, ecosystem?, dir?}`: `status` lists every server (state
  off, starting, ready or failed, its command, how many times it was started, for
  a failed one what it printed, and for one stopped to make room what for) and what
  discovery cut or noted; `start` and `stop` act on the named one, or on all. A server
  that failed stays failed until `start`; nothing restarts it. `rescan` runs discovery
  again (after a project is added) and reports the servers added and removed; the ones
  added for a file are kept, and are not counted as removed; one whose directory is
  gone is removed, or, while its server runs, kept and said to be gone. It stops
  nothing, and the manager cannot change its servers once made, so a changed set is
  refused while a server is starting or ready, with a message naming `stop`; then the
  manager is made again (a set that has not changed leaves everything as it is).
- At most `--language-servers-max` servers run at once (default 4, the library's; the Go
  option is `MaxRunning`): a start past it stops the one idle longest, and the result
  says so with a `stopped:` line, and `status` shows what it was stopped for.
- `definition`, `references {include_declaration?}`, `hover`, each `{symbol}`: a
  name alone (`Name`, `Type.Method`, `pkg.Name`), looked for in the workspace. A
  name several symbols have is answered with the list of them, a line each. `file`
  narrows it to a file (which also finds a local variable) or a directory's project;
  `line` with `symbol`, or with `column` (1-based, in characters) in its place, is a
  position. `definition` shows the declaration's source with the comment above it, and
  `references` the function each use is in.
- `symbols {file | query}`: a file's symbols, or a search of the workspace's (with a
  directory as `file`, of that project's), those of the very name first, across the servers that are running and those it starts.
- `rename {symbol, new_name}`, with `file`, `line` and `column` as above: returns the
  edits and applies nothing; the model applies each with `edit`.
- `diagnostics {file?}`: a file's, or with none those of every running server. A file
  the server has not answered for since its last change is listed as `unsettled`. With no
  file it waits until the servers have looked at what changed, a command's changes among
  them, for 5 seconds at most each (the manager's `SettleTimeout`), and says then what is
  unsettled. gopls judges its whole project; the Python, TypeScript and Rust servers judge
  the files that changed or that a call named. Of an unchanged file that a change broke
  they say nothing, here or after an edit, until a call names it, and an answer with no error
  says so. While the project's `go.mod` or `go.work` has errors, or gopls cannot load the
  workspace, the answer says why and is not final, and an edit's result lists no errors.

Beside the set, the result of an `edit` or a `write` ends with the errors the servers
did not have when they were last looked at: ten lines or 1 KiB at most, the edited
file's first. That is information, and another agent's edit or a command may have made
them. It is absent when there are none, when no running server covers the file, and when
the server has not settled within 3 seconds; after that no edit waits until the server
answers again. Before an edit at most a quarter of a second is waited for the errors that
stand, so the first edit after a server starts may be told nothing: until it has loaded
nobody knows what stood. `language_server status` says when a file that is not answered
for keeps edits from being told. Each of several
edits in one response waits for its own errors, some 0.1 to 0.6 seconds each. Ten take
about 30 seconds at worst, when the server answers for each just within its 3; once one
is not answered for in time, the next do not wait.
When the manager's bound cut a list (50 of a file, 500 in all) an old error could
pass for a new one: a file whose own was cut is not told of, and when the workspace's was,
only the edited file is. It starts no server and fails no edit. No event is pushed, and
`bash` says nothing.

Where git lists no changes (no repository, or git fails) a server is not told of a file
that a command changed and no call names. The first answer there says so, then each that
found nothing, and `language_server status`.

A query starts the server that covers its file when the policy allows it, and one by a
name alone the servers at the root, or the only one there is. Nothing else does
(`diagnostics` with no file starts none);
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
box's place is made. Claims: a claim may make the manager, which runs discovery (a bounded read of the file system that starts nothing), and a query's claim may add the file's project, which reads the file system and asks git. A query claims the file it reads (the workspace, for a name alone), and, for each server
it asks that is off or failed, `language_server:start:<ecosystem>:<dir>` beside it, so a
policy that allows reads does not thereby allow a start; when a start would pass the most
that run at once, the claim adds `language_server:make-room`, since the server idle longest
is ended for it, and a call whose claim did not say so ends none. A `stop` ends only
servers its claim named: with one added since, it stops nothing and says to call again. `language_server` claims
`language_server:<action>:<ecosystem>:<dir>` (dir `.` is the root), for each pair
when none is named.

A claim of these tools rewrites the arguments: its `stamp` holds the pair the
claim named, or none (for `language_server start`, the pairs it listed), signed by
the serving process. A call starts only what its stamp names. A server that was
running when the claim was made, and was stopped before the call, is answered "not
among what this call was asked about; call again", and the next claim names its
start. A stamp that does not verify for the tool and file is refused, as the file
tools refuse one. Once a session has been asked for a claim, a call with no stamp
starts nothing. So a client that asks for claims must run each call with the
claim's rewrite: one that drops it (one that takes the facts as hints, say) starts
no server. A query that needs no start is answered in every case but a stamp that
does not verify. A client that never asks for claims sends no stamp and is not
limited.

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
servers.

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
`SSHOptions.Holds` adds `--holds` ([Holds](#holds)): the remote's program must have
the flag, and `PassEnv` does not go with it.

**What a command there is not given.** Besides the variables that look like
credentials, `SSH_CLIENT` and `SSH2_CLIENT`: with either, a command's bash reads
`~/.bashrc` again, and with it what the file exports above its test for an
interactive shell. The server has that already from its own start.

**A token for a server on the remote.** The plain way is a file of mode 0600 on
the remote, which a `bridge` entry of that `servers.json` names with
`--token-file`. It needs no variable, and a new token is read at the bridge's
next start. A variable has to be set where a login that is not interactive
reads it, the entry naming it in its `secrets`, and the connection made anew
after a change. With sshd's defaults:

| Where it is set, on the remote | The server there has it |
| --- | --- |
| `/etc/environment` (root) | yes |
| `~/.zshenv`, for a zsh user | yes |
| `~/.bashrc`, above its test for an interactive shell, for a bash user | yes |
| lower in `~/.bashrc`, `~/.profile`, `~/.zshrc`, `~/.zprofile` | no |
| `~/.ssh/environment` (`PermitUserEnvironment` is off) | no |
| this machine, sent by `SSHOptions.Env` or `SendEnv` | only what sshd's `AcceptEnv` takes, such as `LANG` and `LC_*` |

**How it ends.** Closing the connection closes the server's standard input,
which ends it and the processes it started (but for those of a hold, which stay
on the remote for the next connection); an ssh that does not then exit is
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
before the maker sees it. `make`'s `group` is the maker's to allow (`checkout.DockerOptions.Groups`). `make` carries no services (`MakeRequest.Services`) and the offering has no service tools: services are the box's (see [Services](#services)). A method's value comes back as JSON text. An error is
an error result whose text is the error; a method's value beside an error (a
partial result, when it is not zero: `return` and `abandon` return one, and so
do `fetch`, `sweep` and the others) and the mode flag travel with it in the
result's record, which is how an MCP client reads them (one made with
`mcpclient` must ask for it: see [below](#connecting-with-mcpclient)). `discards` and `status`
only look; `fetch` and `return` run as tasks where the caller takes them.

The harness calls `make`, `return`, `abandon` and `sweep` itself at fixed
points, and only `fetch` is offered to a model. The offering is served outside
the place. `connect.Maker` is the client: it calls the tools by name and returns
the `Maker`'s values and errors, so a harness uses the maker the same way in
process or over MCP. It is not the client of a [box](#the-box), whose
`make` takes other arguments and answers more: that is `connect.Box`.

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

## Connecting with mcpclient

`connect.Connect` and `connect.Dial` do this for a session that names a set in
`ConnectOptions.Sets`. A Go host that connects to a box or a maker offering with
agenttool's `mcpclient` itself passes two options:

```go
r, err := mcpclient.Connect(ctx, transport,
	mcpclient.WithRecords(maker.RecordNS), // the failure records
	mcpclient.WithClientOptions(mcp.ClientOptions{Capabilities: &mcp.ClientCapabilities{
		Experimental: handshake.WithAsked(nil, handshake.Asked{Sets: []string{box.PlacesSetID}}), // the harness sets
	}}),
)
```

`connect.NewBox(connect.CallerOf(r))` then calls the box's tools; over a `connect.Remote`,
`connect.NewBox(r)` does.

Without `WithRecords` a failed call still gives its error's text, and nothing
says that more was sent: the partial result, the mode flag and the reason code
are missing. With it, `agenttool.RecordOf(res.Details)` gives the record, in the
namespace `maker.RecordNS`, of a failed call and of a task that ended with an
error, as JSON with the members `partial`, `mode_unsupported` and `reason`, each
only when there is one. Ask it only of a box or a maker's server: a record is the
server's word, and a harness acts on it. The program in a box's place cannot send
one through the box, and the sets `serve` offers send none.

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
  `Remote.Workspace` is the workspace itself: files to read, commands and
  servers to start.
- `servers`: starts an MCP server that is a command in a workspace, here or
  over a connection, as a client's transport (`Transport`), or offers several
  by name (`Offer`). A server's secrets are redacted from what it writes and
  stay on this machine.
- `place`: the place statement: `Render`, the one fixed text a model reads,
  `Declared`, the ecosystems a local project declares at its root or below it
  (the names a box puts in its `make` request and its statement, for the person
  to see; each brings its caches, offline variables and registry hosts wherever
  the project is), and `Observe`, the toolchains on the place's path.
- `rules`: how a permission rule's specifier is matched for these tools
  (`Matchers`, for agentpolicy's `Build`), so that a harness can take
  `bash(git status:*)` or `write(docs/**)` from its person.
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
cancellation, the elicitor and progress callbacks do; the elicitor not with `QuestionsAsResults`, below), the Go type of an error a tool returned (it is its text; the places tools'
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
