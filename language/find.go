package language

// A model knows a name before it knows a position, so the tools that ask about a
// symbol take its name alone and find the position here: in the file it gave, or
// in the whole workspace through the servers' own symbols.

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/ChristopherDavenport/agentecosystem/lsp"
)

// where is the symbol a call asks about: its name, and what else the call knows.
type where struct {
	Symbol     string
	File       string // a file, or a directory, which names a project alone
	Line       int
	Column     int
	Occurrence int
}

const (
	// maxNamed is the most symbols of one name that are listed.
	maxNamed = 30
	// maxTries is how many places of a name in a file are asked about, since one
	// may be in a comment.
	maxTries = 5
	// maxSourceBytes is the most of a file read to find a name or show a line.
	maxSourceBytes = 4 << 20
)

// find is the positions w may mean, to ask about in turn, or else the lines that
// answer in their place: that nothing has the name, or the list of what does.
func (t *toolkit) find(ctx context.Context, m *lsp.Manager, w where) ([]lsp.Position, []string, error) {
	switch {
	case w.Line < 0 || w.Column < 0 || w.Occurrence < 0:
		return nil, nil, errors.New("line, column and occurrence are 1-based, not negative")
	case w.Symbol == "" && (w.File == "" || w.Line == 0 || w.Column == 0):
		return nil, nil, errors.New("give symbol, the name to look up (or file, line and column)")
	case w.Line > 0 && w.File == "":
		return nil, nil, errors.New("line needs file; or give symbol alone")
	case w.Column > 0 && w.Line == 0:
		return nil, nil, errors.New("column needs line")
	case w.Column > 0 && w.Symbol != "":
		return nil, nil, errors.New("give either column or symbol, one of the two")
	}
	rel, dir := "", true
	if w.File != "" {
		var err error
		if rel, err = t.rel(w.File); err != nil {
			return nil, nil, err
		}
		dir = t.isDir(rel)
	}
	if w.Column > 0 {
		return []lsp.Position{{File: rel, Line: w.Line, Column: w.Column}}, nil, nil
	}
	name := nameParts(w.Symbol)
	if len(name) == 0 {
		return nil, nil, fmt.Errorf("symbol %q is no name", w.Symbol)
	}
	if !dir {
		if pos, lines, err := t.findInFile(ctx, m, rel, name, w); err != nil || len(pos)+len(lines) > 0 {
			return pos, lines, err
		}
	}
	return t.findInWorkspace(ctx, m, rel, dir, name, w.Symbol)
}

// findInFile looks for the name in one file: on the line given, as the file
// declares it, or as it is used there.
func (t *toolkit) findInFile(ctx context.Context, m *lsp.Manager, rel string, name []string, w where) ([]lsp.Position, []string, error) {
	last := name[len(name)-1]
	text := t.source(rel)
	if w.Line > 0 {
		for _, s := range []string{w.Symbol, last} {
			if w.Line > len(text) || strings.Contains(text[w.Line-1], s) {
				return []lsp.Position{{File: rel, Line: w.Line, Symbol: s, Occurrence: w.Occurrence}}, nil, nil
			}
		}
		return nil, []string{fmt.Sprintf("%s:%d does not hold %s: %s", one(rel), w.Line, one(w.Symbol), one(clip(text[w.Line-1], maxShownLine))),
			"leave line out to find it in the file, and file too to find it in the workspace"}, nil
	}
	res, err := m.Symbols(ctx, rel)
	if err != nil {
		return nil, nil, err
	}
	if !res.Answered {
		lines, _ := header(res.Meta)
		return nil, lines, nil
	}
	if found := named(res.Symbols, name); len(found) == 1 {
		return []lsp.Position{t.at(found[0], last)}, nil, nil
	} else if len(found) > 1 {
		return nil, t.severalLines(found, w.Symbol), nil
	}
	word := regexp.MustCompile(`(^|[^\pL\pN_])` + regexp.QuoteMeta(last) + `($|[^\pL\pN_])`)
	var pos []lsp.Position
	for i, l := range text {
		if !comment(l) && word.MatchString(l) {
			// The occurrence that stands as a word, not one inside a longer name.
			at := word.FindStringSubmatchIndex(l)[3]
			pos = append(pos, lsp.Position{File: rel, Line: i + 1, Column: len([]rune(l[:at])) + 1})
			if len(pos) == maxTries {
				break
			}
		}
	}
	return pos, nil, nil
}

// findInWorkspace looks for the name among the symbols of the workspace.
func (t *toolkit) findInWorkspace(ctx context.Context, m *lsp.Manager, rel string, dir bool, name []string, asked string) ([]lsp.Position, []string, error) {
	var lines []string
	if dir {
		var err error
		if lines, err = t.startAll(ctx, m, t.targets(ctx, m, rel, true)); err != nil {
			return nil, nil, err
		}
	}
	res, err := search(ctx, m, strings.Join(name, "."), name)
	if err != nil {
		return nil, nil, err
	}
	h, ok := header(res.Meta)
	if !ok {
		return nil, append(lines, h...), nil
	}
	if dir {
		res.Symbols = under(res.Symbols, rel)
	}
	found := named(res.Symbols, name)
	switch len(found) {
	case 0:
		lines = append(lines, fmt.Sprintf("no symbol named %s in the running language servers' projects", one(asked)))
		if near := res.Symbols[:min(len(res.Symbols), 5)]; len(near) > 0 {
			lines = append(lines, "names like it:")
			lines = append(lines, t.symbolLines(near)...)
		}
		return nil, append(lines, notRunning(m)...), nil
	case 1:
		if found[0].Outside {
			lines = append(lines, t.symbolLines(found)...)
			return nil, append(lines, "it is declared outside the workspace: to ask about it, give file too, a file here that uses it"), nil
		}
		return []lsp.Position{t.at(found[0], name[len(name)-1])}, nil, nil
	}
	return nil, append(lines, t.severalLines(found, asked)...), nil
}

// search asks the servers for query, whose names are name, and for the last of them
// alone when none is found so: gopls alone looks for a Type.Method as it stands.
func search(ctx context.Context, m *lsp.Manager, query string, name []string) (lsp.SymbolsResult, error) {
	res, err := m.WorkspaceSymbols(ctx, query)
	if err != nil || !res.Answered || len(name) < 2 || len(named(res.Symbols, name)) > 0 {
		return res, err
	}
	last, err := m.WorkspaceSymbols(ctx, name[len(name)-1])
	if err == nil && last.Answered && (len(res.Symbols) == 0 || len(named(last.Symbols, name)) > 0) {
		return last, nil
	}
	return res, nil // what the first asking found stands, though the second failed
}

// under are the symbols of the directory rel, and those outside the workspace.
func under(all []lsp.Symbol, rel string) []lsp.Symbol {
	if rel == "" || rel == "." {
		return all
	}
	return slices.DeleteFunc(all, func(s lsp.Symbol) bool { return !s.Outside && !strings.HasPrefix(s.File, rel+"/") })
}

func (t *toolkit) isDir(rel string) bool {
	fi, err := t.files.Stat(rel)
	return err == nil && fi.IsDir()
}

// at is the position of the name of s.
func (t *toolkit) at(s lsp.Symbol, last string) lsp.Position {
	if text := t.source(s.File); s.Line >= 1 && s.Line <= len(text) && !s.Outside {
		// A server may give where the declaration starts, before its name.
		if r := []rune(text[s.Line-1]); s.Column < 1 || s.Column > len(r) || !strings.HasPrefix(string(r[s.Column-1:]), last) {
			if strings.Contains(text[s.Line-1], last) {
				return lsp.Position{File: s.File, Line: s.Line, Symbol: last}
			}
		}
	}
	return lsp.Position{File: s.File, Line: s.Line, Column: max(s.Column, 1)}
}

// severalLines lists the symbols that have one name.
func (t *toolkit) severalLines(found []lsp.Symbol, asked string) []string {
	lines := []string{fmt.Sprintf("%d symbols are named %s; ask again with one of them as Type.Method or pkg.Name, or with its file:", len(found), one(asked))}
	if n := len(found) - maxNamed; n > 0 {
		lines = append(lines, fmt.Sprintf("truncated: %d more", n))
		found = found[:maxNamed]
	}
	return append(lines, t.symbolLines(found)...)
}

// symbolLines are the symbols a line each, with the source line of each that is
// in the workspace.
func (t *toolkit) symbolLines(symbols []lsp.Symbol) []string {
	text := map[string][]string{}
	var out []string
	for _, s := range symbols {
		l := symbolLine(s)
		if !s.Outside {
			if _, ok := text[s.File]; !ok {
				text[s.File] = t.source(s.File)
			}
			if src := text[s.File]; s.Line >= 1 && s.Line <= len(src) {
				l += ": " + one(clip(src[s.Line-1], maxShownLine))
			}
		}
		out = append(out, l)
	}
	return out
}

// startAll starts the servers that are off, as a query of a file in each would,
// waits for one that another call is starting, and gives the lines that say what was not started and why.
func (t *toolkit) startAll(ctx context.Context, m *lsp.Manager, targets []lsp.PairStatus) ([]string, error) {
	var out []string
	for _, s := range targets {
		if s.State != lsp.StateOff && s.State != lsp.StateStarting {
			continue
		}
		res, err := m.Start(ctx, s.Ecosystem, s.Dir)
		switch {
		case err != nil:
			return nil, cleanErr(err)
		case res.Status.Starts > s.Starts:
			out = append(out, startedLine(res.Status))
		case res.Message != "":
			out = append(out, fmt.Sprintf("not started: %s %s: %s", one(s.Ecosystem), one(dirName(s.Dir)), words(res.Message)))
		}
	}
	return out, nil
}

// targets are the servers a call may start for the file or directory rel: the
// one that covers the file; those of the directory's project; and, for a call
// that names none and searches the workspace (bare), those at its root, or the
// only one there is.
func (t *toolkit) targets(ctx context.Context, m *lsp.Manager, rel string, bare bool) []lsp.PairStatus {
	if rel == "" || rel == "." {
		if !bare {
			return nil
		}
		all := slices.DeleteFunc(m.Status(), func(s lsp.PairStatus) bool { return !slices.Contains(t.p.o.Enabled, s.Ecosystem) })
		if len(all) == 1 {
			return all
		}
		return slices.DeleteFunc(all, func(s lsp.PairStatus) bool { return s.Dir != "" })
	}
	if !t.isDir(rel) {
		t.locate(ctx, m, rel)
		if s, ok := m.PairFor(rel); ok {
			return []lsp.PairStatus{s}
		}
		return nil
	}
	for _, f := range t.filesIn(ctx, rel) {
		t.locate(ctx, m, f)
	}
	var out []lsp.PairStatus // the deepest at or above rel, one an ecosystem
	for _, s := range m.Status() {
		if !slices.Contains(t.p.o.Enabled, s.Ecosystem) || s.Dir != "" && s.Dir != rel && !strings.HasPrefix(rel, s.Dir+"/") {
			continue
		}
		if i := slices.IndexFunc(out, func(o lsp.PairStatus) bool { return o.Ecosystem == s.Ecosystem }); i < 0 {
			out = append(out, s)
		} else if len(s.Dir) > len(out[i].Dir) {
			out[i] = s
		}
	}
	return out
}

// maxLooked is the most directory entries read to find a file of a directory's
// project.
const maxLooked = 2000

// filesIn are the nearest files at or below the directory rel, one of each
// ecosystem, by which its project is located. A module below rel is another
// project, and is passed over.
func (t *toolkit) filesIn(ctx context.Context, rel string) []string {
	left := map[string][]string{} // by ecosystem, the extensions of the one glob it has: "**/*.{ts,tsx}"
	for _, eco := range t.p.o.Enabled {
		for _, g := range lsp.Shipped()[eco].Globs {
			left[eco] = strings.Split(strings.Trim(g[strings.LastIndex(g, ".")+1:], "{}"), ",")
		}
	}
	var out []string
	seen := 0
	for dirs := []string{rel}; len(dirs) > 0 && len(left) > 0 && seen < maxLooked && ctx.Err() == nil; dirs = dirs[1:] {
		entries, err := fs.ReadDir(t.ws.FS(), dirs[0])
		if err != nil || dirs[0] != rel && slices.ContainsFunc(entries, func(e fs.DirEntry) bool { return e.Name() == "go.mod" }) {
			continue
		}
		seen += len(entries)
		for _, e := range entries {
			name := path.Join(dirs[0], e.Name())
			switch {
			case e.IsDir() && !strings.HasPrefix(e.Name(), ".") && e.Name() != "node_modules" && e.Name() != "vendor":
				dirs = append(dirs, name)
			case e.Type().IsRegular():
				for eco, exts := range left {
					if slices.Contains(exts, strings.TrimPrefix(path.Ext(name), ".")) {
						out = append(out, name)
						delete(left, eco)
					}
				}
			}
		}
	}
	return out
}

// notRunning says which servers were not asked, for an answer that found nothing.
func notRunning(m *lsp.Manager) []string {
	var off []string
	for _, s := range m.Status() {
		if s.State != lsp.StateReady {
			off = append(off, one(s.Ecosystem)+" "+one(dirName(s.Dir)))
		}
	}
	if len(off) == 0 {
		return nil
	}
	more := ""
	if n := len(off) - maxPairsListed; n > 0 {
		off, more = off[:maxPairsListed], fmt.Sprintf(" and %d more", n)
	}
	return []string{"not asked, since they are not running: " + strings.Join(off, ", ") + more + "; give a file or directory in the project as file to ask one"}
}

// nameParts are the names in a symbol as a model writes it: Name, Type.Method,
// (*Type).Method, pkg.Name, a::b, and a call's or a method expression's marks.
func nameParts(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool { return strings.ContainsRune("./:#*&()[]<>, \t", r) })
}

// named are the symbols that name means: those whose own name is its last part,
// with the rest, in order, among the type, package and path that hold them. A
// symbol outside the workspace counts only when none in it does.
func named(all []lsp.Symbol, name []string) []lsp.Symbol {
	var in, out []lsp.Symbol
	seen := map[string]bool{}
	for _, s := range all {
		own := nameParts(s.Name)
		if len(own) == 0 || own[len(own)-1] != name[len(name)-1] {
			continue
		}
		rest := name[:len(name)-1]
		for _, p := range append(nameParts(s.Container), own[:len(own)-1]...) {
			if len(rest) > 0 && rest[0] == p {
				rest = rest[1:]
			}
		}
		at := fmt.Sprintf("%s:%d", s.File, s.Line)
		if len(rest) > 0 || seen[at] {
			continue
		}
		seen[at] = true
		if s.Outside {
			out = append(out, s)
		} else {
			in = append(in, s)
		}
	}
	if len(in) > 0 {
		return in
	}
	return out
}

// source is the lines of a file of the workspace, none when it cannot be read.
func (t *toolkit) source(rel string) []string {
	b, err := t.files.ReadFile(rel, maxSourceBytes)
	if err != nil {
		return nil
	}
	return strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
}

// comment says a line of source is a comment, as far as its first characters say.
func comment(l string) bool {
	l = strings.TrimSpace(l)
	return strings.HasPrefix(l, "//") || strings.HasPrefix(l, "#") || strings.HasPrefix(l, "*") || strings.HasPrefix(l, "/*")
}

const (
	// maxShownLine is the most bytes of one source line shown.
	maxShownLine = 200
	// maxDeclaration and maxDoc are the most lines of a declaration and of the
	// comment above it that definition shows.
	maxDeclaration = 80
	maxDoc         = 20
)

// indent is how many characters of white space a line starts with.
func indent(l string) int { return len(l) - len(strings.TrimLeft(l, " \t")) }

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "") + "..."
}

// declaration is the source at line and what belongs to it, numbered as read
// numbers lines: the comment above it, and the lines below that are indented
// deeper, with the one that closes them. No server says where a declaration
// ends in the answer to definition, and indentation does in every language here.
func (t *toolkit) declaration(rel string, line int) []string {
	src := t.source(rel)
	if line < 1 || line > len(src) {
		return nil
	}
	first, last := line, line
	for first > 1 && line-first < maxDoc && comment(src[first-2]) {
		first--
	}
	base := indent(src[line-1])
	for i := line; i < len(src); i++ {
		l := src[i]
		if strings.TrimSpace(l) == "" {
			continue
		}
		if indent(l) <= base {
			if strings.ContainsAny(strings.TrimSpace(l)[:1], "})]") {
				last = i + 1
				if strings.ContainsAny(l[len(l)-1:], "{([") { // it opens the body
					continue
				}
			}
			break
		}
		last = i + 1
	}
	cut := last - line + 1 - maxDeclaration
	if cut > 0 {
		last -= cut
	}
	if first == last {
		return nil // the location's own line shows it
	}
	// A line that opens a body whose close was not met was read wrong, as a text
	// at the margin inside it is.
	open := cut <= 0 && strings.ContainsAny(src[line-1][max(len(src[line-1])-1, 0):], "{([") && !strings.ContainsAny(strings.TrimSpace(src[last-1])[:1], "})]")
	var out []string
	for i := first; i <= last; i++ {
		out = append(out, fmt.Sprintf("%6d\t%s", i, serverText(clip(src[i-1], maxLine))))
	}
	if cut > 0 {
		out = append(out, fmt.Sprintf("... (%d more lines of it: read %s from offset=%d)", cut, one(rel), last+1))
	} else if open {
		out = append(out, fmt.Sprintf("... (it may go on: read %s from offset=%d)", one(rel), last+1))
	}
	return out
}

// maxLine is the most bytes of a line of a declaration shown.
const maxLine = 1000

// holders says, for each location, the function, method or type it lies in, ""
// for none: the last declaration of its file that starts at or above it, when the
// line is that declaration's or indented deeper.
func (t *toolkit) holders(ctx context.Context, m *lsp.Manager, locs []lsp.Location) []string {
	out := make([]string, len(locs))
	files := map[string][]lsp.Symbol{}
	text := map[string][]string{}
	margin := func(src []string, line int) int {
		if line < 1 || line > len(src) {
			return 0
		}
		return indent(src[line-1])
	}
	for i, l := range locs {
		if l.Outside {
			continue
		}
		symbols, ok := files[l.File]
		if !ok {
			if len(files) >= maxHolderFiles {
				continue
			}
			if res, err := m.Symbols(ctx, l.File); err == nil && res.Answered {
				symbols = declarations(res.Symbols)
			}
			files[l.File], text[l.File] = symbols, t.source(l.File)
		}
		for _, s := range symbols {
			if s.Line > l.Line {
				break
			}
			if src := text[l.File]; s.Line < l.Line && margin(src, l.Line) <= margin(src, s.Line) {
				out[i] = "" // past its end
				continue
			}
			out[i] = s.Name
			if s.Container != "" {
				out[i] = s.Container + "." + s.Name
			}
		}
	}
	return out
}

// maxHolderFiles is the most files whose symbols are asked for one answer; the
// locations in the rest are given with no holder.
const maxHolderFiles = 10

// declarations are the symbols that hold code, by their line: those of the file
// itself, and the methods of its types.
func declarations(all []lsp.Symbol) []lsp.Symbol {
	kind := map[string]string{} // by the name a container is given: its own, after its holders'
	for _, s := range all {
		kind[strings.TrimPrefix(s.Container+"."+s.Name, ".")] = s.Kind
	}
	out := slices.DeleteFunc(slices.Clone(all), func(s lsp.Symbol) bool {
		if s.Container == "" {
			return false
		}
		if s.Kind != "function" && s.Kind != "method" && s.Kind != "constructor" {
			return true
		}
		return kind[s.Container] == "function" || kind[s.Container] == "method"
	})
	slices.SortStableFunc(out, func(a, b lsp.Symbol) int { return a.Line - b.Line })
	return out
}
