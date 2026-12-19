package language

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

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
func (t *toolkit) manager() (*lsp.Manager, error) {
	m, err := t.p.manager(t.ws)
	if err != nil {
		return nil, fmt.Errorf("the language servers are not available: %w", err)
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
func (t *toolkit) position(name, stamp, file string, line, column int, symbol string, occurrence int) (lsp.Position, error) {
	if err := t.files.CheckFile(name, "", file, stamp); err != nil {
		return lsp.Position{}, err
	}
	rel, err := t.rel(file)
	if err != nil {
		return lsp.Position{}, err
	}
	if (column > 0) == (symbol != "") {
		return lsp.Position{}, errors.New("give either column or symbol, one of the two")
	}
	if column < 0 || occurrence < 0 {
		return lsp.Position{}, errors.New("column and occurrence are 1-based, not negative")
	}
	return lsp.Position{File: rel, Line: line, Column: column, Symbol: symbol, Occurrence: occurrence}, nil
}

func (t *toolkit) server() agenttool.Tool {
	desc := "Show, start or stop the language servers of this workspace. " +
		"action status lists every server: its ecosystem, directory, state (off, starting, ready or failed), command and how many times it was started; for a failed one, what it printed. " +
		"Starting a server runs it, and a language server runs the project's code to analyse it; a start needs the server's own configuration to allow it. " +
		"A query (definition, references, hover, symbols of a file, rename, diagnostics of a file) starts the server that covers its file when it is allowed; nothing restarts a server that failed, and start does. " +
		"Name an ecosystem (and dir) for one server, or none for all. " +
		"Enabled here: " + strings.Join(t.p.o.Enabled, ", ") + "."
	return tools.ExactArgs[serverArgs](agenttool.New(toolServer, desc,
		func(ctx context.Context, in serverArgs) (agenttool.Result, error) {
			m, err := t.manager()
			if err != nil {
				return agenttool.Result{}, err
			}
			lines, err := t.serverAction(ctx, m, in)
			if err != nil {
				return agenttool.Result{}, err
			}
			return t.result(lines), nil
		},
		agenttool.WithFacts(func(_ context.Context, raw json.RawMessage) (agenttool.Facts, error) {
			var in serverArgs
			if err := json.Unmarshal(raw, &in); err != nil {
				return agenttool.Facts{}, err
			}
			calls := []agenttool.FactCall{}
			if in.Action == "start" || in.Action == "stop" {
				ecos := t.p.o.Enabled
				if in.Ecosystem != "" {
					ecos = []string{in.Ecosystem}
				}
				for _, e := range ecos {
					calls = append(calls, subject("language_server:"+in.Action+":"+e))
				}
			}
			return agenttool.Facts{Calls: calls}, nil
		})))
}

func (t *toolkit) serverAction(ctx context.Context, m *lsp.Manager, in serverArgs) ([]string, error) {
	switch in.Action {
	case "status":
		return statusLines(m.Status()), nil
	case "start", "stop":
	default:
		return nil, fmt.Errorf("action is status, start or stop, not %q", in.Action)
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
	var lines []string
	for _, s := range targets {
		if in.Action == "stop" {
			st, err := m.Stop(ctx, s.Ecosystem, s.Dir)
			if err != nil {
				return nil, err
			}
			lines = append(lines, statusLines([]lsp.PairStatus{st})...)
			continue
		}
		res, err := m.Start(ctx, s.Ecosystem, s.Dir)
		if err != nil {
			return nil, err
		}
		if res.Message != "" {
			lines = append(lines, fmt.Sprintf("%s %s: %s", s.Ecosystem, dirName(s.Dir), words(res.Message)))
		}
		lines = append(lines, statusLines([]lsp.PairStatus{res.Status})...)
	}
	return lines, nil
}

// fileTool is a tool that takes a file: its claim names the file as read's does.
func fileTool[A any](t *toolkit, name, desc, def, field string, run func(ctx context.Context, m *lsp.Manager, in A) ([]string, error)) agenttool.Tool {
	return tools.ExactArgs[A](agenttool.New(name, desc,
		func(ctx context.Context, in A) (agenttool.Result, error) {
			m, err := t.manager()
			if err != nil {
				return agenttool.Result{}, err
			}
			lines, err := run(ctx, m, in)
			if err != nil {
				return agenttool.Result{}, err
			}
			return t.result(lines), nil
		}, tools.FileClaim(t.files, name, field, def)))
}

func (t *toolkit) definition() agenttool.Tool {
	return fileTool(t, toolDefinition,
		"Find where the symbol at a position is defined, from the language server. "+posHelp,
		"", "file", func(ctx context.Context, m *lsp.Manager, in posArgs) ([]string, error) {
			p, err := t.position(toolDefinition, in.Stamp, in.File, in.Line, in.Column, in.Symbol, in.Occurrence)
			if err != nil {
				return nil, err
			}
			res, err := m.Definition(ctx, p)
			if err != nil {
				return nil, err
			}
			return locationLines(res.Meta, res.Locations, "no definition found"), nil
		})
}

func (t *toolkit) references() agenttool.Tool {
	return fileTool(t, toolReferences,
		"Find the references to the symbol at a position, from the language server. "+posHelp,
		"", "file", func(ctx context.Context, m *lsp.Manager, in referencesArgs) ([]string, error) {
			p, err := t.position(toolReferences, in.Stamp, in.File, in.Line, in.Column, in.Symbol, in.Occurrence)
			if err != nil {
				return nil, err
			}
			res, err := m.References(ctx, p, in.IncludeDeclaration)
			if err != nil {
				return nil, err
			}
			return locationLines(res.Meta, res.Locations, "no references found"), nil
		})
}

func (t *toolkit) hover() agenttool.Tool {
	return fileTool(t, toolHover,
		"Show what the language server says about the symbol at a position: its type and documentation. "+posHelp,
		"", "file", func(ctx context.Context, m *lsp.Manager, in posArgs) ([]string, error) {
			p, err := t.position(toolHover, in.Stamp, in.File, in.Line, in.Column, in.Symbol, in.Occurrence)
			if err != nil {
				return nil, err
			}
			res, err := m.Hover(ctx, p)
			if err != nil {
				return nil, err
			}
			return hoverLines(res), nil
		})
}

func (t *toolkit) symbols() agenttool.Tool {
	return fileTool(t, toolSymbols,
		"List the symbols of a file (file), or search the workspace's symbols (query) across the language servers that are running; a query starts none.",
		".", "file", func(ctx context.Context, m *lsp.Manager, in symbolsArgs) ([]string, error) {
			if err := t.files.CheckFile(toolSymbols, ".", in.File, in.Stamp); err != nil {
				return nil, err
			}
			if (in.File == "") == (in.Query == "") {
				return nil, errors.New("give either file or query, one of the two")
			}
			var res lsp.SymbolsResult
			var err error
			if in.File != "" {
				var rel string
				if rel, err = t.rel(in.File); err != nil {
					return nil, err
				}
				res, err = m.Symbols(ctx, rel)
			} else {
				res, err = m.WorkspaceSymbols(ctx, in.Query)
			}
			if err != nil {
				return nil, err
			}
			return symbolLines(res), nil
		})
}

func (t *toolkit) rename() agenttool.Tool {
	return fileTool(t, toolRename,
		"Ask the language server for the edits that rename the symbol at a position. It applies nothing and writes nothing: it returns the edit list, and you apply each edit yourself with the edit tool (within a file from the last edit to the first, so the lines you have not reached keep their places). "+posHelp,
		"", "file", func(ctx context.Context, m *lsp.Manager, in renameArgs) ([]string, error) {
			p, err := t.position(toolRename, in.Stamp, in.File, in.Line, in.Column, in.Symbol, in.Occurrence)
			if err != nil {
				return nil, err
			}
			if in.NewName == "" {
				return nil, errors.New("new_name is required")
			}
			res, err := m.Rename(ctx, p, in.NewName)
			if err != nil {
				return nil, err
			}
			return renameLines(res), nil
		})
}

func (t *toolkit) diagnostics() agenttool.Tool {
	return fileTool(t, toolDiagnostics,
		"Read the language server's diagnostics (errors, warnings) for a file, or with no file for the whole place from the servers that are running (that starts none). Nothing is pushed to you: edit, then call this. A file the server has not answered for since its last change is listed as unsettled, and the list is not final until it is settled.",
		".", "file", func(ctx context.Context, m *lsp.Manager, in diagnosticsArgs) ([]string, error) {
			if err := t.files.CheckFile(toolDiagnostics, ".", in.File, in.Stamp); err != nil {
				return nil, err
			}
			rel := ""
			if in.File != "" {
				var err error
				if rel, err = t.rel(in.File); err != nil {
					return nil, err
				}
			}
			res, err := m.Diagnostics(ctx, rel)
			if err != nil {
				return nil, err
			}
			return diagnosticLines(res), nil
		})
}

// posHelp ends the descriptions of the tools that take a position.
const posHelp = "Give the file, the 1-based line, and either the column (in characters) or the symbol text to find on that line (and its occurrence). The server covering the file is started when its configuration allows it."
