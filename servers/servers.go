// Package servers starts MCP servers that are commands in a workspace: one, as
// the transport a client speaks to it over (Transport), or several, offered by
// name to the clients of the workspace (Offer). The workspace is this
// machine's, a workspace.Local, or one elsewhere, a connection's
// (connect.Remote.Workspace): a server starts in it the same way, with no
// terminal, and ends with the workspace or its connection.
//
// A server may hold secrets, variables whose values this process gives it. They
// do not leave this machine: a server that names any is refused in a workspace
// that is not this machine's, where whatever else runs beside it could read
// them. A server elsewhere that needs a secret is that machine's own to offer,
// and is started there by name (mcpworkspace.ServerTransport).
package servers

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"

	workspace "github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/mcpworkspace"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/internal/redact"
)

// MinSecretBytes is the shortest secret taken: a value has a line this long,
// the white space around it not counted, and each such line is redacted by
// itself. A shorter one would be found, and replaced, inside the server's own
// messages, which breaks the conversation rather than keep anything out of it:
// a shorter line of a value that has a longer one too is not redacted.
const MinSecretBytes = redact.MinSecretBytes

// ErrSecret is a secret that a server cannot be given: one that is not set, is
// too short to redact, or would leave this machine. The error that wraps it
// names the variable, never a value.
var ErrSecret = errors.New("secret")

// Server is a server to start.
type Server struct {
	// Name is what Offer offers it under, a workspace.ValidServerName.
	// Transport does not read it.
	Name string
	// Description says what the server is for.
	Description string
	// Args are its program and arguments. It runs at the workspace's root, with
	// the workspace's environment.
	Args []string
	// Secrets are the variables it is given besides, whose values are
	// redacted from what it writes.
	Secrets []string
	// Lookup gives the value of one of Secrets; nil is this process's
	// environment. It is asked once, by Transport or Offer.
	Lookup func(name string) (string, bool)
}

// Offering is a workspace that offers servers by name.
//
// What a server that holds secrets writes is redacted of them: each value, and
// each line of a value that has several, becomes "[REDACTED NAME]" in every
// spelling a JSON encoder writes it in. It is a backstop, not a guarantee: a
// line under MinSecretBytes passes, as do a PEM block's BEGIN and END lines, which
// are no secret, and a value the server encodes otherwise (base64, split across
// messages). Of a JSON file the lines replaced are its own, not those of the
// strings written in them. It covers the servers alone; what else is started in the workspace runs beside
// them as their user (workspace.Offer).
type Offering struct {
	workspace.Starter
	servers *redact.Offering
}

var _ workspace.ServerProvider = (*Offering)(nil)

// Servers lists the servers, by name.
func (o *Offering) Servers(ctx context.Context) ([]workspace.Server, error) {
	return o.servers.Servers(ctx)
}

// StartServer starts the server called name. What it writes to standard error
// reaches stderr as it comes, cleaned of what acts on a terminal and redacted;
// nil discards it. An end that may be the start of a secret waits for what
// follows it, or for the server's end.
func (o *Offering) StartServer(ctx context.Context, name string, stderr io.Writer) (workspace.Process, error) {
	return o.servers.StartServer(ctx, name, stderr)
}

// Offer is ws offering list by name. It starts nothing. A server whose secret is
// not set, or has no line of MinSecretBytes, is refused, as is one with a secret
// for a ws that is not this machine's: the error is ErrSecret.
//
// This machine's is a workspace.Local, or a wrapper whose Unwrap() gives one. A
// wrapper of a Local that starts processes elsewhere must have no Unwrap: it
// would be given the secrets.
func Offer(ws workspace.Starter, list []Server) (*Offering, error) {
	offered := make([]workspace.OfferedServer, len(list))
	for i, s := range list {
		env, err := s.secrets(ws)
		if err != nil {
			return nil, fmt.Errorf("server %s: %w", s.Name, err)
		}
		offered[i] = s.offered(s.Name, env)
	}
	o, err := redact.Offer(ws, offered)
	if err != nil {
		return nil, err
	}
	return &Offering{Starter: ws, servers: o}, nil
}

// Transport is s in ws as a client connects to it. Each Connect starts the
// server anew, so a client that connects again (mcpclient.WithReconnect) gets a
// new one, and closing the connection ends it. Its standard error goes to
// stderr as an Offering's does; nil discards it. What Offer refuses, Transport
// refuses, before any start.
func Transport(ws workspace.Starter, s Server, stderr io.Writer) (mcp.Transport, error) {
	if len(s.Args) == 0 {
		return nil, errors.New("no command")
	}
	env, err := s.secrets(ws)
	if err != nil {
		return nil, err
	}
	// An offering of this one server, under a name nobody sees.
	const name = "server"
	o, err := redact.Offer(ws, []workspace.OfferedServer{s.offered(name, env)})
	if err != nil {
		return nil, err
	}
	return mcpworkspace.ServerTransport(o, name, stderr), nil
}

func (s Server) offered(name string, env []string) workspace.OfferedServer {
	return workspace.OfferedServer{
		Server:  workspace.Server{Name: name, Description: s.Description},
		Command: workspace.Command{Args: s.Args, Env: env},
		Secrets: slices.Clone(s.Secrets),
	}
}

// secrets are s's secrets as variables of its environment, for a start in ws.
func (s Server) secrets(ws workspace.Starter) ([]string, error) {
	if len(s.Secrets) == 0 {
		return nil, nil
	}
	if !here(ws) {
		return nil, fmt.Errorf("%w %s does not leave this machine, and the workspace is not this machine's", ErrSecret, s.Secrets[0])
	}
	lookup := s.Lookup
	if lookup == nil {
		lookup = os.LookupEnv
	}
	var env []string
	for _, name := range s.Secrets {
		value, _ := lookup(name)
		if value == "" {
			return nil, fmt.Errorf("%w %s is not set", ErrSecret, name)
		}
		if err := redact.Check(value); err != nil {
			return nil, fmt.Errorf("%w %s %w", ErrSecret, name, err)
		}
		env = append(env, name+"="+value)
	}
	return env, nil
}

// here says whether ws starts its processes on this machine: a
// workspace.Local, or a wrapper of one whose Unwrap gives it (Offer says what
// that asks of a wrapper).
func here(ws any) bool {
	for {
		if _, ok := ws.(*workspace.Local); ok {
			return true
		}
		u, ok := ws.(interface{ Unwrap() workspace.Workspace })
		if !ok {
			return false
		}
		ws = u.Unwrap()
	}
}
