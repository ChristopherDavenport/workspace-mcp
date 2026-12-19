// Package language serves language servers to a model as tools: machine 3 of
// agentworkspace's docs/proposals/behaviours.md, over agentecosystem's lsp
// package. The tools are language_server (status, start, stop), definition,
// references, hover, symbols, rename and diagnostics. They are reads and
// nothing is pushed: no event, and nothing attached to the result of write,
// edit or bash. A server is started only by a query or by language_server
// start, and only when the policy of the server's own configuration allows
// it, since a language server runs the project's code to analyse it.
//
// One lsp.Manager serves a workspace, shared by every session of the server
// that holds a Provider: a place has one server for each pair, not one for each
// session. The Manager is made at the first use of the set, and ends with the
// Provider's Close.
package language

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/ChristopherDavenport/agentecosystem/lsp"
	workspace "github.com/ChristopherDavenport/agentworkspace"

	"github.com/ChristopherDavenport/workspace-mcp/tools"
	"github.com/ChristopherDavenport/workspace-mcp/toolset"
)

// ID and Version identify the language set. A change to what it holds, or to
// how its tools behave, changes Version.
const (
	ID      = "workspace-mcp/language"
	Version = "1"
)

// Flag is the command line flag that enables language servers, which a refused
// start names.
const Flag = "--language-servers"

// MaxResultBytes is the most text one tool's result holds, as read's is.
const MaxResultBytes = 100 << 10

// Options configure a Provider.
type Options struct {
	// Enabled are the ecosystems whose language servers are on offer, as
	// Resolve gives them. None means the set is not offered.
	Enabled []string
	// AllowStart decides whether a server may be started: a nil error allows it,
	// and an error's text is told to the model with the refusal. It is asked
	// for every start, an explicit language_server start and one a query asks
	// for alike, with this exception: when it refuses a start that a query asked
	// for, the refusal is remembered for that pair and later queries answer from
	// the memory without asking again, until a language_server start asks (and
	// clears the memory, whatever the answer). nil allows the ecosystems in
	// Enabled: consent given beforehand in the server's own configuration (under
	// serve the flag is that consent), and a refusal names the flag. A Go caller
	// passes its own policy.
	AllowStart func(ctx context.Context, p lsp.Pair) error
	// LSP are the bounds of the manager. Its Allow must be nil: AllowStart is the
	// policy, and New refuses a manager's own.
	LSP lsp.Options
	// MaxResultBytes is the most text a result holds; zero is the package's
	// MaxResultBytes.
	MaxResultBytes int

	// pairs replaces the package's pairs, in tests.
	pairs func(ws workspace.Workspace, enabled []string) []lsp.Pair
}

// Resolve checks the names a flag or a caller gives and returns the ecosystems
// they stand for, sorted and with no repeats: a name of a shipped language
// server, or "all", which stands for every one. An empty list is none.
func Resolve(names []string) ([]string, error) {
	shipped := lsp.Shipped()
	var out []string
	for _, n := range names {
		n = strings.TrimSpace(n)
		switch {
		case n == "":
			continue
		case n == "all":
			for k := range shipped {
				out = append(out, k)
			}
		default:
			if _, ok := shipped[n]; !ok {
				known := make([]string, 0, len(shipped))
				for k := range shipped {
					known = append(known, k)
				}
				slices.Sort(known)
				return nil, fmt.Errorf("no language server is shipped for %q: want all or one of %s", n, strings.Join(known, ", "))
			}
			out = append(out, n)
		}
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// pairs are the language servers on offer over ws for the enabled ecosystems:
// for now one pair for each, serving the workspace root, from lsp.Shipped. It is
// the one place that decides which pairs there are.
func pairs(_ workspace.Workspace, enabled []string) []lsp.Pair {
	shipped := lsp.Shipped()
	var out []lsp.Pair
	for _, e := range enabled {
		if p, ok := shipped[e]; ok {
			out = append(out, p)
		}
	}
	return out
}

// Provider offers the language set and holds the managers behind it.
type Provider struct {
	o Options

	mu     sync.Mutex
	closed bool
	mgrs   map[string]*lsp.Manager // by the workspace's kind and root
	// refused are the starts a query asked for that the policy refused, by pair,
	// with the reason.
	refused map[string]string
}

// explicitKey marks a context of an explicit language_server start.
type explicitKey struct{}

// workspaceKey names the workspace a manager serves: its kind and root. Two
// values over one root are one workspace to the manager, which uses the first;
// the key is a string, so any workspace type, comparable or not, has one.
func workspaceKey(ws workspace.Workspace) string {
	d := ws.Descriptor()
	return d.Kind + "\x00" + d.Root
}

func pairKey(p lsp.Pair) string { return p.Ecosystem + "\x00" + p.Dir }

// New is a Provider for o. It refuses an ecosystem that is not shipped.
func New(o Options) (*Provider, error) {
	if o.LSP.Allow != nil {
		return nil, errors.New("language: Options.LSP.Allow is set: the policy is Options.AllowStart")
	}
	enabled, err := Resolve(o.Enabled)
	if err != nil {
		return nil, err
	}
	o.Enabled = enabled
	return &Provider{o: o, mgrs: map[string]*lsp.Manager{}, refused: map[string]string{}}, nil
}

// Offered says whether the set is offered over ws: some ecosystem is enabled
// and ws can start a process, which a language server needs.
func (p *Provider) Offered(ws workspace.Workspace) bool {
	if len(p.o.Enabled) == 0 {
		return false
	}
	_, ok := ws.(workspace.Starter)
	return ok
}

// Notes are the notes the place statement carries for the set: the pairs, what
// starts a server and what a server does, and how diagnostics are read. They
// are the server's own words, so they are made.
func (p *Provider) Notes(ws workspace.Workspace) []workspace.Note {
	if !p.Offered(ws) {
		return nil
	}
	var out []workspace.Note
	note := func(format string, args ...any) {
		out = append(out, workspace.Note{Source: workspace.SourceMade, Text: fmt.Sprintf(format, args...)})
	}
	for _, pr := range p.pairsFor(ws) {
		note("language server %s: %s serves the workspace root, off until a query or language_server start asks for it", pr.Ecosystem, strings.Join(pr.Command, " "))
	}
	note("a language server runs the project's code to analyse it; nothing starts one but a query or language_server start; diagnostics are read with the diagnostics tool, never pushed")
	return out
}

// Builder is the language set's builder: the tools over the shared manager. The
// session's workspace must be able to start a process (Offered).
func (p *Provider) Builder() toolset.Builder {
	return func(e toolset.Env) (toolset.Set, error) {
		ws := e.Workspace
		if ws == nil {
			return toolset.Set{}, errors.New("the language tools need a workspace")
		}
		st, ok := ws.(workspace.Starter)
		if !ok || len(p.o.Enabled) == 0 {
			return toolset.Set{}, errors.New("the language tools need language servers enabled and a workspace that starts processes")
		}
		files := e.Files
		if files == nil {
			files = tools.NewFiles(ws)
		}
		t := &toolkit{p: p, files: files, ws: st}
		return toolset.Set{ID: ID, Version: Version, Tools: t.tools()}, nil
	}
}

// manager is the shared manager of the workspace ws, made at the first use.
func (p *Provider) manager(ws workspace.Starter) (*lsp.Manager, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil, lsp.ErrClosed
	}
	key := workspaceKey(ws)
	if m := p.mgrs[key]; m != nil {
		return m, nil
	}
	o := p.o.LSP
	o.Allow = p.allow
	m, err := lsp.NewManager(ws, p.pairsFor(ws), o)
	if err != nil {
		return nil, err
	}
	p.mgrs[key] = m
	return m, nil
}

// pairsFor are the pairs over ws.
func (p *Provider) pairsFor(ws workspace.Workspace) []lsp.Pair {
	if p.o.pairs != nil {
		return p.o.pairs(ws, p.o.Enabled)
	}
	return pairs(ws, p.o.Enabled)
}

// allow is the manager's start policy.
func (p *Provider) allow(ctx context.Context, pr lsp.Pair) error {
	key := pairKey(pr)
	explicit := ctx.Value(explicitKey{}) != nil
	if !explicit {
		p.mu.Lock()
		reason, ok := p.refused[key]
		p.mu.Unlock()
		if ok {
			return fmt.Errorf("not started: refused (%s); language_server start asks again", reason)
		}
	}
	err := p.decide(ctx, pr)
	p.mu.Lock()
	defer p.mu.Unlock()
	switch {
	case explicit:
		delete(p.refused, key)
	case err != nil && ctx.Err() == nil:
		p.refused[key] = err.Error()
	}
	return err
}

// decide asks the policy.
func (p *Provider) decide(ctx context.Context, pr lsp.Pair) error {
	if p.o.AllowStart != nil {
		return p.o.AllowStart(ctx, pr)
	}
	if slices.Contains(p.o.Enabled, pr.Ecosystem) {
		return nil
	}
	return fmt.Errorf("the %s language server is not enabled: start the server with %s=%s", pr.Ecosystem, Flag, pr.Ecosystem)
}

// Close ends every language server of every manager. The Provider offers nothing
// after it.
func (p *Provider) Close() error {
	p.mu.Lock()
	p.closed = true
	ms := make([]*lsp.Manager, 0, len(p.mgrs))
	for _, m := range p.mgrs {
		ms = append(ms, m)
	}
	p.mgrs = map[string]*lsp.Manager{}
	p.mu.Unlock()
	var errs []error
	for _, m := range ms {
		errs = append(errs, m.Close())
	}
	return errors.Join(errs...)
}

func (p *Provider) maxBytes() int {
	if p.o.MaxResultBytes > 0 {
		return p.o.MaxResultBytes
	}
	return MaxResultBytes
}
