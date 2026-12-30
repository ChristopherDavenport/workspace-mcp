---
name: workspace-mcp-box
description: Work in an isolated container place over a directory through the workspace-mcp box MCP server. Make the place, work with its tools, fetch dependencies, then return the work as git branches.
---

# workspace-mcp box

The box is an MCP server. Each session owns one place: a container made over
the directory the server was started with. The standard tools (read, write,
edit, glob, grep, ls, bash and background) act inside the place, not on the
machine. The resource `workspace:///place` says what the place is: its
isolation, its network and its toolchains.

## Start

1. Call `make`. Its `mode` is one of these:
   - `clone` (the default): isolated clones of the repositories. Their work
     comes back as git objects.
   - `rw`: the person's own tree, written in place. Only if the server allows it.
   - `persistent` (a flag, not a mode): keeps the place after the session.
     Only if the server allows it. Its answer's `found` is true when make
     took the location's running persistent place (which keeps the image,
     mode and network it was made with) rather than making one.

Until `make` succeeds, every other tool fails with "no place: call make
first". A session makes one place.

## Work

Use the standard tools as you would on any machine. The place usually has
no network, so bring in dependencies with `fetch`. Its arguments are:

- `ecosystem`: the ecosystem. The box's ecosystems are the shipped ones; the
  place's are those of the location's projects, at its root or below it
  (detected at start, e.g. `go` for a go.mod), which the place statement lists.
- `dir`: the directory the dependencies are added in, relative to the
  location. Empty means the location itself.
- `add`: the packages to add, as the ecosystem names them.

`status` shows each repository's commit, branch, changed paths and commits
past its start. `discards` lists the files changed outside the repositories,
which a return drops.

## Checks

When the box offers the `check` tool, the person has named checks: their
tests, run by the box over a snapshot of your place with the files they name
restored from the pin. `check` takes a `name` and never a plan. Its result
says whether the run passed, which command failed and why, the end of each
command's output (`check_output` reads the rest by byte range) and the tree it
was of. `check_status` says whether your tree still is the tree a passing run
was of; `done` lists the checks that passed on it. A `write` or `edit` of a
file the person has and a check restores is refused, and an edit made another
way does not count: the run puts the person's version back and says so in
`restored`. A new file under the same pattern, such as a test of your own, is
kept and counts: the run includes it and `changed` lists it. A pass
covers tracked files and untracked files not ignored when the place was made.
`return` says, for each check, whether the tree it carried is the one a run
passed.

## Language servers

When the box offers the language tools (`language_server`, `definition`,
`references`, `hover`, `symbols`, `rename` and `diagnostics`), a language
server runs inside the place to answer them. It runs the project's code to
analyse it, and nothing starts one but a query or `language_server start`.
Ask them by a symbol's name alone (`{"symbol": "Type.Method"}`) rather than grep
for it: `definition` shows its source, `references` every use. While a server
runs, an `edit` or `write` of a file it covers ends with the errors
that were not there at the last look (the first edit after a server starts may be told
nothing).
`rename` returns the edits and applies nothing. If the place's image has no
server for the language, `language_server status` says why it failed.

## Servers

A box may also offer MCP servers beside the place, its units, which your
client lists and starts over the server methods, before `make` as after it.
A unit runs in containers of its own: it sees nothing of the place, no other
unit and, unless its statement names hosts, no network. Its statement is the
resource `workspace:///servers/<name>`: its isolation, network, files, limits
and the names of the secrets it holds. It ends with the session. Its image
must be on the docker host already (`docker pull` it before you start the
box); a start that fails for want of it may be tried again once it is.

## Finish

- `return` lands the work. For clone, it makes branches named
  `workspace/<id>/<branch>` in the person's repositories. For rw, it
  fast-forwards the branch the place started on, where it can.
  For a client that takes tasks, `return` runs as a task, and its result
  comes when the task ends. For any other, the call answers when the
  return ends. The result says what landed, what was refused and what needs
  review.
- `abandon` drops the work. What a return would keep for a terminal
  repository is kept, and the result says where.
- A session that ends with neither has its place returned for it, unless
  the place is persistent. If a `return` or `abandon` failed, the session's
  end does not try again: the place is left for the next sweep, which
  settles it only from a process that does not hold it. A long-lived
  `workspace-mcp box` server's own sweep does not, so the person's harness
  sweeps when the server is next started.

## Configure

Give your MCP client this command for the server:

```json
{"command": "workspace-mcp", "args": ["box", "--config", "/path/box.json", "--dir", "/path/to/project"]}
```

`--dir` is the directory the places are made over. `--config` names a JSON
file. The only required field is `image`, the container image every place
runs. A minimal file:

```json
{"image": "example/toolchains:latest", "allow": {"rw": true}}
```

Other fields are `runtime` (runsc, kata or runc), `limits` (`cpus`,
`memory_bytes`, `pids`), `state_dir`, `lock_dir`, `allow` (`rw` and
`persistent`), and `network`. `network.internet` is `off` (the default: no
route out), `allow` (the hosts in `network.allow` only) or `on` (any public
host, on ports 80 and 443). A host in `network.allow` is a host name, a
`*.domain` or `*`, each with an optional `:port`. A session may choose `rw`
or `persistent` only when the config or the command line allows it.

`fetch_allow` lets a fetch reach a host beside its ecosystem's registry, by
ecosystem: `{"go": ["storage.example.com"]}`. A failed fetch names
the hosts at which it may have been refused, read from the tool's output. Only the
person sets it, in a file of theirs outside `--dir`: tell them the host and what asked
for it, and make a new place after.

`servers` declares units, one object each: `name`, `image` (on the docker
host already), `command`, and optionally `description`, `env`, `secrets`
(names of variables in the box's environment), `network` (`{"allow": [..]}`;
none is no network), `runtime`, `user` and `limits`. A unit with secrets needs
`network.allow` (not `*`) and names its image by digest or content id. A
config with units must be a file of yours, not writable by others, outside
`--dir`.
