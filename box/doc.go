// Package box is a made place as one MCP server. A box session owns at most
// one place: a container that agentworkspace's place maker makes over a
// directory. This part relays the place offering's tools: the sets the
// place's offering serves, with the same names, definitions, sets, set
// versions and flags. Each call, facts claim, replay claim and task goes to
// the place's offering once the place is attached, and before that every
// call and claim fails with "no place: call make first". The lifecycle
// tools, the fetch set, the workspace's files and processes, and the command
// come in later parts. See docs/plans/box-offering.md.
package box
