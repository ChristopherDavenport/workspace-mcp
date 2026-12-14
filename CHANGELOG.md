# Changelog

All user-visible changes to this library. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and the project
uses [Semantic Versioning](https://semver.org/); before v1.0.0 minor
versions may break the API.

## Unreleased

- Added: the standard workspace tools (read, write, edit, glob, grep, ls, bash, background), moved from dax's tool package with their facts claims, bash's analyzer and stamp, and their tests.
- Added: `background` sets its task's status message to the last line of its output, so a client that cannot read the output sees where it is.
- Added: `WithoutTaskOutput` and `WithoutTasks` options for `Process`, for a tool served over MCP or over HTTP, whose description and started guidance match what the model is offered there; `taskguide.StartedNoOutput` is the started guidance for a task that keeps no output.
- Added: package `toolset`, the standard set of tools as a `Builder` (`Standard`, with `StandardID` and `StandardVersion`), over an `Env` of the workspace, its files, the read limit and how the tools are reached, and a `Set` of identity, tools and read-only names.
