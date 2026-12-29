package command

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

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
				pt := proxiedTool{Tool: t, of: r, description: clean.Text(t.Description())}
				pt.parameters, pt.badName = cleanSchema(t.Parameters())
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

// cleanSchema is schema with what of it is there to be read cleaned, its annotations,
// and a property's name in it that holds a control or direction character, "" when none
// does. Names and values stay as they are: the server is sent them back.
func cleanSchema(schema json.RawMessage) (cleaned json.RawMessage, bad string) {
	dec := json.NewDecoder(bytes.NewReader(schema))
	dec.UseNumber()
	var v any
	if dec.Decode(&v) != nil {
		return schema, ""
	}
	changed := false
	text := func(v any) any {
		if s, ok := v.(string); ok && clean.Text(s) != s {
			changed = true
			return clean.Text(s)
		}
		return v
	}
	name := func(v any) {
		if s, ok := v.(string); ok && strings.ContainsFunc(s, func(r rune) bool { return unicode.IsControl(r) || clean.Unwanted(r) }) {
			bad = s
		}
	}
	names := func(v any) {
		list, _ := v.([]any)
		for _, n := range list {
			name(n)
		}
	}
	var walk func(any)
	walk = func(v any) {
		switch v := v.(type) {
		case []any:
			for _, in := range v {
				walk(in)
			}
		case map[string]any:
			for k, in := range v {
				switch k {
				case "const", "default", "enum", "examples": // values, which stay exact
				case "description", "title", "$comment":
					v[k] = text(in)
				case "enumNames", "enumDescriptions":
					list, _ := in.([]any)
					for i := range list {
						list[i] = text(list[i])
					}
				case "required":
					names(in)
				case "properties", "patternProperties", "$defs", "definitions", "dependentSchemas", "dependencies", "dependentRequired":
					// The keys here are names, so each value is a schema whatever its key
					// spells, or a list of the properties its key's property needs.
					named, _ := in.(map[string]any)
					for n, sub := range named {
						if k != "$defs" && k != "definitions" {
							name(n)
						}
						names(sub)
						walk(sub)
					}
				default:
					walk(in)
				}
			}
		}
	}
	walk(v)
	if !changed {
		return schema, bad
	}
	b, err := json.Marshal(v)
	if err != nil {
		return schema, bad
	}
	return b, bad
}

// proxiedTool is a tool of a server's: what the model reads of it, its name,
// description and parameters, and the call. What the server says of it besides (its
// hints, its title, its claims) is left behind, since the client would take it as
// this server's word: every one may read what an outside party wrote, send what it
// is given, and destroy.
type proxiedTool struct {
	agenttool.Tool
	of *mcpclient.Remote
	// What is served, where the Tool's own are the server's words.
	description string
	parameters  json.RawMessage
	// badName is a property's name of the schema that no model may be shown, or "".
	badName string
}

func (t proxiedTool) Description() string { return t.description }

func (t proxiedTool) Parameters() json.RawMessage { return t.parameters }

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
		return now.Name() == t.Name() && now.Description() == t.Tool.Description() && bytes.Equal(now.Parameters(), t.Tool.Parameters())
	}) {
		return agenttool.Result{}, fmt.Errorf("%s is no longer the tool that was listed: its server changed it, so it is not called until workspace-mcp starts again", t.Name())
	}
	return t.Tool.Execute(ctx, call)
}

// servable is why t, a tool of server, cannot be served beside those seen: one such
// tool would refuse every session, or, as the SDK panics on a schema it does not
// take, end serve.
func servable(t proxiedTool, server string, seen map[string]bool) (err error) {
	name := t.Name()
	switch n := len(t.Description()) + len(t.Parameters()); {
	case name == server+"__" || !proxyName.MatchString(name):
		return fmt.Errorf("tool %.80q: a name is of A-Z, a-z, 0-9, _ and -, and at most 64 bytes with its server's", name)
	case seen[name]:
		return fmt.Errorf("tool %q is listed twice", name)
	case t.badName != "":
		return fmt.Errorf("tool %q: a property's name holds a control or direction character: %.80q", name, t.badName)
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
