package connect

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"

	workspace "github.com/ChristopherDavenport/agentworkspace"
)

// ErrReadOnly is what a Workspace answers a write with. It is
// errors.ErrUnsupported.
var ErrReadOnly = fmt.Errorf("the tools act in the executor, not through this view: %w", errors.ErrUnsupported)

// Workspace is the executor's workspace as this machine sees it: its root and
// descriptor, its files, read-only and confined there as its tools' reads are,
// and what can be started in it: commands (Exec, Start) and the MCP servers it
// offers (Servers, StartServer). Everything goes over the connection of the
// moment, and nothing is ever run on this machine in its place: an executor that
// starts no processes refuses, as unsupported.
type Workspace struct {
	r    *Remote
	fsys fs.FS
}

var (
	_ workspace.Starter        = (*Workspace)(nil)
	_ workspace.Connector      = (*Workspace)(nil)
	_ workspace.ServerProvider = (*Workspace)(nil)
)

// Workspace is the executor's workspace. Closing it does nothing; it ends with
// the Remote.
func (r *Remote) Workspace() *Workspace { return &Workspace{r: r, fsys: r.FS()} }

func (w *Workspace) Root() string                     { return w.r.Descriptor().Root }
func (w *Workspace) FS() fs.FS                        { return w.fsys }
func (w *Workspace) Env() []string                    { return nil }
func (w *Workspace) Descriptor() workspace.Descriptor { return w.r.Descriptor() }
func (w *Workspace) Close() error                     { return nil }

// WriteFile is refused (ErrReadOnly).
func (w *Workspace) WriteFile(context.Context, string, []byte, fs.FileMode) error {
	return ErrReadOnly
}

// Remove is refused (ErrReadOnly).
func (w *Workspace) Remove(context.Context, string) error { return ErrReadOnly }

// Exec is Remote.Exec.
func (w *Workspace) Exec(ctx context.Context, cmd workspace.Command) (*workspace.Output, error) {
	return w.r.Exec(ctx, cmd)
}

// Start is Remote.Start.
func (w *Workspace) Start(ctx context.Context, cmd workspace.Command) (workspace.Process, error) {
	return w.r.Start(ctx, cmd)
}

// Connect is Remote.Connect.
func (w *Workspace) Connect(ctx context.Context, port int) (workspace.PortConn, error) {
	return w.r.Connect(ctx, port)
}

// Servers is Remote.Servers.
func (w *Workspace) Servers(ctx context.Context) ([]workspace.Server, error) {
	return w.r.Servers(ctx)
}

// ServersDigest is Remote.ServersDigest.
func (w *Workspace) ServersDigest() string { return w.r.ServersDigest() }

// StartServer is Remote.StartServer.
func (w *Workspace) StartServer(ctx context.Context, name string, stderr io.Writer) (workspace.Process, error) {
	return w.r.StartServer(ctx, name, stderr)
}
