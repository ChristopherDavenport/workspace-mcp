package handshake

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"slices"
)

// DeclaredServer is the whole declaration of one MCP server a server's
// workspace offers: what a client is told of it, and the command that starts
// it. It holds no secret's value.
type DeclaredServer struct {
	Name        string
	Description string
	// Command is the program and Args the words after it.
	Command string
	Args    []string
	// Env is the variables the program is given over the workspace's.
	Env map[string]string
	// Secrets are the names of the variables of the serving program's own
	// environment that the program is given besides, and no other process is.
	Secrets []string
}

// ServerPlaceURI is the URI of the resource that says what place the MCP server
// called name runs in (agentworkspace's place statement, as JSON): for a
// server that runs apart from the workspace's tools, such as a box's unit.
// A server name is a workspace.ValidServerName, which needs no escaping.
func ServerPlaceURI(name string) string { return "workspace:///servers/" + name }

// ServersDigest is "sha256:" and the SHA-256, in lower-case hex, of the
// canonical form of the declaration servers, for Offering.ServersDigest. A
// client that trusted one declaration compares it with the next: it changes
// when any member of any server does, or a server is added or removed, and
// not with the order of the servers, of their variables or of their secrets'
// names. No value of a secret is in it, so a value that changes does not
// change it.
//
// It is a digest of the declaration, not of what runs. It leaves out the
// content of the programs and files that run, the files in the working
// directory that an interpreter may load, and the environment the server
// inherits, the variables --pass-env names included. The path a bare command
// name resolves to is left out too, so a restart may run another program of
// that name.
//
// The canonical form is the JSON array of the servers, sorted by name, as
// encoding/json's Marshal writes it (no white space; <, > and & escaped as
// \u003c, \u003e and \u0026, and U+2028 and U+2029 as \u2028 and \u2029). Each
// server is an object of these members, in this order, each always present but
// the last:
//
//	{"name":"","description":"","command":"","args":[],"env":[["NAME","value"]],"secrets":["NAME"]}
//
// args is the words in their order, [] when there are none, env is a
// [name, value] pair for each variable, sorted by name, [] when there are
// none, and secrets is the secrets' names, sorted, and is left out when there
// are none. Names are compared as byte strings. Names of servers are distinct.
func ServersDigest(servers []DeclaredServer) string {
	type canonical struct {
		Name        string      `json:"name"`
		Description string      `json:"description"`
		Command     string      `json:"command"`
		Args        []string    `json:"args"`
		Env         [][2]string `json:"env"`
		Secrets     []string    `json:"secrets,omitempty"`
	}
	list := make([]canonical, 0, len(servers))
	for _, s := range servers {
		c := canonical{Name: s.Name, Description: s.Description, Command: s.Command, Args: append([]string{}, s.Args...), Env: [][2]string{}, Secrets: slices.Sorted(slices.Values(s.Secrets))}
		for _, name := range slices.Sorted(maps.Keys(s.Env)) {
			c.Env = append(c.Env, [2]string{name, s.Env[name]})
		}
		list = append(list, c)
	}
	slices.SortStableFunc(list, func(a, b canonical) int { return cmp.Compare(a.Name, b.Name) })
	// Strings and slices of them: Marshal cannot fail.
	b, err := json.Marshal(list)
	if err != nil {
		panic(err)
	}
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}
