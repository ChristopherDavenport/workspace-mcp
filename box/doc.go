// Package box is a made place as one MCP server. A box session has at most
// one place: a container that agentworkspace's place maker makes over a
// directory (make), derives from a place another session holds (derive) or
// reopens (reopen). No place belongs to another session or place. The
// session's tools are the lifecycle set, the sets the place's offering serves,
// relayed with the same names, definitions, sets, set versions and flags, the
// checks, the services and fetch; the set workspace-mcp/places, for a harness,
// works on places by their ids. Each relayed call, facts claim, replay claim
// and task goes to the place's offering once the place is attached, and before
// that every call and claim fails with "no place: call make first". See
// docs/plans/box-offering.md.
package box
