package tools

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/ChristopherDavenport/agenttool"
	workspace "github.com/ChristopherDavenport/agentworkspace"
)

const (
	defaultGlobResults = 1000
	defaultGrepResults = 200
	maxGrepFileBytes   = 2 << 20
	maxGrepLineBytes   = 500
)

// skipDirs are directories glob and grep do not descend into: version
// control metadata and the usual vendored or generated trees. There is
// no .gitignore reader; naming one of these as the search path, or
// reading it with ls, still works.
var skipDirs = map[string]bool{
	".git": true, ".hg": true, ".svn": true,
	"node_modules": true, "vendor": true,
	".venv": true, "venv": true, "__pycache__": true,
	".cache": true, ".idea": true, ".next": true,
}

// walk visits every file under base (a name relative to the root, "."
// for the root itself) in name order, skipping skipDirs below base. A
// symbolic link to a directory is not followed but where the workspace
// says a walk enters it (workspace.FollowsDir), which it says of no link
// met behind another, so a walk ends; its files are named by the link.
// A link whose target is missing or outside the workspace is skipped.
// If base names a file it is the only visit.
func (w *Files) walk(ctx context.Context, base string, visit func(rel string) (stop bool, err error)) error {
	info, err := w.stat(base)
	if err != nil {
		return wrap(base, err)
	}
	if !info.IsDir() {
		if !info.Mode().IsRegular() {
			return nil // a FIFO or a device is not searched; opening one can block
		}
		_, err := visit(base)
		return err
	}
	var rec func(dir string) (bool, error)
	rec = func(dir string) (bool, error) {
		if err := ctx.Err(); err != nil {
			return true, err
		}
		entries, err := w.readDir(dir)
		if err != nil {
			return false, nil // an unreadable directory is skipped
		}
		slices.SortFunc(entries, func(a, b fs.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
		for _, e := range entries {
			rel := path.Join(filepath.ToSlash(dir), e.Name())
			if dir == "." {
				rel = e.Name()
			}
			typ := e.Type()
			if typ&fs.ModeSymlink != 0 {
				fi, err := w.stat(rel)
				switch {
				case err == nil && fi.Mode().IsRegular():
					typ = 0
				case err == nil && fi.IsDir() && workspace.FollowsDir(w.fsys(), rel):
					typ = fs.ModeDir
				default:
					continue // a link to another directory, a FIFO or a device
				}
			}
			switch {
			case typ.IsDir():
				if skipDirs[e.Name()] {
					continue
				}
				if stop, err := rec(rel); stop || err != nil {
					return stop, err
				}
			case typ.IsRegular():
				if err := ctx.Err(); err != nil {
					return true, err
				}
				if stop, err := visit(rel); stop || err != nil {
					return stop, err
				}
			}
		}
		return false, nil
	}
	_, err = rec(filepath.ToSlash(base))
	return err
}

// relBase resolves the optional path argument of a search to a name
// relative to the root.
func (w *Files) relBase(p string) (string, error) {
	if p == "" || p == "." {
		return ".", nil
	}
	return w.Rel(p)
}

// ---- glob

// GlobArgs are the arguments of the glob tool.
type GlobArgs struct {
	Pattern    string `json:"pattern" desc:"Glob pattern, e.g. **/*.go or cmd/*/main.go. ** matches any number of directories; * and ? stay within one path segment; {a,b} alternates"`
	Path       string `json:"path,omitempty" desc:"Directory to search, relative to the workspace root or absolute inside it or a read root (default the root); the pattern is relative to it"`
	MaxResults int    `json:"max_results,omitempty" desc:"Maximum paths to return (default 1000)"`
	// Stamp is the stamp of the facts the policy decided this call on
	// (the harness sets it); the tool runs only if they still hold.
	Stamp string `json:"stamp,omitempty" desc:"Set by the harness; leave it out"`
}

// Glob returns a tool that lists files whose path matches a
// doublestar-style pattern, sorted. It skips .git and common vendored
// directories.
func Glob(ws *Files) agenttool.Tool {
	return exactArgs[GlobArgs](globTool(ws, agenttool.WithFacts(pathFacts(ws, "glob", "path", "."))))
}

func globTool(ws *Files, claim agenttool.Option) agenttool.Tool {
	desc := "Find files by glob pattern, e.g. **/*.go. Paths are relative to the search directory and sorted. Skips .git, node_modules, vendor and similar directories."
	if hasReadRoots(ws) {
		desc += " A path under one of the workspace's read roots is searched too, and its paths are given absolute."
	}
	desc += " Use this, not find in bash."
	return agenttool.New("glob", desc,
		func(ctx context.Context, in GlobArgs) (string, error) {
			if err := ws.checkTouched("glob", ".", in.Path, in.Stamp); err != nil {
				return "", err
			}
			if in.Pattern == "" {
				return "", errors.New("pattern is required")
			}
			pats, err := expandBraces(in.Pattern)
			if err != nil {
				return "", err
			}
			for _, p := range pats {
				if _, err := path.Match(strings.ReplaceAll(p, "**", "*"), ""); err != nil {
					return "", fmt.Errorf("bad pattern %q: %w", in.Pattern, err)
				}
			}
			ws, err := ws.forRead(in.Path)
			if err != nil {
				return "", err
			}
			base, err := ws.relBase(in.Path)
			if err != nil {
				return "", err
			}
			limit := in.MaxResults
			if limit <= 0 {
				limit = defaultGlobResults
			}
			var hits []string
			truncated := false
			err = ws.walk(ctx, base, func(rel string) (bool, error) {
				sub := rel
				if base != "." {
					sub, _ = filepath.Rel(base, filepath.FromSlash(rel))
					sub = filepath.ToSlash(sub)
				}
				for _, p := range pats {
					if matchGlob(p, sub) {
						if len(hits) >= limit {
							truncated = true
							return true, nil
						}
						hits = append(hits, ws.shown(rel))
						break
					}
				}
				return false, nil
			})
			if err != nil {
				return "", err
			}
			sort.Strings(hits)
			if len(hits) == 0 {
				return "(no files match)", nil
			}
			out := strings.Join(hits, "\n")
			if truncated {
				out += fmt.Sprintf("\n... (stopped at %d results; narrow the pattern or path)", limit)
			}
			return out, nil
		}, claim)
}

// matchGlob matches a slash-separated name against a pattern whose
// segments are path.Match patterns, with a segment of ** standing for
// any number of segments, none included. Each (pattern, name) position
// is tried once, so a pattern with many ** against a deep path costs
// their product, not their power.
func matchGlob(pattern, name string) bool {
	pat, segs := strings.Split(pattern, "/"), strings.Split(name, "/")
	failed := make(map[[2]int]bool)
	var match func(p, n int) bool
	match = func(p, n int) bool {
		for p < len(pat) {
			if pat[p] == "**" {
				for p+1 < len(pat) && pat[p+1] == "**" {
					p++
				}
				if p+1 == len(pat) {
					return true
				}
				for i := n; i <= len(segs); i++ {
					key := [2]int{p + 1, i}
					if failed[key] {
						continue
					}
					if match(p+1, i) {
						return true
					}
					failed[key] = true
				}
				return false
			}
			if n >= len(segs) {
				return false
			}
			if ok, err := path.Match(pat[p], segs[n]); err != nil || !ok {
				return false
			}
			p, n = p+1, n+1
		}
		return n == len(segs)
	}
	return match(0, 0)
}

// expandBraces expands {a,b} alternations, which path.Match lacks.
func expandBraces(p string) ([]string, error) {
	open := strings.IndexByte(p, '{')
	if open < 0 {
		return []string{p}, nil
	}
	depth, closeAt := 0, -1
	var cuts []int
	for i := open; i < len(p) && closeAt < 0; i++ {
		switch p[i] {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				closeAt = i
			}
		case ',':
			if depth == 1 {
				cuts = append(cuts, i)
			}
		}
	}
	if closeAt < 0 {
		return nil, fmt.Errorf("bad pattern %q: unclosed {", p)
	}
	var out []string
	start := open + 1
	for _, end := range append(cuts, closeAt) {
		rest, err := expandBraces(p[:open] + p[start:end] + p[closeAt+1:])
		if err != nil {
			return nil, err
		}
		out = append(out, rest...)
		start = end + 1
	}
	return out, nil
}

// ---- grep

// The most context lines grep shows on either side of a match, and the
// most bytes of output one call returns.
const (
	maxGrepContext     = 50
	maxGrepOutputBytes = 100 << 10
)

// GrepArgs are the arguments of the grep tool.
type GrepArgs struct {
	Pattern    string   `json:"pattern" desc:"Regular expression, Go RE2 syntax: alternation is a|b (\\| is a literal bar)"`
	Path       string   `json:"path,omitempty" desc:"File or directory to search, relative to the workspace root or absolute inside it or a read root (default the root)"`
	Paths      []string `json:"paths,omitempty" desc:"More files or directories to search, as path; searched after path, in order"`
	Include    string   `json:"include,omitempty" desc:"Only search files whose path matches this glob, e.g. *.go, *.{go,md} or internal/**/*.go; a pattern with no / matches the file name"`
	Exclude    string   `json:"exclude,omitempty" desc:"Skip files whose path matches this glob, as include, e.g. *_test.go"`
	IgnoreCase bool     `json:"ignore_case,omitempty" desc:"Match case-insensitively"`
	Context    int      `json:"context,omitempty" desc:"Lines to show before and after each match, as grep -C (at most 50); context lines are path-N-text, groups apart are split by --"`
	Before     int      `json:"before,omitempty" desc:"Lines to show before each match, as grep -B; overrides context"`
	After      int      `json:"after,omitempty" desc:"Lines to show after each match, as grep -A; overrides context"`
	OutputMode string   `json:"output_mode,omitempty" desc:"content (default): path:line:text per match; files: the paths that match; count: path:count per file"`
	MaxResults int      `json:"max_results,omitempty" desc:"Maximum matching lines (files, in files or count mode) to return (default 200); use it rather than | head"`
	// Stamp is the stamp of the facts the policy decided this call on
	// (the harness sets it); the tool runs only if they still hold.
	Stamp string `json:"stamp,omitempty" desc:"Set by the harness; leave it out"`
}

// Grep returns a tool that searches files for a regular expression and
// returns path:line:text for each matching line, with context lines
// around them when asked, or the files that match, or a count a file.
// It searches path and each of paths, and its facts claim names each.
func Grep(ws *Files) agenttool.Tool {
	return exactArgs[GrepArgs](grepTool(ws, agenttool.WithFacts(grepFacts(ws))))
}

// grepFacts is grep's facts claim: pathsFacts, and, since grep prints what it
// searches, the read of each path it is pointed at, marked implied, so a deny
// or ask rule for read reaches it and no allow of read is needed. An include
// that is one name is also a read of that name under each path. A search from
// above a file does not name it, and the root is not claimed.
func grepFacts(f *Files) func(context.Context, json.RawMessage) (agenttool.Facts, error) {
	paths := pathsFacts(f, "grep", ".")
	v := f.view()
	return func(ctx context.Context, args json.RawMessage) (agenttool.Facts, error) {
		if err := exactKeys(args, "include"); err != nil {
			return agenttool.Facts{}, err
		}
		facts, err := paths(ctx, args)
		if err != nil {
			return agenttool.Facts{}, err
		}
		var in GrepArgs
		if err := json.Unmarshal(args, &in); err != nil {
			return agenttool.Facts{}, err
		}
		var named []agenttool.FactCall
		if in.Include != "" && !strings.ContainsAny(in.Include, `*?[{\`) {
			bases := searchPaths(in.Path, in.Paths)
			// One with a / is matched from the root (includeMatch).
			if len(bases) == 0 || strings.Contains(in.Include, "/") {
				bases = []string{"."}
			}
			for _, base := range bases {
				calls, err := pathsCalls(v, ".", []string{path.Join(base, in.Include)}, true)
				if err != nil {
					return agenttool.Facts{}, err
				}
				named = append(named, calls...)
			}
		}
		for _, c := range append(slices.Clone(facts.Calls), named...) {
			var p struct{ Path string }
			// A call that names a tool is a question already (LinksUnknown).
			if c.Tool != "" || json.Unmarshal(c.Args, &p) != nil || p.Path == "." {
				continue
			}
			c.Tool, c.Implied = "read", true
			facts.Calls = append(facts.Calls, c)
		}
		return facts, nil
	}
}

// literalBar is grep's note for a search that found nothing with \| in
// its pattern: the habit of grep's basic syntax, a literal bar in RE2.
const literalBar = `(no matches; in Go RE2 \| matches a literal bar: write a|b for alternation)`

func grepTool(ws *Files, claim agenttool.Option) agenttool.Tool {
	desc := "Search file contents for a regular expression. Returns path:line:text, sorted by path, with context lines around each match when asked, or the matching files, or a count a file. Skips binary files, .git, node_modules, vendor and similar directories."
	if hasReadRoots(ws) {
		desc += " An absolute path under one of the workspace's read roots is searched too."
	}
	desc += " Use this, not grep or rg in bash; search several paths in one call with paths."
	return agenttool.New("grep", desc,
		func(ctx context.Context, in GrepArgs) (string, error) {
			targets := searchPaths(in.Path, in.Paths)
			if err := ws.checkTouchedPaths("grep", ".", targets, in.Stamp); err != nil {
				return "", err
			}
			if in.Pattern == "" {
				return "", errors.New("pattern is required")
			}
			expr := in.Pattern
			if in.IgnoreCase {
				expr = "(?i)" + expr
			}
			re, err := regexp.Compile(expr)
			if err != nil {
				return "", fmt.Errorf("bad pattern: %w", err)
			}
			mode := in.OutputMode
			switch mode {
			case "":
				mode = "content"
			case "content", "files", "count":
			default:
				return "", fmt.Errorf("output_mode %q: want content, files or count", in.OutputMode)
			}
			before, after := in.Context, in.Context
			if in.Before != 0 {
				before = in.Before
			}
			if in.After != 0 {
				after = in.After
			}
			if before < 0 || after < 0 {
				return "", errors.New("context, before and after must not be negative")
			}
			if mode != "content" && before+after > 0 {
				return "", fmt.Errorf("context, before and after show lines around a match; output_mode %s shows none", mode)
			}
			before, after = min(before, maxGrepContext), min(after, maxGrepContext)
			var includes, excludes []string
			if in.Include != "" {
				if includes, err = expandBraces(in.Include); err != nil {
					return "", err
				}
			}
			if in.Exclude != "" {
				if excludes, err = expandBraces(in.Exclude); err != nil {
					return "", err
				}
			}
			type searched struct {
				files *Files
				base  string
			}
			bases := []searched{{ws, "."}}
			if len(targets) > 0 {
				bases = nil
			}
			for _, t := range targets {
				r, err := ws.forRead(t)
				if err != nil {
					return "", err
				}
				base, err := r.relBase(t)
				if err != nil {
					return "", err
				}
				bases = append(bases, searched{r, base})
			}
			limit := in.MaxResults
			if limit <= 0 {
				limit = defaultGrepResults
			}
			var b strings.Builder
			n, truncated, full := 0, false, false
			seen := map[string]bool{}
			lastFile, lastLine := "", 0
			for _, sb := range bases {
				ws := sb.files
				err = ws.walk(ctx, sb.base, func(name string) (bool, error) {
					rel := ws.shown(name)
					if seen[rel] || includes != nil && !includeMatch(includes, name) || excludes != nil && includeMatch(excludes, name) {
						return false, nil
					}
					seen[rel] = true
					count := 0
					stop := ws.grepFile(name, re, before, after, func(l grepLine) grepNext {
						if l.lead && n >= limit {
							return grepMore // before a match past the limit
						}
						if l.match && (mode == "content" && n >= limit || mode != "content" && count == 0 && n >= limit) {
							truncated = true
							return grepStop
						}
						if b.Len() >= maxGrepOutputBytes {
							full = true
							return grepStop
						}
						switch mode {
						case "files":
							b.WriteString(rel + "\n")
							n++
							return grepNextFile
						case "count":
							if count == 0 {
								n++
							}
							count++
							return grepMore
						}
						text := l.text
						if len(text) > maxGrepLineBytes {
							text = text[:maxGrepLineBytes] + "..."
						}
						if before+after > 0 && b.Len() > 0 && (rel != lastFile || l.n != lastLine+1) {
							b.WriteString("--\n")
						}
						lastFile, lastLine = rel, l.n
						if l.match {
							fmt.Fprintf(&b, "%s:%d:%s\n", rel, l.n, text)
							n++
						} else {
							fmt.Fprintf(&b, "%s-%d-%s\n", rel, l.n, text)
						}
						return grepMore
					})
					if count > 0 {
						fmt.Fprintf(&b, "%s:%d\n", rel, count)
					}
					return stop, nil
				})
				if err != nil {
					return "", err
				}
				if truncated || full {
					break
				}
			}
			if n == 0 {
				if strings.Contains(in.Pattern, `\|`) {
					return literalBar, nil
				}
				return "(no matches)", nil
			}
			out := strings.TrimSuffix(b.String(), "\n")
			unit := "matches"
			if mode != "content" {
				unit = "files"
			}
			switch {
			case truncated:
				out += fmt.Sprintf("\n... (stopped at %d %s; narrow the pattern or path, or raise max_results)", limit, unit)
			case full:
				out += fmt.Sprintf("\n... (stopped after %d KiB of output, %d %s; narrow the pattern or path, or ask for less context)", maxGrepOutputBytes>>10, n, unit)
			}
			return out, nil
		}, claim)
}

// searchPaths is the paths a search takes, path and then paths, with
// the empty ones dropped; none for a search of the default.
func searchPaths(path string, paths []string) []string {
	var out []string
	for _, p := range append([]string{path}, paths...) {
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func includeMatch(globs []string, rel string) bool {
	for _, g := range globs {
		if !strings.Contains(g, "/") {
			if ok, _ := path.Match(g, path.Base(rel)); ok {
				return true
			}
			continue
		}
		if matchGlob(g, rel) {
			return true
		}
	}
	return false
}

// grepLine is a line grepFile shows: its number, its text, and whether
// it matches, or is context before a match (lead) or after one.
type grepLine struct {
	n     int
	text  string
	match bool
	lead  bool
}

// grepNext is what grepFile does after a line it showed.
type grepNext int

const (
	grepMore     grepNext = iota // go on in this file
	grepNextFile                 // go on with the next file
	grepStop                     // the search is over
)

// grepFile shows each matching line, and up to before lines before and
// after lines after it as context, each once, to emit, and says whether
// the search is over.
func (w *Files) grepFile(rel string, re *regexp.Regexp, before, after int, emit func(grepLine) grepNext) (stop bool) {
	f, err := w.open(rel)
	if err != nil {
		return false
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() || fi.Size() > maxGrepFileBytes {
		return false
	}
	br := bufio.NewReaderSize(f, 64<<10)
	head, _ := br.Peek(8000)
	if bytes.IndexByte(head, 0) >= 0 {
		return false
	}
	var held []grepLine // the lines before a match, at most before of them
	left := 0           // context lines still to show after a match
	show := func(l grepLine) (bool, bool) {
		switch emit(l) {
		case grepNextFile:
			return true, false
		case grepStop:
			return true, true
		}
		return false, false
	}
	for line := 1; ; line++ {
		text, err := br.ReadString('\n')
		if text != "" {
			l := grepLine{n: line, text: strings.TrimRight(text, "\r\n")}
			switch {
			case re.MatchString(l.text):
				l.match = true
				for _, h := range held {
					h.lead = true
					if done, over := show(h); done {
						return over
					}
				}
				held = held[:0]
				if done, over := show(l); done {
					return over
				}
				left = after
			case left > 0:
				left--
				if done, over := show(l); done {
					return over
				}
			case before > 0:
				if len(held) == before {
					held = append(held[:0], held[1:]...)
				}
				held = append(held, l)
			}
		}
		if err != nil {
			return false
		}
	}
}

// ---- ls

// LSArgs are the arguments of the ls tool.
type LSArgs struct {
	Path    string   `json:"path,omitempty" desc:"Directory to list, relative to the workspace root or absolute inside it or a read root (default the root)"`
	Paths   []string `json:"paths,omitempty" desc:"More directories to list, as path; each listed under its own heading, after path, in order"`
	Pattern string   `json:"pattern,omitempty" desc:"Only names matching this glob, e.g. *.go (* and ? within the name)"`
	// Stamp is the stamp of the facts the policy decided this call on
	// (the harness sets it); the tool runs only if they still hold.
	Stamp string `json:"stamp,omitempty" desc:"Set by the harness; leave it out"`
}

// LS returns a tool that lists directories: names sorted, directories
// with a trailing slash, files with their size. It lists path and each
// of paths, and its facts claim names each.
func LS(ws *Files) agenttool.Tool {
	return exactArgs[LSArgs](lsTool(ws, agenttool.WithFacts(pathsFacts(ws, "ls", "."))))
}

func lsTool(ws *Files, claim agenttool.Option) agenttool.Tool {
	desc := "List the entries of a directory, sorted: directories end in /, files show their size in bytes. List several directories in one call with paths, each under its own heading; pattern keeps the names that match a glob."
	if hasReadRoots(ws) {
		desc += " An absolute path under one of the workspace's read roots can be listed too."
	}
	desc += " Use this, not ls in bash."
	return agenttool.New("ls", desc,
		func(_ context.Context, in LSArgs) (string, error) {
			targets := searchPaths(in.Path, in.Paths)
			if err := ws.checkTouchedPaths("ls", ".", targets, in.Stamp); err != nil {
				return "", err
			}
			if _, err := path.Match(in.Pattern, ""); err != nil {
				return "", fmt.Errorf("pattern %q: %w", in.Pattern, err)
			}
			if len(targets) <= 1 {
				p := ""
				if len(targets) == 1 {
					p = targets[0]
				}
				_, out, err := listDir(ws, p, in.Pattern)
				return out, err
			}
			var b strings.Builder
			for i, p := range targets {
				if i > 0 {
					b.WriteString("\n\n")
				}
				rel, out, err := listDir(ws, p, in.Pattern)
				if err != nil {
					return "", err
				}
				fmt.Fprintf(&b, "%s:\n%s", strings.TrimSuffix(rel, "/")+"/", out)
			}
			return b.String(), nil
		}, claim)
}

// listDir is ls's listing of the directory p, with only the names that
// match pattern when it is not "", and p relative to the workspace.
func listDir(ws *Files, p, pattern string) (string, string, error) {
	ws, err := ws.forRead(p)
	if err != nil {
		return "", "", err
	}
	rel, err := ws.relBase(p)
	if err != nil {
		return "", "", err
	}
	info, err := ws.stat(rel)
	if err != nil {
		return "", "", wrap(p, err)
	}
	if !info.IsDir() {
		return "", "", fmt.Errorf("%s is not a directory", rel)
	}
	entries, err := ws.readDir(rel)
	if err != nil {
		return "", "", wrap(p, err)
	}
	slices.SortFunc(entries, func(a, b fs.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	var b strings.Builder
	for _, e := range entries {
		name := e.Name()
		if pattern != "" {
			if ok, _ := path.Match(pattern, name); !ok {
				continue
			}
		}
		switch {
		case e.IsDir():
			b.WriteString(name + "/\n")
		case e.Type()&fs.ModeSymlink != 0:
			fi, err := ws.stat(path.Join(filepath.ToSlash(rel), name))
			switch {
			case err != nil:
				b.WriteString(name + "@ (link outside the workspace or broken)\n")
			case fi.IsDir():
				b.WriteString(name + "@/\n")
			default:
				fmt.Fprintf(&b, "%s@  %d\n", name, fi.Size())
			}
		default:
			size := int64(0)
			if fi, err := e.Info(); err == nil {
				size = fi.Size()
			}
			fmt.Fprintf(&b, "%s  %d\n", name, size)
		}
	}
	switch {
	case b.Len() > 0:
		return ws.shown(rel), strings.TrimSuffix(b.String(), "\n"), nil
	case len(entries) == 0:
		return ws.shown(rel), "(empty)", nil
	default:
		return ws.shown(rel), fmt.Sprintf("(no entries match %s)", pattern), nil
	}
}
