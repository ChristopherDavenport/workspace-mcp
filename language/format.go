package language

import (
	"fmt"
	"path"
	"strings"
	"unicode/utf8"

	"github.com/ChristopherDavenport/agentecosystem/lsp"
)

// The tools answer in text for a model, in the style of grep: one location a
// line as path:line:col: text, and a first line for whatever the model must
// know (not answered, the state, that the server may be behind, a cut, the
// files not settled).

// words rewrites the manager's advice to the tool that does it. The manager's
// messages carry what a server said, so they are cleaned as server text is.
func words(msg string) string {
	msg = strings.ReplaceAll(msg, "Start it again with Start;", "Start it again with language_server (action start);")
	return one(msg)
}

// serverText is s without what could forge or hide the structure of a result: C0
// controls but tab and newline (the caller splits on newlines), DEL, C1
// controls, and the bidi controls U+202A to U+202E and U+2066 to U+2069.
// Everything a server or a file in the place wrote goes through it.
func serverText(s string) string {
	if !strings.ContainsFunc(s, unwanted) {
		return s
	}
	return strings.Map(func(r rune) rune {
		if unwanted(r) {
			return -1
		}
		return r
	}, s)
}

func unwanted(r rune) bool {
	switch {
	case r == '\t' || r == '\n':
		return false
	case r < 0x20, r == 0x7f, r >= 0x80 && r <= 0x9f:
		return true
	case r >= 0x202a && r <= 0x202e, r >= 0x2066 && r <= 0x2069:
		return true
	}
	return false
}

// oneLine is s with every white space run, a newline among them, a space.
func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// one is a single-line field from a server or the place: cleaned, on one line.
func one(s string) string { return oneLine(serverText(s)) }

// block is text a server wrote of any length, shown under a label of ours with
// every line prefixed, so that only the tool's own words begin a line.
func block(label, text string) []string {
	out := []string{label}
	for _, l := range strings.Split(strings.TrimRight(serverText(text), "\n"), "\n") {
		out = append(out, blockPrefix+l)
	}
	return out
}

// blockPrefix begins every line of a block.
const blockPrefix = "  | "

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
		out = append(out, fmt.Sprintf("%s dir=%s state=%s starts=%d command: %s", one(p.Ecosystem), one(dirName(p.Dir)), p.State, p.Starts, one(strings.Join(p.Command, " "))))
		if p.Failure != "" {
			out = append(out, block("  the server failed and printed:", p.Failure)...)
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
			lines = append(lines, statusLines(m.Pairs)...)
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

// startedLines are the header lines for what a query did to the servers: the
// start it made, and the servers the manager stopped.
func startedLines(m lsp.Meta, before []lsp.PairStatus) []string {
	var out []string
	if m.Server != nil {
		prev := 0
		for _, b := range before {
			if b.Ecosystem == m.Server.Ecosystem && b.Dir == m.Server.Dir {
				prev = b.Starts
			}
		}
		if m.Server.Starts > prev {
			out = append(out, fmt.Sprintf("started: %s %s (start %d)", one(m.Server.Ecosystem), one(dirName(m.Server.Dir)), m.Server.Starts))
		}
	}
	return append(out, stoppedLines(metaStopped(m))...)
}

// metaStopped are the servers the manager stopped during the call, as it says
// them: agentecosystem v0.0.2's Meta.Stopped, which v0.0.1 has not. This is the
// one place that reads it.
func metaStopped(lsp.Meta) []string { return nil }

// stoppedLines are the header lines for servers the manager stopped.
func stoppedLines(stopped []string) []string {
	var out []string
	for _, s := range stopped {
		out = append(out, "stopped: "+one(s))
	}
	return out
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
	s := fmt.Sprintf("%s:%d:%d:", one(l.File), l.Line, l.Column)
	if l.Text != "" {
		s += " " + one(l.Text)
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
	return append(lines, block("hover text:", text)...)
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
		l := fmt.Sprintf("%s:%d:%d: %s %s", one(s.File), s.Line, s.Column, one(s.Kind), one(s.Name))
		if s.Container != "" {
			l += " (in " + one(s.Container) + ")"
		}
		if s.Detail != "" {
			l += " " + one(s.Detail)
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
			l := fmt.Sprintf("%s:%d:%d-%d:%d: replace with", one(f.File), e.Line, e.Column, e.EndLine, e.EndColumn)
			multi := strings.Contains(serverText(e.NewText), "\n")
			if multi {
				l += " the lines below"
			} else {
				l += fmt.Sprintf(" %q", serverText(e.NewText))
			}
			if e.NewTextCut {
				l += " [new text cut]"
			}
			if e.OldLine != "" {
				l += "  (line now: " + one(e.OldLine) + ")"
			}
			if f.Outside {
				l += "  [outside the workspace]"
			}
			lines = append(lines, l)
			if multi {
				for _, bl := range strings.Split(strings.TrimRight(serverText(e.NewText), "\n"), "\n") {
					lines = append(lines, blockPrefix+bl)
				}
			}
		}
	}
	for _, u := range r.Unsupported {
		lines = append(lines, "not applied, not an edit: "+one(u))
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
			names = append(names, one(u.File))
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
		l := fmt.Sprintf("%s:%d:%d: %s: %s", one(d.File), d.Line, d.Column, one(d.Severity), one(d.Message))
		var tag []string
		if d.Source != "" {
			tag = append(tag, one(d.Source))
		}
		if d.Code != "" {
			tag = append(tag, one(d.Code))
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

// covers says whether the pair serves the file (relative to the workspace root):
// its directory holds it and one of its globs matches what is below the
// directory. It follows lsp's own rule, for a claim made before the query; a
// "**" segment matches any number of directories and a "{a,b}" group alternates.
func covers(p lsp.PairStatus, file string) bool {
	rel := file
	if p.Dir != "" {
		r, ok := strings.CutPrefix(file, p.Dir+"/")
		if !ok {
			return false
		}
		rel = r
	}
	for _, g := range p.Globs {
		for _, e := range expandBraces(g) {
			if matchSegments(strings.Split(e, "/"), strings.Split(rel, "/")) {
				return true
			}
		}
	}
	return false
}

// expandBraces are the globs a "{a,b}" group of p stands for, one level.
func expandBraces(p string) []string {
	open := strings.IndexByte(p, '{')
	if open < 0 {
		return []string{p}
	}
	end := strings.IndexByte(p[open:], '}')
	if end < 0 {
		return []string{p}
	}
	end += open
	var out []string
	for _, alt := range strings.Split(p[open+1:end], ",") {
		out = append(out, expandBraces(p[:open]+alt+p[end+1:])...)
	}
	return out
}

func matchSegments(pat, name []string) bool {
	for len(pat) > 0 {
		if pat[0] == "**" {
			for i := 0; i <= len(name); i++ {
				if matchSegments(pat[1:], name[i:]) {
					return true
				}
			}
			return false
		}
		if len(name) == 0 {
			return false
		}
		if ok, err := path.Match(pat[0], name[0]); err != nil || !ok {
			return false
		}
		pat, name = pat[1:], name[1:]
	}
	return len(name) == 0
}
