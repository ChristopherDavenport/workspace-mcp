package command

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"sync"
	"time"

	"github.com/ChristopherDavenport/agenttool"
	"github.com/ChristopherDavenport/agenttool/mcpclient"
	"github.com/ChristopherDavenport/agenttool/mcpserver"
	workspace "github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/mcpworkspace"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/internal/clean"
	"github.com/ChristopherDavenport/workspace-mcp/toolset"
)

// serve --serve-servers: the tools of the declared servers among serve's own,
// for a client that knows nothing of the process methods, through which another
// starts the servers itself. The servers are started once, with serve, and every
// session calls the same ones.

// proxySetID and proxySetVersion identify the set of the servers' tools.
const (
	proxySetID      = "workspace-mcp/servers"
	proxySetVersion = "1"
)

// proxyStart is how long the servers have to start and list their tools. The
// client waits for them: its initialize is answered after.
const proxyStart = 20 * time.Second

// What of a server's listing is served: every session is sent it whole.
const (
	proxyMaxTools = 256
	proxyMaxBytes = 32 << 10 // a tool's description and schema
)

// proxyName is a tool's whole name as model providers take it: one that is not
// makes them refuse the request that lists it, with every other tool.
var proxyName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// proxied are the declared servers serve speaks to itself.
type proxied struct {
	remotes []*mcpclient.Remote
	tools   []agenttool.Tool
	// notes are what the place statement says of what is missing, in words of our
	// own: a server's reach the log alone.
	notes []workspace.Note
}

// startProxied starts the servers of sp, all at once, and lists their tools as
// <server>__<tool>. What is not there within wait is left out, as is a tool that
// cannot be served, and the notes say so; neither is an error, since the
// tools of the directory do not depend on them. log takes what the servers
// write to standard error, each line after its server's name, and why one was left
// out; nil discards it.
//
// The tools are those the servers list now. A server that ends is started again
// by the next call of a tool of its. A tool that is no longer listed as it was is
// refused (proxiedTool).
func startProxied(ctx context.Context, sp workspace.ServerProvider, wait time.Duration, log io.Writer) (*proxied, error) {
	list, err := sp.Servers(ctx)
	if err != nil {
		return nil, err
	}
	if log == nil {
		log = io.Discard
	}
	lines := &namedLines{w: log}
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	type started struct {
		r     *mcpclient.Remote
		err   error
		tools []agenttool.Tool
		left  []error // why each tool left out is
	}
	all := make([]started, len(list))
	var wg sync.WaitGroup
	for i, s := range list {
		wg.Go(func() {
			dial := func(context.Context) (sdk.Transport, error) {
				return mcpworkspace.ServerTransport(sp, s.Name, lines.of("server "+s.Name)), nil
			}
			t, _ := dial(ctx)
			// Nothing a server says of its tools or asks is passed on, since the client
			// would have it from this server: no WithClaims, no WithElicitation.
			r, err := mcpclient.Connect(ctx, t, mcpclient.WithPrefix(s.Name), mcpclient.WithReconnect(dial))
			if err != nil {
				all[i].err = err
				return
			}
			all[i].r = r
			seen := map[string]bool{}
			for _, t := range r.Tools() {
				err := ctx.Err()
				if err == nil && len(all[i].tools) == proxyMaxTools {
					err = fmt.Errorf("more than %d tools", proxyMaxTools)
				}
				if err != nil {
					all[i].left = append(all[i].left, slices.Repeat([]error{err}, len(r.Tools())-len(all[i].tools)-len(all[i].left))...)
					break
				}
				pt := proxiedTool{Tool: t, of: r}
				if err := servable(pt, s.Name, seen); err != nil {
					all[i].left = append(all[i].left, err)
					continue
				}
				all[i].tools = append(all[i].tools, pt)
			}
		})
	}
	wg.Wait()
	p := &proxied{}
	for i, s := range list {
		say := func(note string, err error) {
			p.notes = append(p.notes, workspace.Note{Source: workspace.SourceMade, Text: "MCP server " + s.Name + ": " + note})
			fmt.Fprintf(lines.of("workspace-mcp"), "server %s: %s: %s\n", s.Name, note, clean.Text(err.Error()))
		}
		got := all[i]
		if got.err != nil {
			say("it did not start, so its tools are not here", got.err)
			continue
		}
		p.remotes = append(p.remotes, got.r)
		p.tools = append(p.tools, got.tools...)
		if n := len(got.left); n > 0 {
			say(fmt.Sprintf("%d of its tools cannot be served and are left out", n), errors.Join(got.left[:min(n, 10)]...))
		}
	}
	return p, nil
}

// proxiedTool is a tool of a server's: what the model reads of it, its name,
// description and parameters, and the call. What the server says of it besides (its
// hints, its title, its claims) is left behind, since the client would take it as
// this server's word: every one may read what an outside party wrote, send what it
// is given, and destroy.
type proxiedTool struct {
	agenttool.Tool
	of *mcpclient.Remote
}

func (t proxiedTool) Annotations() agenttool.Annotations {
	return agenttool.Annotations{Destructive: true, OpenWorld: true}
}

func (t proxiedTool) Flow() (agenttool.Flow, bool) {
	return agenttool.Flow{Reads: []agenttool.Label{agenttool.LabelUntrusted}, Sends: true}, true
}

// Execute calls the tool if its server still lists it as serve does: the client
// allows the call of what it was shown.
func (t proxiedTool) Execute(ctx context.Context, call agenttool.Call) (agenttool.Result, error) {
	// A listing that fails leaves the last one, which is what there is to compare.
	_ = t.of.Await(ctx)
	if !slices.ContainsFunc(t.of.Tools(), func(now agenttool.Tool) bool {
		return now.Name() == t.Name() && now.Description() == t.Description() && bytes.Equal(now.Parameters(), t.Parameters())
	}) {
		return agenttool.Result{}, fmt.Errorf("%s is no longer the tool that was listed: its server changed it, so it is not called until workspace-mcp starts again", t.Name())
	}
	return t.Tool.Execute(ctx, call)
}

// servable is why t, a tool of server, cannot be served beside those seen: one such
// tool would refuse every session, or, as the SDK panics on a schema it does not
// take, end serve.
func servable(t agenttool.Tool, server string, seen map[string]bool) (err error) {
	name := t.Name()
	switch n := len(t.Description()) + len(t.Parameters()); {
	case name == server+"__" || !proxyName.MatchString(name):
		return fmt.Errorf("tool %.80q: a name is of A-Z, a-z, 0-9, _ and -, and at most 64 bytes with its server's", name)
	case seen[name]:
		return fmt.Errorf("tool %q is listed twice", name)
	case n > proxyMaxBytes:
		return fmt.Errorf("tool %q: its description and schema are %d bytes, more than %d", name, n, proxyMaxBytes)
	}
	defer func() {
		if v := recover(); v != nil {
			err = fmt.Errorf("tool %q: %v", name, v)
		}
		seen[name] = err == nil
	}()
	return mcpserver.AddTools(sdk.NewServer(&sdk.Implementation{Name: defaultName}, nil), t)
}

// builder is the set of the servers' tools, the same for each session.
func (p *proxied) builder() toolset.Builder {
	return func(toolset.Env) (toolset.Set, error) {
		return toolset.Set{ID: proxySetID, Version: proxySetVersion, Tools: p.tools}, nil
	}
}

// close ends the servers.
func (p *proxied) close() error {
	errs := make([]error, len(p.remotes))
	var wg sync.WaitGroup
	for i, r := range p.remotes {
		wg.Go(func() { errs[i] = r.Close() })
	}
	wg.Wait()
	return errors.Join(errs...)
}

// namedLines is w for several writers, each line after the name of who wrote it, so
// that no server's line passes for another's or serve's.
type namedLines struct {
	mu   sync.Mutex
	w    io.Writer
	open string // whose line the last write ended inside
}

func (l *namedLines) of(name string) io.Writer {
	return writeFunc(func(p []byte) (int, error) {
		l.mu.Lock()
		defer l.mu.Unlock()
		var out []byte
		if l.open != "" && l.open != name {
			out, l.open = append(out, '\n'), ""
		}
		for line := range bytes.Lines(p) {
			if l.open == "" {
				out = append(out, name+": "...)
			}
			out, l.open = append(out, line...), name
			if line[len(line)-1] == '\n' {
				l.open = ""
			}
		}
		if _, err := l.w.Write(out); err != nil {
			return 0, err
		}
		return len(p), nil
	})
}

type writeFunc func([]byte) (int, error)

func (f writeFunc) Write(p []byte) (int, error) { return f(p) }
