package language

import (
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/ChristopherDavenport/agentecosystem/lsp"

	"github.com/ChristopherDavenport/workspace-mcp/internal/clean"
)

// The tools answer in text for a model, in the style of grep: one location a
// line as path:line:col: text, and a first line for whatever the model must
// know (not answered, the state, that the server may be behind, a cut, the
// files not settled).

// words is a message of the manager's, which carries what a server said, cleaned
// as server text is. The manager names the tools in its advice (Options.StartHint).
func words(msg string) string { return one(msg) }

// serverText is s without what could forge or hide the structure of a result: C0
// controls but tab and newline (the caller splits on newlines), DEL, C1
// controls, and the bidi controls U+202A to U+202E and U+2066 to U+2069.
// Everything a server or a file in the place wrote goes through it.
func serverText(s string) string { return clean.Text(s) }

func unwanted(r rune) bool { return clean.Unwanted(r) }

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
		l := fmt.Sprintf("%s dir=%s state=%s starts=%d command: %s", one(p.Ecosystem), one(dirName(p.Dir)), p.State, p.Starts, one(strings.Join(p.Command, " ")))
		if p.Added {
			l += "; added when a file in it was asked about"
		}
		if p.StoppedFor != "" {
			l += "; stopped to make room for " + one(p.StoppedFor)
		}
		out = append(out, l)
		if p.Failure != "" {
			out = append(out, block("  the server failed and printed:", p.Failure)...)
		}
	}
	if len(out) == 0 {
		return []string{"no language server is configured"}
	}
	return out
}

// maxPairsListed is the most servers an answer that was not given lists.
const maxPairsListed = 12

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
		if n := len(m.Pairs); n > maxPairsListed {
			lines = append(lines, fmt.Sprintf("language servers: %d, the first %d (language_server status lists them all):", n, maxPairsListed))
			lines = append(lines, statusLines(m.Pairs[:maxPairsListed])...)
		} else if n > 0 {
			lines = append(lines, "language servers:")
			lines = append(lines, statusLines(m.Pairs)...)
		}
		return lines, false
	}
	_, rest := splitStopped(m)
	rest, cut := withoutUnlisted(rest)
	if rest != "" {
		lines = append(lines, "note: "+words(rest))
	}
	if m.Behind && !cut && !strings.Contains(m.Message, "behind") {
		lines = append(lines, "the server may be behind: it may not have seen the latest changes in the place")
	}
	if m.More > 0 {
		lines = append(lines, fmt.Sprintf("truncated: %d more", m.More))
	} else if m.Truncated {
		lines = append(lines, "truncated")
	}
	return lines, true
}

// unlisted is what the manager says of each answer when git could not tell it what
// changed: where there is no repository, of every one, right or not.
const unlisted = "git could not list what changed here, so the language server may not have seen the latest changes"

// withoutUnlisted is msg without that sentence, which unlistedLine says instead.
func withoutUnlisted(msg string) (string, bool) {
	before, after, found := strings.Cut(msg, unlisted)
	return strings.Trim(before+after, ". "), found
}

// unlistedLine says so once a session, and with each answer that found nothing, which
// is where it misleads; language_server status says it while it is so.
func (t *toolkit) unlistedLine(a answer) []string {
	was := t.unlisted.Load()
	cut := was
	if a.meta.Answered {
		cut = strings.Contains(a.meta.Message, unlisted)
		t.unlisted.Store(cut)
	}
	none := slices.ContainsFunc(a.lines, func(l string) bool { return strings.HasPrefix(l, "no ") })
	if !cut || was && !none {
		return nil
	}
	return []string{unlistedNote}
}

const unlistedNote = "note: git lists no changes here (no repository, or it failed), so a language server may not know of a change that a command made"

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
			out = append(out, startedLine(*m.Server))
		}
	}
	return append(out, stoppedLines(m)...)
}

func startedLine(s lsp.PairStatus) string {
	return fmt.Sprintf("started during this call: %s %s (start %d)", one(s.Ecosystem), one(dirName(s.Dir)), s.Starts)
}

// stoppedLines are the header lines for the servers the manager stopped to make
// room for the query's: its own sentence, "<pair> to start <pair>; at most N run
// at once".
func stoppedLines(m lsp.Meta) []string {
	if len(m.Stopped) == 0 {
		return nil
	}
	sentence, _ := splitStopped(m)
	return []string{"stopped: " + one(sentence)}
}

// splitStopped separates, in a Meta that stopped servers, the manager's sentence
// about them ("stopped X to start Y; at most N run at once", without its first
// word) from the rest of its message. A message in another form is the rest, and
// the sentence the names alone.
func splitStopped(m lsp.Meta) (sentence, rest string) {
	if len(m.Stopped) == 0 {
		return "", m.Message
	}
	const end = "run at once"
	if tail, ok := strings.CutPrefix(m.Message, "stopped "); ok {
		if i := strings.Index(tail, end); i >= 0 {
			return tail[:i+len(end)], strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(tail[i+len(end):]), "."))
		}
	}
	return strings.Join(m.Stopped, ", "), m.Message
}

// locationLines are the locations a line each, with what each lies in when in
// says it.
func locationLines(m lsp.Meta, locs []lsp.Location, in []string, none string) []string {
	lines, ok := header(m)
	if !ok {
		return lines
	}
	if len(locs) == 0 {
		return append(lines, none)
	}
	for i, l := range locs {
		s := locationLine(l)
		if i < len(in) && in[i] != "" {
			s += "  [in " + one(in[i]) + "]"
		}
		lines = append(lines, s)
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
		l := symbolLine(s)
		if s.Detail != "" {
			l += " " + one(s.Detail)
		}
		lines = append(lines, l)
	}
	return lines
}

func symbolLine(s lsp.Symbol) string {
	l := fmt.Sprintf("%s:%d:%d: %s %s", one(s.File), s.Line, s.Column, one(s.Kind), one(s.Name))
	if s.Container != "" {
		l += " (in " + one(s.Container) + ")"
	}
	if s.Outside {
		l += "  [outside the workspace]"
	}
	return l
}

// maxLike is the most symbols listed for a query beyond those of its very name:
// a server's search is fuzzy, and its tail is noise.
const maxLike = 30

// foundLines are the answer to a search of the workspace's symbols, those of the
// very name first, each with its source line.
func (t *toolkit) foundLines(m *lsp.Manager, r lsp.SymbolsResult, query string) []string {
	lines, ok := header(r.Meta)
	if !ok {
		return append(lines, notRunning(m)...)
	}
	if len(r.Symbols) == 0 {
		return append(append(lines, "no symbols found"), notRunning(m)...)
	}
	var same []lsp.Symbol
	if name := nameParts(query); len(name) > 0 {
		same = named(r.Symbols, name)
	}
	named := len(same)
	like := slices.DeleteFunc(slices.Clone(r.Symbols), func(s lsp.Symbol) bool { return slices.Contains(same, s) })
	if n := len(like) - maxLike; n > 0 {
		lines = append(lines, fmt.Sprintf("truncated: %d more names only like it", n))
		like = like[:maxLike]
	}
	if n := named - maxNamed; n > 0 {
		lines = append(lines, fmt.Sprintf("truncated: %d more of that very name", n))
		same = same[:maxNamed]
	}
	return append(lines, t.symbolLines(append(same, like...))...)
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

// partLines says, for an answer about the whole place that holds no error, which
// servers looked at a part of it alone.
func partLines(m *lsp.Manager) []string {
	var part []string
	for _, s := range m.Status() {
		if s.State == lsp.StateReady && !judgesAll(s) && !slices.Contains(part, one(s.Ecosystem)) {
			part = append(part, one(s.Ecosystem))
		}
	}
	if len(part) == 0 {
		return nil
	}
	return []string{"note: for " + strings.Join(part, ", ") + " only the files that changed or that a call named were looked at: a file that uses what changed may have errors, so ask about it by name"}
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
		if r.UnsettledOmitted > 0 {
			names = append(names, fmt.Sprintf("and %d more not listed", r.UnsettledOmitted))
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
