package language

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/ChristopherDavenport/agentecosystem/lsp"
	"github.com/ChristopherDavenport/agenttool"
	workspace "github.com/ChristopherDavenport/agentworkspace"

	"github.com/ChristopherDavenport/workspace-mcp/tools"
)

// The tools' names.
const (
	toolServer      = "language_server"
	toolDefinition  = "definition"
	toolReferences  = "references"
	toolHover       = "hover"
	toolSymbols     = "symbols"
	toolRename      = "rename"
	toolDiagnostics = "diagnostics"
)

// serverArgs are language_server's arguments.
type serverArgs struct {
	Action    string `json:"action" desc:"status (list the language servers), start or stop"`
	Ecosystem string `json:"ecosystem,omitempty" desc:"The ecosystem of the server to start or stop, such as go; none means every server"`
	Dir       string `json:"dir,omitempty" desc:"The server's directory, relative to the workspace root; empty is the root"`
	Stamp     string `json:"stamp,omitempty" desc:"Set by the harness; leave it out"`
}

// posArgs are the arguments of the tools that ask about a symbol.
type posArgs struct {
	Symbol     string `json:"symbol,omitempty" desc:"The symbol's name: Name, Type.Method or pkg.Name. Enough alone: it is found in the whole workspace"`
	File       string `json:"file,omitempty" desc:"Only when the name alone is not enough: the file it is declared or used in (needed for a local variable), or a directory, to look in that project alone"`
	Line       int    `json:"line,omitempty" desc:"With file: the 1-based line the symbol stands on"`
	Column     int    `json:"column,omitempty" desc:"With file and line, in place of symbol: the column, 1-based, in characters"`
	Occurrence int    `json:"occurrence,omitempty" desc:"With line: which occurrence of symbol on it, 1-based; the first if left out"`
	Stamp      string `json:"stamp,omitempty" desc:"Set by the harness; leave it out"`
}

type referencesArgs struct {
	Symbol             string `json:"symbol,omitempty" desc:"The symbol's name: Name, Type.Method or pkg.Name. Enough alone: it is found in the whole workspace"`
	File               string `json:"file,omitempty" desc:"Only when the name alone is not enough: the file it is declared or used in (needed for a local variable), or a directory, to look in that project alone"`
	Line               int    `json:"line,omitempty" desc:"With file: the 1-based line the symbol stands on"`
	Column             int    `json:"column,omitempty" desc:"With file and line, in place of symbol: the column, 1-based, in characters"`
	Occurrence         int    `json:"occurrence,omitempty" desc:"With line: which occurrence of symbol on it, 1-based; the first if left out"`
	IncludeDeclaration bool   `json:"include_declaration,omitempty" desc:"Also list the declaration itself"`
	Stamp              string `json:"stamp,omitempty" desc:"Set by the harness; leave it out"`
}

type symbolsArgs struct {
	Query string `json:"query,omitempty" desc:"A name, or part of one, to search the workspace's symbols for; or give file"`
	File  string `json:"file,omitempty" desc:"A file, to list its symbols; or, with query, a directory, to search that project alone"`
	Stamp string `json:"stamp,omitempty" desc:"Set by the harness; leave it out"`
}

type renameArgs struct {
	Symbol     string `json:"symbol,omitempty" desc:"The symbol's name now: Name, Type.Method or pkg.Name. Enough alone: it is found in the whole workspace"`
	NewName    string `json:"new_name" desc:"The name to give the symbol"`
	File       string `json:"file,omitempty" desc:"Only when the name alone is not enough: the file it is declared or used in (needed for a local variable), or a directory, to look in that project alone"`
	Line       int    `json:"line,omitempty" desc:"With file: the 1-based line the symbol stands on"`
	Column     int    `json:"column,omitempty" desc:"With file and line, in place of symbol: the column, 1-based, in characters"`
	Occurrence int    `json:"occurrence,omitempty" desc:"With line: which occurrence of symbol on it, 1-based; the first if left out"`
	Stamp      string `json:"stamp,omitempty" desc:"Set by the harness; leave it out"`
}

type diagnosticsArgs struct {
	File  string `json:"file,omitempty" desc:"A file; none means the whole place, from the servers that are running"`
	Stamp string `json:"stamp,omitempty" desc:"Set by the harness; leave it out"`
}

// toolkit is the language tools of one session over the shared manager.
type toolkit struct {
	p     *Provider
	files *tools.Files
	ws    workspace.Starter
	// claimed says the session has been asked for a claim: from then on a call
	// with no stamp starts nothing.
	claimed atomic.Bool

	looks    looks       // edits.go
	unlisted atomic.Bool // at the last answer (unlistedLine)
}

func (t *toolkit) tools() []agenttool.Tool {
	return []agenttool.Tool{
		t.server(), t.definition(), t.references(), t.hover(), t.symbols(), t.rename(), t.diagnostics(),
	}
}

// subject is one subject a call touches, as the policy reads it.
func subject(s string) agenttool.FactCall {
	a, _ := json.Marshal(map[string]string{"subject": s})
	return agenttool.FactCall{Args: a, Text: s}
}

// result is a tool's text as a result, capped at the provider's bound.
func (t *toolkit) result(lines []string) agenttool.Result {
	return agenttool.Text(capLines(lines, t.p.maxBytes()))
}

// manager is the shared manager of the session's workspace; a closed one is the
// tool's error.
func (t *toolkit) manager(ctx context.Context) (*lsp.Manager, error) {
	m, err := t.p.manager(ctx, t.ws)
	if err != nil {
		return nil, fmt.Errorf("the language servers are not available: %s", one(err.Error()))
	}
	return m, nil
}

// rel is the file as the manager names it: relative to the workspace root.
func (t *toolkit) rel(file string) (string, error) {
	r, err := t.files.Rel(file)
	if err != nil {
		return "", err
	}
	return r, nil
}

func (t *toolkit) server() agenttool.Tool {
	desc := "Show, start or stop the language servers of this workspace. " +
		"action status lists every server: its ecosystem, directory, state (off, starting, ready or failed), command and how many times it was started; for a failed one, what it printed; for one stopped to make room, what for; and what the search for the servers cut or noted. " +
		"A query of a file adds the server of the file's own project, marked added, when that project lies deeper than the one whose server covers the file, or none does, and it is in a git repository of the workspace that does not ignore it. " +
		"action rescan searches the workspace for projects again (after you add one): it stops nothing, reports the servers added and removed, and is refused while a server is starting or ready, since a changed set of servers makes the manager again: stop them first. " +
		"Starting a server runs it, and a language server runs the project's code to analyse it; a start needs the server's own configuration to allow it. " +
		"A query (definition, references, hover, symbols of a file, rename, diagnostics of a file) starts the server that covers its file when it is allowed; nothing restarts a server that failed, and start does. " +
		"Name an ecosystem (and dir) for one server, or none for all. " +
		"The servers are shared by every session of this server: stop and start act for all of them. " +
		"Enabled here: " + strings.Join(t.p.o.Enabled, ", ") + "."
	return tools.ExactArgs[serverArgs](agenttool.New(toolServer, desc,
		func(ctx context.Context, in serverArgs) (agenttool.Result, error) {
			m, err := t.manager(ctx)
			if err != nil {
				return agenttool.Result{}, err
			}
			lines, err := t.serverAction(ctx, m, in)
			if err != nil {
				return agenttool.Result{}, err
			}
			return t.result(lines), nil
		},
		agenttool.WithFacts(func(ctx context.Context, raw json.RawMessage) (agenttool.Facts, error) {
			t.claimed.Store(true)
			var in serverArgs
			if err := json.Unmarshal(raw, &in); err != nil {
				return agenttool.Facts{}, err
			}
			calls := []agenttool.FactCall{}
			var rewrite json.RawMessage
			if in.Action == "status" {
				calls = append(calls, subject("language_server:status"))
			}
			if in.Action == "rescan" {
				calls = append(calls, subject("language_server:rescan"))
			}
			if in.Action == "start" || in.Action == "stop" {
				m, err := t.p.manager(ctx, t.ws)
				var pairs []lsp.PairStatus
				if err == nil {
					pairs = m.Status()
				}
				var named []string
				start := 0
				for _, s := range pairs {
					pr := lsp.Pair{Ecosystem: s.Ecosystem, Dir: s.Dir}
					if in.Ecosystem != "" && (pr.Ecosystem != in.Ecosystem || pr.Dir != strings.Trim(in.Dir, "/")) {
						continue
					}
					calls = append(calls, subject("language_server:"+in.Action+":"+pr.Ecosystem+":"+dirName(pr.Dir)))
					named = append(named, pairKey(pr))
					if s.State == lsp.StateOff || s.State == lsp.StateFailed {
						start++
					}
				}
				room := in.Action == "start" && err == nil && t.p.full(m, start)
				if room {
					calls = append(calls, subject(makeRoom))
				}
				if rewrite, err = sealArgs(raw, serverScope(in), sealed{Pairs: named, Room: room}); err != nil {
					return agenttool.Facts{}, err
				}
				if len(calls) == 0 && in.Ecosystem != "" {
					// A pair that does not exist is still named, so a policy sees it.
					calls = append(calls, subject("language_server:"+in.Action+":"+in.Ecosystem+":"+dirName(strings.Trim(in.Dir, "/"))))
				}
			}
			if len(calls) == 0 {
				// Whatever the action, the call says what it is: a policy reads an empty
				// claim as one that could not say. An action that is none of ours is named
				// as it was given, and the call refuses it.
				calls = append(calls, subject("language_server:"+oneAction(in.Action)))
			}
			return agenttool.Facts{Calls: calls, Rewrite: rewrite}, nil
		})))
}

func (t *toolkit) serverAction(ctx context.Context, m *lsp.Manager, in serverArgs) ([]string, error) {
	switch in.Action {
	case "status":
		lines := statusLines(m.Status())
		if e, err := t.p.entry(ctx, t.ws); err == nil {
			lines = append(lines, reportLines(e.st.report())...)
		}
		if t.unlisted.Load() {
			lines = append(lines, unlistedNote)
		}
		if _, silent := t.looks.get(); silent != "" {
			lines = append(lines, fmt.Sprintf("edits are not told of new errors now: a language server did not answer for %s in time; they are again once it has", one(silent)))
		}
		return lines, nil
	case "rescan":
		return t.rescan(ctx, in)
	case "start", "stop":
	default:
		return nil, fmt.Errorf("action is status, start, stop or rescan, not %q", in.Action)
	}
	if in.Ecosystem == "" && in.Dir != "" {
		return nil, errors.New("name the ecosystem of the server in dir")
	}
	targets := m.Status()
	if in.Ecosystem != "" {
		targets = nil
		for _, s := range m.Status() {
			if s.Ecosystem == in.Ecosystem && s.Dir == strings.Trim(in.Dir, "/") {
				targets = append(targets, s)
			}
		}
		if len(targets) == 0 {
			return nil, fmt.Errorf("no language server for ecosystem %q in dir %q; language_server status lists them", in.Ecosystem, in.Dir)
		}
	}
	ctx, _, err := t.may(ctx, serverScope(in), in.Stamp)
	if err != nil {
		return nil, err
	}
	// A start of one not asked about is refused where it is made (Provider.allow).
	if may, ok := ctx.Value(startsKey{}).(starts); ok && in.Action == "stop" && slices.ContainsFunc(targets, func(s lsp.PairStatus) bool {
		return !slices.Contains(may.pairs, pairKey(lsp.Pair{Ecosystem: s.Ecosystem, Dir: s.Dir}))
	}) {
		return nil, errNotAsked
	}
	var lines []string
	for _, s := range targets {
		if in.Action == "stop" {
			st, err := m.Stop(ctx, s.Ecosystem, s.Dir)
			if err != nil {
				return nil, cleanErr(err)
			}
			lines = append(lines, statusLines([]lsp.PairStatus{st})...)
			continue
		}
		res, err := m.Start(context.WithValue(ctx, explicitKey{}, true), s.Ecosystem, s.Dir)
		if err != nil {
			return nil, cleanErr(err)
		}
		if res.Message != "" {
			lines = append(lines, fmt.Sprintf("%s %s: %s", one(s.Ecosystem), one(dirName(s.Dir)), words(res.Message)))
		}
		lines = append(lines, statusLines([]lsp.PairStatus{res.Status})...)
	}
	return lines, nil
}

// rescan runs discovery again and says what changed.
func (t *toolkit) rescan(ctx context.Context, in serverArgs) ([]string, error) {
	if in.Ecosystem != "" || in.Dir != "" {
		return nil, errors.New("rescan takes no ecosystem or dir")
	}
	added, removed, rep, err := t.p.rescan(ctx, t.ws)
	if err != nil {
		return nil, cleanErr(err)
	}
	var lines []string
	for _, p := range added {
		lines = append(lines, fmt.Sprintf("added: %s dir=%s command: %s", one(p.Ecosystem), one(dirName(p.Dir)), one(strings.Join(p.Command, " "))))
	}
	for _, p := range removed {
		lines = append(lines, fmt.Sprintf("removed: %s dir=%s (it was not running)", one(p.Ecosystem), one(dirName(p.Dir))))
	}
	if len(lines) == 0 {
		lines = append(lines, "no change: the same language servers are found")
	}
	lines = append(lines, reportLines(rep)...)
	if m, err := t.p.manager(ctx, t.ws); err == nil {
		lines = append(lines, statusLines(m.Status())...)
	}
	return lines, nil
}

// answer is what a query's run gives back: the manager's Meta, and the lines.
type answer struct {
	meta  lsp.Meta
	lines []string
}

// fileTool is a tool that takes a file: its claim names the file as read's
// does, and adds the start it may make.
func fileTool[A any](t *toolkit, name, desc string, run func(ctx context.Context, m *lsp.Manager, in A) (answer, error)) agenttool.Tool {
	return tools.ExactArgs[A](agenttool.New(name, desc,
		func(ctx context.Context, in A) (agenttool.Result, error) {
			m, err := t.manager(ctx)
			if err != nil {
				return agenttool.Result{}, err
			}
			raw, _ := json.Marshal(in) // arguments just read from JSON
			rel, _ := t.asksFor(raw)
			// A session that claims has had the project looked for in the claim.
			if rel != "" && !t.claimed.Load() {
				t.locate(ctx, m, rel)
			}
			before := m.Status()
			a, err := run(ctx, m, in)
			if err != nil {
				return agenttool.Result{}, err
			}
			if rel != "" {
				a.lines = append(a.lines, t.withheld(ctx, m, rel)...)
			}
			lines := append(startedLines(a.meta, before), t.unlistedLine(a)...)
			return t.result(append(lines, a.lines...)), nil
		}, t.claim(name)))
}

// claim is the claim of a tool that takes a file: the file read, or the whole
// workspace for a call that names none, and the start the query would make of each
// server it asks that is off or failed, so a policy that allows reads does not
// thereby allow a start.
func (t *toolkit) claim(name string) agenttool.Option {
	base := tools.FileFacts(t.files, name, "file", ".")
	return agenttool.WithFacts(func(ctx context.Context, raw json.RawMessage) (agenttool.Facts, error) {
		t.claimed.Store(true)
		f, err := base(ctx, raw)
		if err != nil {
			return f, err
		}
		var pairs []string
		starts, room := t.startsOf(ctx, raw)
		for _, s := range starts {
			f.Calls = append(f.Calls, subject("language_server:start:"+s.Ecosystem+":"+dirName(s.Dir)))
			pairs = append(pairs, pairKey(lsp.Pair{Ecosystem: s.Ecosystem, Dir: s.Dir}))
		}
		if room {
			f.Calls = append(f.Calls, subject(makeRoom))
		}
		var file struct{ Stamp string }
		if err := json.Unmarshal(f.Rewrite, &file); err != nil {
			return f, err
		}
		f.Rewrite, err = sealArgs(f.Rewrite, name, sealed{File: file.Stamp, Pairs: pairs, Room: room})
		return f, err
	})
}

// asksFor is what raw's call asks about: the file or directory it names, as the
// manager names it, "" for none; and whether it searches the workspace.
func (t *toolkit) asksFor(raw json.RawMessage) (rel string, bare bool) {
	var in struct {
		File   string `json:"file"`
		Symbol string `json:"symbol"`
		Query  string `json:"query"`
	}
	if json.Unmarshal(raw, &in) != nil {
		return "", false
	}
	if in.File != "" {
		rel, err := t.files.Rel(in.File)
		if err != nil {
			return "", false
		}
		in.File = rel
	}
	return in.File, in.Symbol != "" || in.Query != ""
}

// makeRoom is the subject of a start past the most that run at once, which ends the
// server idle longest, whichever that is when the call runs.
const makeRoom = "language_server:make-room"

// startsOf are the servers raw's call would start, and whether another would be
// ended for them.
func (t *toolkit) startsOf(ctx context.Context, raw json.RawMessage) ([]lsp.PairStatus, bool) {
	rel, bare := t.asksFor(raw)
	mgr, err := t.p.manager(ctx, t.ws)
	if err != nil {
		return nil, false
	}
	out := slices.DeleteFunc(t.targets(ctx, mgr, rel, bare), func(s lsp.PairStatus) bool {
		return s.State != lsp.StateOff && s.State != lsp.StateFailed
	})
	return out, t.p.full(mgr, len(out))
}

// asks runs one of the queries about a symbol at each position it may mean until
// one is answered with something, or gives the lines that say why there is none.
func (t *toolkit) asks(ctx context.Context, m *lsp.Manager, name, stamp string, w where, ask func(ctx context.Context, p lsp.Position) (a answer, some bool, err error)) (answer, error) {
	ctx, err := t.check(ctx, name, ".", w.File, stamp)
	if err != nil {
		return answer{}, err
	}
	pos, lines, err := t.find(ctx, m, w)
	if err != nil {
		return answer{}, err
	}
	a := answer{lines: lines}
	for _, p := range pos {
		var some bool
		if a, some, err = ask(ctx, p); err != nil || some {
			break
		}
	}
	return a, err
}

// langs are the ecosystems of the servers on offer, for the descriptions.
func (t *toolkit) langs() string { return strings.Join(t.p.o.Enabled, ", ") }

func (t *toolkit) definition() agenttool.Tool {
	return fileTool(t, toolDefinition,
		"Find where a function, method, type, field, variable or constant is defined, and show its source: use this, not grep, when you have its name. "+
			"Give symbol, its name, alone ("+nameHelp+"). It answers with the place, the comment above it and the declaration's own source with line numbers, so no read has to follow. "+langHelp+t.langs()+".",
		func(ctx context.Context, m *lsp.Manager, in posArgs) (answer, error) {
			return t.asks(ctx, m, toolDefinition, in.Stamp, where{in.Symbol, in.File, in.Line, in.Column, in.Occurrence},
				func(ctx context.Context, p lsp.Position) (answer, bool, error) {
					res, err := m.Definition(ctx, p)
					lines := locationLines(res.Meta, res.Locations, nil, "no definition found")
					if len(res.Locations) == 1 && !res.Locations[0].Outside {
						lines = append(lines, t.declaration(res.Locations[0].File, res.Locations[0].Line)...)
					}
					return answer{res.Meta, lines}, len(res.Locations) > 0, err
				})
		})
}

func (t *toolkit) references() agenttool.Tool {
	return fileTool(t, toolReferences,
		"Find every use of a function, method, type, field, variable or constant (who calls it, what breaks when it changes): use this, not grep, which also finds comments and other things of the same name. "+
			"Give symbol, its name, alone ("+nameHelp+"). Each line is path:line:column, the source line and the function it is in. "+langHelp+t.langs()+".",
		func(ctx context.Context, m *lsp.Manager, in referencesArgs) (answer, error) {
			return t.asks(ctx, m, toolReferences, in.Stamp, where{in.Symbol, in.File, in.Line, in.Column, in.Occurrence},
				func(ctx context.Context, p lsp.Position) (answer, bool, error) {
					res, err := m.References(ctx, p, in.IncludeDeclaration)
					if err != nil {
						return answer{}, false, err
					}
					return answer{res.Meta, locationLines(res.Meta, res.Locations, t.holders(ctx, m, res.Locations), "no references found")}, len(res.Locations) > 0, nil
				})
		})
}

func (t *toolkit) hover() agenttool.Tool {
	return fileTool(t, toolHover,
		"Show the type or signature and the documentation of a symbol, also one of a dependency or the standard library, without its source: use this in place of looking for its file. "+
			"Give symbol, its name, alone ("+nameHelp+"); for one that a dependency declares, give file too, a file that uses it. "+langHelp+t.langs()+".",
		func(ctx context.Context, m *lsp.Manager, in posArgs) (answer, error) {
			return t.asks(ctx, m, toolHover, in.Stamp, where{in.Symbol, in.File, in.Line, in.Column, in.Occurrence},
				func(ctx context.Context, p lsp.Position) (answer, bool, error) {
					res, err := m.Hover(ctx, p)
					return answer{res.Meta, hoverLines(res)}, res.Text != "", err
				})
		})
}

func (t *toolkit) symbols() agenttool.Tool {
	return fileTool(t, toolSymbols,
		"Search the workspace's functions, types, methods, fields and constants by name or part of one (query), or list what a file declares (file): use this, not grep for a declaration, when you do not know a symbol's exact name or its file. "+
			"Each line has the path, line and source line. "+langHelp+t.langs()+".",
		func(ctx context.Context, m *lsp.Manager, in symbolsArgs) (answer, error) {
			ctx, err := t.check(ctx, toolSymbols, ".", in.File, in.Stamp)
			if err != nil {
				return answer{}, err
			}
			rel := ""
			if in.File != "" {
				if rel, err = t.rel(in.File); err != nil {
					return answer{}, err
				}
			}
			if in.Query == "" && in.File == "" || in.Query != "" && in.File != "" && !t.isDir(rel) {
				return answer{}, errors.New("give either file or query, one of the two (or query and a directory)")
			}
			if in.Query == "" {
				res, err := m.Symbols(ctx, rel)
				return answer{res.Meta, symbolLines(res)}, err
			}
			started, err := t.startAll(ctx, m, t.targets(ctx, m, rel, true))
			if err != nil {
				return answer{}, err
			}
			res, err := search(ctx, m, in.Query, nameParts(in.Query))
			if err != nil {
				return answer{}, err
			}
			res.Symbols = under(res.Symbols, rel)
			return answer{res.Meta, append(started, t.foundLines(m, res, in.Query)...)}, nil
		})
}

func (t *toolkit) rename() agenttool.Tool {
	return fileTool(t, toolRename,
		"List every edit that renames a function, method, type, field or variable, in all files and tests: use this, not grep, before you rename anything. "+
			"Give symbol, its name now, alone ("+nameHelp+"), and new_name. It applies nothing and writes nothing: you apply each edit yourself with the edit tool (within a file from the last edit to the first, so the lines you have not reached keep their places). "+langHelp+t.langs()+".",
		func(ctx context.Context, m *lsp.Manager, in renameArgs) (answer, error) {
			if in.NewName == "" {
				return answer{}, errors.New("new_name is required")
			}
			return t.asks(ctx, m, toolRename, in.Stamp, where{in.Symbol, in.File, in.Line, in.Column, in.Occurrence},
				func(ctx context.Context, p lsp.Position) (answer, bool, error) {
					res, err := m.Rename(ctx, p, in.NewName)
					return answer{res.Meta, renameLines(res)}, len(res.Files) > 0, err
				})
		})
}

func (t *toolkit) diagnostics() agenttool.Tool {
	return fileTool(t, toolDiagnostics,
		"Show the compile errors and warnings of a file, or with no file of the whole place, without a build: use this for why something does not compile, and after your last edit. "+
			"With no file it asks the servers that are running and starts none. A file the server has not answered for since its last change is listed as unsettled, and the list is not final until it is settled. "+langHelp+t.langs()+".",
		func(ctx context.Context, m *lsp.Manager, in diagnosticsArgs) (answer, error) {
			ctx, err := t.check(ctx, toolDiagnostics, ".", in.File, in.Stamp)
			if err != nil {
				return answer{}, err
			}
			rel := ""
			if in.File != "" {
				var err error
				if rel, err = t.rel(in.File); err != nil {
					return answer{}, err
				}
			}
			res, err := m.Diagnostics(ctx, rel)
			if err != nil {
				return answer{}, err
			}
			lines := diagnosticLines(res)
			if rel == "" && res.Answered && len(errorsOf(res)) == 0 {
				lines = append(partLines(m), lines...)
			}
			return answer{res.Meta, lines}, nil
		})
}

// nameHelp and langHelp are said in the tools' descriptions.
const (
	nameHelp = "Name, Type.Method or pkg.Name"
	langHelp = "The answer is the language server's, which starts by itself when it is allowed. For code in: "
)

// cleanErr is an error of the manager's or of discovery, whose text may hold a
// name from the place, as server text is cleaned.
func cleanErr(err error) error { return errors.New(one(err.Error())) }

// oneAction is an action as it goes into a subject: its first 32 characters of
// lower-case letters and digits, and "none" for the rest.
func oneAction(a string) string {
	var b strings.Builder
	for _, r := range a {
		if b.Len() >= 32 {
			break
		}
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "none"
	}
	return b.String()
}
