package language

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

// posArgs are the arguments of the tools that ask about a position.
type posArgs struct {
	File       string `json:"file" desc:"The file, relative to the workspace root or absolute inside it"`
	Line       int    `json:"line" desc:"The line, 1-based"`
	Column     int    `json:"column,omitempty" desc:"The column, 1-based, in characters; or give symbol"`
	Symbol     string `json:"symbol,omitempty" desc:"Text to find on the line, whose start is the position; or give column"`
	Occurrence int    `json:"occurrence,omitempty" desc:"Which occurrence of symbol on the line, 1-based; the first if left out"`
	Stamp      string `json:"stamp,omitempty" desc:"Set by the harness; leave it out"`
}

type referencesArgs struct {
	File               string `json:"file" desc:"The file, relative to the workspace root or absolute inside it"`
	Line               int    `json:"line" desc:"The line, 1-based"`
	Column             int    `json:"column,omitempty" desc:"The column, 1-based, in characters; or give symbol"`
	Symbol             string `json:"symbol,omitempty" desc:"Text to find on the line, whose start is the position; or give column"`
	Occurrence         int    `json:"occurrence,omitempty" desc:"Which occurrence of symbol on the line, 1-based; the first if left out"`
	IncludeDeclaration bool   `json:"include_declaration,omitempty" desc:"Also list the declaration itself"`
	Stamp              string `json:"stamp,omitempty" desc:"Set by the harness; leave it out"`
}

type symbolsArgs struct {
	File  string `json:"file,omitempty" desc:"A file, to list its symbols; or give query"`
	Query string `json:"query,omitempty" desc:"Text to search the workspace's symbols for, across the servers that are running; or give file"`
	Stamp string `json:"stamp,omitempty" desc:"Set by the harness; leave it out"`
}

type renameArgs struct {
	File       string `json:"file" desc:"The file, relative to the workspace root or absolute inside it"`
	Line       int    `json:"line" desc:"The line, 1-based"`
	Column     int    `json:"column,omitempty" desc:"The column, 1-based, in characters; or give symbol"`
	Symbol     string `json:"symbol,omitempty" desc:"Text to find on the line, whose start is the position; or give column"`
	Occurrence int    `json:"occurrence,omitempty" desc:"Which occurrence of symbol on the line, 1-based; the first if left out"`
	NewName    string `json:"new_name" desc:"The name to give the symbol"`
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

// position reads a position's arguments: a file, a line and a column or a
// symbol, not both.
func (t *toolkit) position(ctx context.Context, name, stamp, file string, line, column int, symbol string, occurrence int) (context.Context, lsp.Position, error) {
	ctx, err := t.check(ctx, name, "", file, stamp)
	if err != nil {
		return ctx, lsp.Position{}, err
	}
	rel, err := t.rel(file)
	if err != nil {
		return ctx, lsp.Position{}, err
	}
	if (column > 0) == (symbol != "") {
		return ctx, lsp.Position{}, errors.New("give either column or symbol, one of the two")
	}
	if column < 0 || occurrence < 0 {
		return ctx, lsp.Position{}, errors.New("column and occurrence are 1-based, not negative")
	}
	return ctx, lsp.Position{File: rel, Line: line, Column: column, Symbol: symbol, Occurrence: occurrence}, nil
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
				var pairs []lsp.Pair
				if m, err := t.p.manager(ctx, t.ws); err == nil {
					pairs = m.Pairs()
				}
				var named []string
				for _, pr := range pairs {
					if in.Ecosystem != "" && (pr.Ecosystem != in.Ecosystem || pr.Dir != strings.Trim(in.Dir, "/")) {
						continue
					}
					calls = append(calls, subject("language_server:"+in.Action+":"+pr.Ecosystem+":"+dirName(pr.Dir)))
					named = append(named, pairKey(pr))
				}
				if in.Action == "start" {
					var err error
					if rewrite, err = sealArgs(raw, serverScope(in), sealed{Pairs: named}); err != nil {
						return agenttool.Facts{}, err
					}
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
	if in.Action == "start" {
		var err error
		if ctx, _, err = t.may(ctx, serverScope(in), in.Stamp); err != nil {
			return nil, err
		}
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
func fileTool[A any](t *toolkit, name, desc, def, field string, run func(ctx context.Context, m *lsp.Manager, in A) (answer, error)) agenttool.Tool {
	return tools.ExactArgs[A](agenttool.New(name, desc,
		func(ctx context.Context, in A) (agenttool.Result, error) {
			m, err := t.manager(ctx)
			if err != nil {
				return agenttool.Result{}, err
			}
			raw, _ := json.Marshal(in) // arguments just read from JSON
			rel, named := t.relOf(raw, field)
			// A session that claims has had the project looked for in the claim.
			if named && !t.claimed.Load() {
				t.locate(ctx, m, rel)
			}
			before := m.Status()
			a, err := run(ctx, m, in)
			if err != nil {
				return agenttool.Result{}, err
			}
			if named {
				a.lines = append(a.lines, t.withheld(ctx, m, rel)...)
			}
			return t.result(append(startedLines(a.meta, before), a.lines...)), nil
		}, t.claim(name, def, field)))
}

// claim is the claim of a tool that takes a file: the file read, and when the
// server that covers it is off or failed, the start the query would make, so a
// policy that allows reads does not thereby allow a start.
func (t *toolkit) claim(name, def, field string) agenttool.Option {
	base := tools.FileFacts(t.files, name, field, def)
	return agenttool.WithFacts(func(ctx context.Context, raw json.RawMessage) (agenttool.Facts, error) {
		t.claimed.Store(true)
		f, err := base(ctx, raw)
		if err != nil {
			return f, err
		}
		sub, pairs := t.startSubject(ctx, raw, field)
		if sub != "" {
			f.Calls = append(f.Calls, subject(sub))
		}
		var file struct{ Stamp string }
		if err := json.Unmarshal(f.Rewrite, &file); err != nil {
			return f, err
		}
		f.Rewrite, err = sealArgs(f.Rewrite, name, sealed{File: file.Stamp, Pairs: pairs})
		return f, err
	})
}

// relOf is the file raw's field names, as the manager names it; false for none.
func (t *toolkit) relOf(raw json.RawMessage, field string) (string, bool) {
	var m map[string]json.RawMessage
	var file string
	if json.Unmarshal(raw, &m) != nil || json.Unmarshal(m[field], &file) != nil || file == "" {
		return "", false
	}
	rel, err := t.files.Rel(file)
	return rel, err == nil
}

// startSubject is the subject of the start a query on the file in raw's field
// would make, and the pair it starts; "" and none when there is none: no file,
// no pair covers it, or its server runs.
func (t *toolkit) startSubject(ctx context.Context, raw json.RawMessage, field string) (string, []string) {
	rel, ok := t.relOf(raw, field)
	if !ok {
		return "", nil
	}
	mgr, err := t.p.manager(ctx, t.ws)
	if err != nil {
		return "", nil
	}
	t.locate(ctx, mgr, rel)
	best, ok := mgr.PairFor(rel)
	if !ok || (best.State != lsp.StateOff && best.State != lsp.StateFailed) {
		return "", nil
	}
	pair := pairKey(lsp.Pair{Ecosystem: best.Ecosystem, Dir: best.Dir})
	return "language_server:start:" + best.Ecosystem + ":" + dirName(best.Dir), []string{pair}
}

func (t *toolkit) definition() agenttool.Tool {
	return fileTool(t, toolDefinition,
		"Find where the symbol at a position is defined, from the language server. "+posHelp,
		"", "file", func(ctx context.Context, m *lsp.Manager, in posArgs) (answer, error) {
			ctx, p, err := t.position(ctx, toolDefinition, in.Stamp, in.File, in.Line, in.Column, in.Symbol, in.Occurrence)
			if err != nil {
				return answer{}, err
			}
			res, err := m.Definition(ctx, p)
			if err != nil {
				return answer{}, err
			}
			return answer{res.Meta, locationLines(res.Meta, res.Locations, "no definition found")}, nil
		})
}

func (t *toolkit) references() agenttool.Tool {
	return fileTool(t, toolReferences,
		"Find the references to the symbol at a position, from the language server. "+posHelp,
		"", "file", func(ctx context.Context, m *lsp.Manager, in referencesArgs) (answer, error) {
			ctx, p, err := t.position(ctx, toolReferences, in.Stamp, in.File, in.Line, in.Column, in.Symbol, in.Occurrence)
			if err != nil {
				return answer{}, err
			}
			res, err := m.References(ctx, p, in.IncludeDeclaration)
			if err != nil {
				return answer{}, err
			}
			return answer{res.Meta, locationLines(res.Meta, res.Locations, "no references found")}, nil
		})
}

func (t *toolkit) hover() agenttool.Tool {
	return fileTool(t, toolHover,
		"Show what the language server says about the symbol at a position: its type and documentation. "+posHelp,
		"", "file", func(ctx context.Context, m *lsp.Manager, in posArgs) (answer, error) {
			ctx, p, err := t.position(ctx, toolHover, in.Stamp, in.File, in.Line, in.Column, in.Symbol, in.Occurrence)
			if err != nil {
				return answer{}, err
			}
			res, err := m.Hover(ctx, p)
			if err != nil {
				return answer{}, err
			}
			return answer{res.Meta, hoverLines(res)}, nil
		})
}

func (t *toolkit) symbols() agenttool.Tool {
	return fileTool(t, toolSymbols,
		"List the symbols of a file (file), or search the workspace's symbols (query) across the language servers that are running; a query starts none.",
		".", "file", func(ctx context.Context, m *lsp.Manager, in symbolsArgs) (answer, error) {
			ctx, err := t.check(ctx, toolSymbols, ".", in.File, in.Stamp)
			if err != nil {
				return answer{}, err
			}
			if (in.File == "") == (in.Query == "") {
				return answer{}, errors.New("give either file or query, one of the two")
			}
			var res lsp.SymbolsResult
			if in.File != "" {
				var rel string
				if rel, err = t.rel(in.File); err != nil {
					return answer{}, err
				}
				res, err = m.Symbols(ctx, rel)
			} else {
				res, err = m.WorkspaceSymbols(ctx, in.Query)
			}
			if err != nil {
				return answer{}, err
			}
			return answer{res.Meta, symbolLines(res)}, nil
		})
}

func (t *toolkit) rename() agenttool.Tool {
	return fileTool(t, toolRename,
		"Ask the language server for the edits that rename the symbol at a position. It applies nothing and writes nothing: it returns the edit list, and you apply each edit yourself with the edit tool (within a file from the last edit to the first, so the lines you have not reached keep their places). "+posHelp,
		"", "file", func(ctx context.Context, m *lsp.Manager, in renameArgs) (answer, error) {
			ctx, p, err := t.position(ctx, toolRename, in.Stamp, in.File, in.Line, in.Column, in.Symbol, in.Occurrence)
			if err != nil {
				return answer{}, err
			}
			if in.NewName == "" {
				return answer{}, errors.New("new_name is required")
			}
			res, err := m.Rename(ctx, p, in.NewName)
			if err != nil {
				return answer{}, err
			}
			return answer{res.Meta, renameLines(res)}, nil
		})
}

func (t *toolkit) diagnostics() agenttool.Tool {
	return fileTool(t, toolDiagnostics,
		"Read the language server's diagnostics (errors, warnings) for a file, or with no file for the whole place from the servers that are running (that starts none). Nothing is pushed to you: edit, then call this. A file the server has not answered for since its last change is listed as unsettled, and the list is not final until it is settled.",
		".", "file", func(ctx context.Context, m *lsp.Manager, in diagnosticsArgs) (answer, error) {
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
			return answer{res.Meta, diagnosticLines(res)}, nil
		})
}

// posHelp ends the descriptions of the tools that take a position.
const posHelp = "Give the file, the 1-based line, and either the column (in characters) or the symbol text to find on that line (and its occurrence). The server covering the file is started when its configuration allows it."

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
