// Package language serves language servers to a model as tools: machine 3 of
// agentworkspace's docs/proposals/behaviours.md, over agentecosystem's lsp
// package. The tools are language_server (status, start, stop), definition,
// references, hover, symbols, rename and diagnostics. They are reads, and take a
// symbol by its name alone (find.go). Beside them, the result of an edit or a
// write ends with the errors the servers did not have at the last look, when one
// that runs covers the file (edits.go); no event is pushed. A server is started only by a query or by
// language_server start, and only when the policy of the server's own configuration allows
// it, since a language server runs the project's code to analyse it.
//
// A claim's rewrite carries in the stamp what its call may start, and the call
// starts nothing else. A client that asks for claims and drops the rewrite
// starts no server (stamp.go).
//
// One lsp.Manager serves a workspace, shared by every session of the server
// that holds a Provider: a place has one server for each pair, not one for each
// session. The Manager is made at the first use of the set, and ends with the
// Provider's Close.
package language

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ChristopherDavenport/agentecosystem/lsp"
	workspace "github.com/ChristopherDavenport/agentworkspace"

	"github.com/ChristopherDavenport/workspace-mcp/tools"
	"github.com/ChristopherDavenport/workspace-mcp/toolset"
)

// ID and Version identify the language set. A change to what it holds, or to
// how its tools behave, changes Version.
const (
	ID      = "workspace-mcp/language"
	Version = "2"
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

	// MaxRunning is the most servers that run at once: a start past it stops the
	// one idle longest, and says so. Zero is the library's default (4); negative
	// is no cap.
	MaxRunning int

	// pairs replaces discovery, overrides replaces the commands it gives, and
	// locateWithin the bound on finding one file's project, in tests.
	pairs        func(ws workspace.Workspace, enabled []string) []lsp.Pair
	overrides    map[string][]string
	locateWithin time.Duration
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

// StartHint and StopHint tell the model, in the manager's messages, how a
// server is started and stopped.
const (
	startHint = "language_server (action start)"
	stopHint  = "language_server (action stop)"
)

// discoverTimeout bounds one discovery, which reads the file system alone.
const discoverTimeout = 30 * time.Second

// locateTimeout bounds the search for one file's project, which reads the file
// system and asks git while a claim is made.
const locateTimeout = 5 * time.Second

// locate adds to m the pair of the project that holds rel, when it lies deeper
// than the pair that covers rel now, or none does: a worktree or a repository
// under a project above it, or a project discovery did not list. lsp.Locate
// finds it, and before it is added git must say that its directory is in a
// repository in the workspace that does not ignore it (tools.GitTop). Any other
// answer, an error or the time bound among them, adds none, and what git would
// not have is remembered. Nor is a project added whose directory would not read
// in a question as it is named.
func (t *toolkit) locate(ctx context.Context, m *lsp.Manager, rel string) {
	ctx, cancel := context.WithTimeout(ctx, cmp.Or(t.p.o.locateWithin, locateTimeout))
	defer cancel()
	e, err := t.p.entry(ctx, t.ws)
	if err != nil {
		return
	}
	pr, found, _ := lsp.Locate(ctx, t.ws, rel, lsp.DiscoverOptions{Ecosystems: t.p.o.Enabled, Overrides: t.p.o.overrides})
	best, covered := m.PairFor(rel)
	if !found || covered && len(pr.Dir) <= len(best.Dir) || one(pr.Dir) != pr.Dir || e.st.notAdded(pr.Dir) != nil {
		return
	}
	switch _, err := tools.GitTop(ctx, t.files, dirName(pr.Dir)); {
	case ctx.Err() != nil:
	case err == nil:
		pr, _ = prompt(pr)
		_ = m.Add(pr) // at the manager's bound none is added
	case errors.Is(err, tools.ErrTreeIgnored), errors.Is(err, tools.ErrTreeWithheld), errors.Is(err, tools.ErrNotRepo):
		e.st.keepNotAdded(pr.Dir, err)
	}
}

// withheld is what the answer about rel says when its project was not added for
// its repository's configuration.
func (t *toolkit) withheld(ctx context.Context, m *lsp.Manager, rel string) []string {
	e, err := t.p.entry(ctx, t.ws)
	if err != nil {
		return nil
	}
	best, covered := m.PairFor(rel)
	for dir := rel; dir != ""; {
		if dir = path.Dir(dir); dir == "." {
			dir = ""
		}
		if covered && len(dir) <= len(best.Dir) {
			break
		}
		if errors.Is(e.st.notAdded(dir), tools.ErrTreeWithheld) {
			return []string{fmt.Sprintf("no language server is added for %s: %s", one(dirName(dir)), tools.ErrTreeWithheld)}
		}
	}
	return nil
}

// discover finds the pairs on offer over ws for the enabled ecosystems, from the
// project's marker files (lsp.Discover), as the manager is made. A project it
// does not list is added when a call names a file in it (locate).
func (p *Provider) discover(ctx context.Context, ws workspace.Workspace) ([]lsp.Pair, lsp.DiscoverReport, error) {
	if p.o.pairs != nil {
		return p.o.pairs(ws, p.o.Enabled), lsp.DiscoverReport{}, nil
	}
	ctx, cancel := context.WithTimeout(ctx, discoverTimeout)
	defer cancel()
	return lsp.Discover(ctx, ws, lsp.DiscoverOptions{Ecosystems: p.o.Enabled, Overrides: p.o.overrides})
}

// Provider offers the language set and holds the managers behind it.
type Provider struct {
	o Options

	mu     sync.Mutex
	closed bool
	mgrs   map[string]*entry // by the workspace's kind and root
}

// entry is the manager of a workspace, with what is kept for the workspace
// across a rescan: what discovery said, and the starts a policy refused.
type entry struct {
	m  *lsp.Manager
	st *entryState
}

// entryState is a workspace's own: a refusal in one workspace does not silence
// the same pair in another.
type entryState struct {
	mu  sync.Mutex
	rep lsp.DiscoverReport
	// refused are the starts a query asked for that the policy refused, by pair,
	// with the reason.
	refused map[string]string
	// unadded are the directories of the projects git would not have (locate),
	// with why, so that it is asked once. A rescan forgets them.
	unadded map[string]error
}

// maxUnadded bounds them: past it they are forgotten, and asked of git again.
const maxUnadded = 256

func newEntryState() *entryState { return &entryState{refused: map[string]string{}} }

func (s *entryState) notAdded(dir string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.unadded[dir]
}

func (s *entryState) keepNotAdded(dir string, why error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.unadded == nil || len(s.unadded) >= maxUnadded {
		s.unadded = map[string]error{}
	}
	s.unadded[dir] = why
}

func (s *entryState) report() lsp.DiscoverReport {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rep
}

func (s *entryState) setReport(r lsp.DiscoverReport) {
	s.mu.Lock()
	s.rep = r
	s.mu.Unlock()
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
	return &Provider{o: o, mgrs: map[string]*entry{}}, nil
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

// Notes are the notes the place statement carries for the set: the pairs
// discovery found, what it cut, noted or did not know, what starts a server and
// what a server does, and when to ask one. They are the server's own
// words, so they are made. Taking them makes the manager, which runs discovery
// and starts nothing.
func (p *Provider) Notes(ctx context.Context, ws workspace.Workspace) []workspace.Note {
	if !p.Offered(ws) {
		return nil
	}
	var out []workspace.Note
	note := func(format string, args ...any) {
		out = append(out, workspace.Note{Source: workspace.SourceMade, Text: fmt.Sprintf(format, args...)})
	}
	e, err := p.entry(ctx, ws.(workspace.Starter))
	if err != nil {
		note("language servers: discovery failed: %s", one(err.Error()))
	} else {
		for _, pr := range e.m.Pairs() {
			note("language server %s in %q: %s, off until a query or language_server start asks for it", one(pr.Ecosystem), one(dirName(pr.Dir)), one(strings.Join(pr.Command, " ")))
		}
		if len(e.m.Pairs()) == 0 {
			note("language servers: no project of the enabled ecosystems (%s) was found", strings.Join(p.o.Enabled, ", "))
		}
		for _, l := range reportLines(e.st.report()) {
			note("%s", l)
		}
	}
	note("for %s code, ask definition, references and symbols by a symbol's name rather than grep for it: who calls it, where it is and its source; a server runs the project's code to analyse it, nothing starts one but a query or language_server start, and while it runs an edit of a file it covers ends with the errors not there at the last look", strings.Join(p.o.Enabled, ", "))
	return out
}

// reportLines say what discovery cut, noted or did not know, a line each.
func reportLines(r lsp.DiscoverReport) []string {
	var out []string
	if r.DirsCut {
		out = append(out, "language server discovery: the walk stopped short, so a project may be missing")
	}
	if r.EntriesCut {
		out = append(out, "language server discovery: the walk read its bound of directory entries")
	}
	if r.PairsCut {
		out = append(out, "language server discovery: more projects were found than are listed")
	}
	for _, n := range r.Notes {
		out = append(out, "language server discovery: "+one(n))
	}
	for _, u := range r.Unknown {
		out = append(out, "language server discovery: no language server is shipped for "+one(u))
	}
	return out
}

// readOnly are the tools that only look, which an agent that only reads is given:
// a query returns what the server says, and rename the edits, applying none.
var readOnly = []string{toolDefinition, toolReferences, toolHover, toolSymbols, toolRename, toolDiagnostics}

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
		ctx, stop := context.WithCancel(context.Background())
		t := &toolkit{p: p, files: files, ws: st, looks: looks{ctx: ctx, one: make(chan struct{}, 1)}}
		return toolset.Set{ID: ID, Version: Version, Tools: t.tools(), ReadOnly: slices.Clone(readOnly), Beside: t.beside(), Close: func() error {
			stop()
			t.looks.one <- struct{}{} // the look that ran has ended, and none follows
			return nil
		}}, nil
	}
}

// entry is the shared manager of the workspace ws, made at the first use: it
// runs discovery, which reads the file system and starts no server.
func (p *Provider) entry(ctx context.Context, ws workspace.Starter) (*entry, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil, lsp.ErrClosed
	}
	key := workspaceKey(ws)
	if e := p.mgrs[key]; e != nil {
		return e, nil
	}
	st := newEntryState()
	m, rep, err := p.build(ctx, ws, st)
	if err != nil {
		return nil, err
	}
	st.setReport(rep)
	e := &entry{m: m, st: st}
	p.mgrs[key] = e
	return e, nil
}

// build discovers the pairs of ws and makes a manager over them, whose policy
// is p's with st's memory of refusals.
func (p *Provider) build(ctx context.Context, ws workspace.Starter, st *entryState) (*lsp.Manager, lsp.DiscoverReport, error) {
	pairs, rep, err := p.discover(ctx, ws)
	if err != nil {
		return nil, rep, fmt.Errorf("language server discovery: %w", err)
	}
	for i := range pairs {
		var note string
		if pairs[i], note = prompt(pairs[i]); note != "" {
			rep.Notes = append(rep.Notes, note)
		}
	}
	var m *lsp.Manager
	o := p.o.LSP
	o.Allow = func(ctx context.Context, pr lsp.Pair) error {
		if may, ok := ctx.Value(startsKey{}).(starts); ok && may.stamped && !may.room && slices.Contains(may.pairs, pairKey(pr)) && p.full(m, 1) {
			return errNoRoom
		}
		return p.allow(ctx, st, pr)
	}
	o.StartHint, o.StopHint = startHint, stopHint
	if p.o.MaxRunning != 0 {
		o.MaxRunning = p.o.MaxRunning
	}
	m, err = lsp.NewManager(ws, pairs, o)
	return m, rep, err
}

// prompt is pr, whose server says at once what a change broke elsewhere: gopls
// waits a second after a change before it looks past the changed package, for a
// person who types, and an edit's result would miss it. Options the pair has are
// left as they are, and the note says so.
func prompt(pr lsp.Pair) (lsp.Pair, string) {
	if pr.Ecosystem != "go" {
		return pr, ""
	}
	if len(pr.InitializationOptions) > 0 {
		return pr, "go " + dirName(pr.Dir) + ": diagnosticsDelay is not set to 0, since the server has options of its own: an edit's result may miss errors in other packages"
	}
	pr.InitializationOptions = json.RawMessage(`{"diagnosticsDelay":"0s"}`)
	return pr, ""
}

// OwnedBuilder is Builder for a harness that builds the language set in process
// and owns the Provider alone: the set's Close ends the Provider's servers, so
// closing the executor does. A server that builds the set for each session uses
// Builder, and closes the Provider itself.
func (p *Provider) OwnedBuilder() toolset.Builder {
	b := p.Builder()
	return func(e toolset.Env) (toolset.Set, error) {
		set, err := b(e)
		if err == nil {
			end := set.Close
			set.Close = func() error { return errors.Join(end(), p.Close()) }
		}
		return set, err
	}
}

// manager is the shared manager of ws.
func (p *Provider) manager(ctx context.Context, ws workspace.Starter) (*lsp.Manager, error) {
	e, err := p.entry(ctx, ws)
	if err != nil {
		return nil, err
	}
	return e.m, nil
}

// rescan runs discovery again. A Manager cannot change its pairs once made, so
// a changed set of pairs means a new manager; that is refused while any server is
// starting or ready, since it would end them. A set that has not changed leaves
// the manager, and what it knows, as it is. It returns the pairs added and removed.
// The pairs locate added are not discovery's to remove: they are carried into the
// new manager. One whose directory is gone is removed, or, while its server runs,
// kept and said in the report. What locate did not add is forgotten.
//
// Discovery and the making of the new manager run outside the provider's lock;
// under it the set is compared, nothing is checked to be starting or ready, and
// the entry is swapped, so a query that arrives after gets the new manager. The
// old manager is closed outside the lock: a query that was in it ends with the
// manager's own closed error, and no server of it is left running.
func (p *Provider) rescan(ctx context.Context, ws workspace.Starter) (added, removed []lsp.Pair, rep lsp.DiscoverReport, err error) {
	key := workspaceKey(ws)
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil, nil, rep, lsp.ErrClosed
	}
	st := newEntryState()
	if old := p.mgrs[key]; old != nil {
		st = old.st
	}
	p.mu.Unlock()
	st.mu.Lock()
	st.unadded = nil
	st.mu.Unlock()

	fresh, rep, err := p.build(ctx, ws, st)
	if err != nil {
		return nil, nil, rep, err
	}

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		fresh.Close()
		return nil, nil, rep, lsp.ErrClosed
	}
	cur := p.mgrs[key]
	if cur == nil {
		st.setReport(rep)
		p.mgrs[key] = &entry{m: fresh, st: st}
		p.mu.Unlock()
		return fresh.Pairs(), nil, rep, nil
	}
	pairs, onDemand := cur.m.Pairs(), map[string]bool{}
	for _, s := range cur.m.Status() {
		if s.Added {
			onDemand[pairKey(lsp.Pair{Ecosystem: s.Ecosystem, Dir: s.Dir})] = true
		}
	}
	added, removed = diffPairs(pairs, fresh.Pairs())
	removed = slices.DeleteFunc(removed, func(pr lsp.Pair) bool { return onDemand[pairKey(pr)] })
	changed := len(added)+len(removed) > 0
	for _, s := range cur.m.Status() {
		if changed && (s.State == lsp.StateStarting || s.State == lsp.StateReady) {
			p.mu.Unlock()
			fresh.Close()
			return nil, nil, rep, fmt.Errorf("the language server %s in %s is %s, and a changed set of servers needs the manager made again, which would end it: stop it first with %s, then rescan", one(s.Ecosystem), one(dirName(s.Dir)), s.State, stopHint)
		}
	}
	for _, pr := range pairs {
		if _, err := fs.Stat(ws.FS(), dirName(pr.Dir)); !onDemand[pairKey(pr)] || !errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if cur.m.Remove(pr) {
			removed = append(removed, pr)
		} else {
			rep.Notes = append(rep.Notes, fmt.Sprintf("the directory %s of a running %s server is gone", dirName(pr.Dir), pr.Ecosystem))
		}
	}
	cur.st.setReport(rep)
	if !changed {
		p.mu.Unlock()
		fresh.Close()
		return nil, removed, rep, nil
	}
	for _, pr := range cur.m.Pairs() {
		if onDemand[pairKey(pr)] {
			_ = fresh.Add(pr) // one that discovery found is left as it is
		}
	}
	p.mgrs[key] = &entry{m: fresh, st: cur.st}
	p.mu.Unlock()
	cur.m.Close()
	return added, removed, rep, nil
}

// diffPairs are the pairs of next that are not in prev, and those of prev not in
// next: by ecosystem, directory and command.
func diffPairs(prev, next []lsp.Pair) (added, removed []lsp.Pair) {
	same := func(a, b lsp.Pair) bool {
		return a.Ecosystem == b.Ecosystem && a.Dir == b.Dir && slices.Equal(a.Command, b.Command) && slices.Equal(a.Globs, b.Globs)
	}
	for _, n := range next {
		if !slices.ContainsFunc(prev, func(x lsp.Pair) bool { return same(x, n) }) {
			added = append(added, n)
		}
	}
	for _, o := range prev {
		if !slices.ContainsFunc(next, func(x lsp.Pair) bool { return same(x, o) }) {
			removed = append(removed, o)
		}
	}
	return added, removed
}

// allow is the manager's start policy, over st's memory of refusals.
func (p *Provider) allow(ctx context.Context, st *entryState, pr lsp.Pair) error {
	key := pairKey(pr)
	explicit := ctx.Value(explicitKey{}) != nil
	if !explicit {
		st.mu.Lock()
		reason, ok := st.refused[key]
		st.mu.Unlock()
		if ok {
			return fmt.Errorf("not started: refused (%s); language_server start asks again", reason)
		}
	}
	// Not remembered as a refusal: the next claim names the start and asks.
	if may, ok := ctx.Value(startsKey{}).(starts); ok && !slices.Contains(may.pairs, key) {
		if !may.stamped {
			return errUnstamped
		}
		return errUnnamed
	}
	err := p.decide(ctx, pr)
	st.mu.Lock()
	defer st.mu.Unlock()
	switch {
	case explicit:
		delete(st.refused, key)
	case err != nil && ctx.Err() == nil:
		st.refused[key] = err.Error()
	}
	return err
}

// full says that starting n servers more would pass the most that run at once, so
// that a server is ended for them.
func (p *Provider) full(m *lsp.Manager, n int) bool {
	limit := cmp.Or(p.o.MaxRunning, p.o.LSP.MaxRunning, 4) // 4 is the manager's default
	if limit < 0 || n == 0 {
		return false
	}
	for _, s := range m.Status() {
		if s.State == lsp.StateStarting || s.State == lsp.StateReady {
			limit--
		}
	}
	return n > limit
}

// decide asks the policy.
func (p *Provider) decide(ctx context.Context, pr lsp.Pair) error {
	if p.o.AllowStart != nil {
		return p.o.AllowStart(ctx, pr)
	}
	if slices.Contains(p.o.Enabled, pr.Ecosystem) {
		return nil
	}
	return fmt.Errorf("the %s language server is not enabled: start the server with %s=%s", one(pr.Ecosystem), Flag, one(pr.Ecosystem))
}

// Close ends every language server of every manager. The Provider offers nothing
// after it.
func (p *Provider) Close() error {
	p.mu.Lock()
	p.closed = true
	ms := make([]*lsp.Manager, 0, len(p.mgrs))
	for _, e := range p.mgrs {
		ms = append(ms, e.m)
	}
	p.mgrs = map[string]*entry{}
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

// ToolNames are the names of the tools of the set, which a relay that cannot
// serve them refuses by name.
func ToolNames() []string {
	return []string{toolServer, toolDefinition, toolReferences, toolHover, toolSymbols, toolRename, toolDiagnostics}
}
