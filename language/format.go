package language

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/ChristopherDavenport/agentecosystem/lsp"
)

// The tools answer in text for a model, in the style of grep: one location a
// line as path:line:col: text, and a first line for whatever the model must
// know (not answered, the state, that the server may be behind, a cut, the
// files not settled).

// words rewrites the manager's advice to the tool that does it.
func words(msg string) string {
	msg = strings.ReplaceAll(msg, "Start it again with Start;", "Start it again with language_server (action start);")
	return oneLine(msg)
}

// oneLine is s with every white space run, a newline among them, a space.
func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

func dirName(dir string) string {
	if dir == "" {
		return "."
	}
	return dir
}

// statusLines list the pairs, one a line, with what a failed one printed under
// it.
func statusLines(ps []lsp.PairStatus) []string {
	var out []string
	for _, p := range ps {
		out = append(out, fmt.Sprintf("%s dir=%s state=%s starts=%d command: %s", p.Ecosystem, dirName(p.Dir), p.State, p.Starts, strings.Join(p.Command, " ")))
		if p.Failure != "" {
			for _, l := range strings.Split(strings.TrimRight(p.Failure, "\n"), "\n") {
				out = append(out, "  "+l)
			}
		}
	}
	if len(out) == 0 {
		return []string{"no language server is configured"}
	}
	return out
}

// header is the lines a result begins with, from what the query's Meta says,
// and whether the question was answered.
func header(m lsp.Meta) (lines []string, answered bool) {
	if !m.Answered {
		msg := m.Message
		if msg == "" {
			msg = "the language server gave no answer"
		}
		lines = append(lines, "not answered: "+words(msg))
		if m.State != "" {
			lines = append(lines, "state: "+string(m.State))
		}
		if len(m.Pairs) > 0 {
			lines = append(lines, "language servers:")
			for _, l := range statusLines(m.Pairs) {
				lines = append(lines, "  "+l)
			}
		}
		return lines, false
	}
	if m.Message != "" {
		lines = append(lines, "note: "+words(m.Message))
	}
	if m.Behind && !strings.Contains(m.Message, "behind") {
		lines = append(lines, "the server may be behind: it may not have seen the latest changes in the place")
	}
	if m.Truncated {
		lines = append(lines, "truncated: a bound cut the server's answer")
	}
	return lines, true
}

func locationLines(m lsp.Meta, locs []lsp.Location, none string) []string {
	lines, ok := header(m)
	if !ok {
		return lines
	}
	if len(locs) == 0 {
		return append(lines, none)
	}
	for _, l := range locs {
		lines = append(lines, locationLine(l))
	}
	return lines
}

func locationLine(l lsp.Location) string {
	s := fmt.Sprintf("%s:%d:%d:", l.File, l.Line, l.Column)
	if l.Text != "" {
		s += " " + strings.TrimSpace(oneLine(l.Text))
	}
	if l.Outside {
		s += "  [outside the workspace]"
	}
	return s
}

func hoverLines(r lsp.HoverResult) []string {
	lines, ok := header(r.Meta)
	if !ok {
		return lines
	}
	text := strings.TrimSpace(r.Text)
	if text == "" {
		return append(lines, "the server has nothing to say about this position")
	}
	return append(lines, strings.Split(text, "\n")...)
}

func symbolLines(r lsp.SymbolsResult) []string {
	lines, ok := header(r.Meta)
	if !ok {
		return lines
	}
	if len(r.Symbols) == 0 {
		return append(lines, "no symbols found")
	}
	for _, s := range r.Symbols {
		l := fmt.Sprintf("%s:%d:%d: %s %s", s.File, s.Line, s.Column, s.Kind, s.Name)
		if s.Container != "" {
			l += " (in " + s.Container + ")"
		}
		if s.Detail != "" {
			l += " " + oneLine(s.Detail)
		}
		if s.Outside {
			l += "  [outside the workspace]"
		}
		lines = append(lines, l)
	}
	return lines
}

func renameLines(r lsp.RenameResult) []string {
	lines, ok := header(r.Meta)
	if !ok {
		return lines
	}
	n := 0
	for _, f := range r.Files {
		n += len(f.Edits)
	}
	if n == 0 {
		return append(lines, "the server proposes no edits")
	}
	lines = append(lines, fmt.Sprintf("rename plan: %d edits in %d files; nothing was applied: apply each with the edit tool, last edit of a file first", n, len(r.Files)))
	for _, f := range r.Files {
		for _, e := range f.Edits {
			l := fmt.Sprintf("%s:%d:%d-%d:%d: replace with %q", f.File, e.Line, e.Column, e.EndLine, e.EndColumn, e.NewText)
			if e.NewTextCut {
				l += " [new text cut]"
			}
			if e.OldLine != "" {
				l += "  (line now: " + strings.TrimSpace(oneLine(e.OldLine)) + ")"
			}
			if f.Outside {
				l += "  [outside the workspace]"
			}
			lines = append(lines, l)
		}
	}
	for _, u := range r.Unsupported {
		lines = append(lines, "not applied, not an edit: "+oneLine(u))
	}
	return lines
}

func diagnosticLines(r lsp.DiagnosticsResult) []string {
	lines, ok := header(r.Meta)
	if !ok {
		return lines
	}
	if !r.Settled && len(r.Unsettled) > 0 {
		names := make([]string, 0, len(r.Unsettled))
		for _, u := range r.Unsettled {
			names = append(names, u.File)
		}
		lines = append(lines, "unsettled: "+strings.Join(names, ", ")+" (the server has not answered for their latest changes; the list is not final)")
	} else if !r.Settled {
		lines = append(lines, "unsettled: the server has not answered for the latest changes; the list is not final")
	}
	if r.Omitted > 0 {
		lines = append(lines, fmt.Sprintf("truncated: %d more diagnostics not listed", r.Omitted))
	}
	if r.NotKept > 0 || r.FilesNotKept > 0 {
		lines = append(lines, fmt.Sprintf("dropped by the client's bounds: %d diagnostics, %d files", r.NotKept, r.FilesNotKept))
	}
	if len(r.Diagnostics) == 0 {
		return append(lines, "no diagnostics")
	}
	for _, d := range r.Diagnostics {
		l := fmt.Sprintf("%s:%d:%d: %s: %s", d.File, d.Line, d.Column, d.Severity, oneLine(d.Message))
		var tag []string
		if d.Source != "" {
			tag = append(tag, d.Source)
		}
		if d.Code != "" {
			tag = append(tag, d.Code)
		}
		if len(tag) > 0 {
			l += " [" + strings.Join(tag, " ") + "]"
		}
		lines = append(lines, l)
	}
	return lines
}

// capLines joins lines and cuts the text at max bytes at a line end, saying
// how much was cut.
func capLines(lines []string, max int) string {
	var b strings.Builder
	for i, l := range lines {
		if !utf8.ValidString(l) {
			l = strings.ToValidUTF8(l, "\uFFFD")
		}
		if b.Len()+len(l)+1 > max {
			fmt.Fprintf(&b, "truncated: %d more lines not shown", len(lines)-i)
			return b.String()
		}
		b.WriteString(l)
		if i < len(lines)-1 {
			b.WriteByte('\n')
		}
	}
	return b.String()
}
