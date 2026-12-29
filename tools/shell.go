package tools

import (
	"context"
	"crypto/hmac"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/ChristopherDavenport/agentpolicy"
	"github.com/ChristopherDavenport/agenttool"
	"mvdan.cc/sh/v3/syntax"
)

// sentinel prefixes a subject no rule names, so a call that carries it
// is decided by a bare rule, the fallback or the user, and never by an
// allow rule for a command. See BashSubjects.
const sentinel = "$(...) "

// BashSubjects returns the subjects splitter of the bash tool for the
// workspace f. What it decides is who may auto-run:
//
//   - A command line inside the safe subset (see Analyzer) is one
//     subject per stage, each its words joined by single spaces, so an
//     allow rule for a command can match its stage. A stage of a command
//     the check governs (git, ls, cat ...) whose arguments are not
//     acceptable also gets a sentinel subject, which no rule matches,
//     so `git log --output=x` is not covered by a rule for `git log`.
//     So does a git stage in a repository whose configuration names a
//     program, and the question says which.
//   - Any other command line is read with a parser of bash's grammar
//     (reading). Each simple command anywhere in it, in a list, a
//     subshell, a loop, a function or a substitution, is a subject, its
//     words without their quotes, so a deny or ask rule for rm reaches
//     `echo $(\rm x)`; one written otherwise is a subject as written too.
//     A sentinel subject comes last, so no allow rule for a command
//     ever covers the line. A redirect to a file is a write of the file
//     it opens, links followed (redirectCalls). The subjects are for the
//     question the user is asked and for deny and ask rules, and nothing
//     is allowed because of them.
//
// Of either line, what a command starts is a constraint, checked against
// deny and ask rules and needing no allow of its own, where it stands in
// the line: after env, sudo, xargs and the like (starters), find's -exec,
// eval, a shell's -c and in a here-string. So is a command named by its
// path, as its base name: a rule for rm reaches /bin/rm. So are the files a
// line of either reads, for the rules for read: what an input redirect opens,
// what source runs, and the files of the readers in fileCmds and of git
// wherever they stand (open, readCalls).
//
// They name what the line says, not what a program then does: a command
// named by an expansion ($X, {rm,x}), one in a script or a trap, one a
// program not known here starts, one in other letters where the file
// system takes them for the same (/bin/RM), and what a shell's -c writes
// are no subjects, nor is a command in a line made to be read otherwise
// by bash than by a parser of its grammar ($(( '$(rm x)' )), a=(b)#c; rm x):
// the box is the boundary, a deny rule is not. A redirect is not read from
// the directory of a cd that stands after it but runs before it (a loop's,
// a function's).
//
// A command that cannot be read as bash is an error, which blocks the
// call; a few rare lines that are bash are refused so, where the parser
// does not take them or reads them otherwise than bash (reading.read).
// So are arguments with a key that is command or the stamp field
// in another case (exactKeys), which the tool would read and the
// analysis would not. The analysis runs under the context the policy
// passes, the decision's, so the git-config check it runs through the
// workspace's Exec is cancelled with the decision.
func BashSubjects(f *Files, maxFile int64) agentpolicy.Subjects {
	an := &Analyzer{Files: f, MaxFile: maxFile}
	return func(ctx context.Context, args json.RawMessage) ([]agentpolicy.Subject, error) {
		calls, _, err := bashFacts(ctx, an, args, false)
		if err != nil {
			return nil, err
		}
		return subjectsOf(calls), nil
	}
}

// bashFacts is what a bash call would touch: the calls BashSubjects
// describes, and, with stamp, the arguments the call runs with if the
// policy lets it run (stampWith): an auto-allowed line's plan stamp
// (StampArgs), or, for a line outside the safe subset that writes
// through a redirect, the stamp of the line and of where its redirects
// lead (lineStamp). One analysis serves both, so the stamp binds the
// facts the policy decides on: a second look could find a path that
// became a link in between. The tool analyses the line exactly as
// given, which Check trims of spaces and tabs only; a line with other
// space at its ends (a newline) is outside the safe subset as given, so
// it is never plan-stamped, whatever its trimmed form is.
func bashFacts(ctx context.Context, an *Analyzer, args json.RawMessage, stamp bool) (calls []agenttool.FactCall, rewrite json.RawMessage, err error) {
	if err := exactKeys(args, "command", StampField); err != nil {
		return nil, nil, err
	}
	var in struct {
		Command string `json:"command"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return nil, nil, err
	}
	calls, c, writes, err := bashCalls(ctx, an, in.Command)
	if err != nil || !stamp {
		return calls, nil, err
	}
	if strings.Trim(in.Command, " \t") != strings.TrimSpace(in.Command) {
		c = &Check{}
	}
	line := ""
	if writes {
		line = lineStamp(in.Command, calls)
	}
	rewrite, err = stampWith(c, line, args)
	return calls, rewrite, err
}

// bashCalls is the claim's calls for the bash line command, trimmed, and
// the analysis they come from. A line in the safe subset is its stages
// (parsedCalls). Any other line is the commands anywhere in it (reading),
// what its redirects write (redirectCalls) and a subject no rule names.
// What the commands of either imply (imply) is marked so;
// writes says it has a redirect to a file, which makes its calls depend
// on where the links on the way lead.
func bashCalls(ctx context.Context, an *Analyzer, command string) (calls []agenttool.FactCall, c *Check, writes bool, err error) {
	cmd := strings.TrimSpace(command)
	if cmd == "" {
		return nil, nil, false, errors.New("command is empty")
	}
	c = an.Check(ctx, cmd)
	r := reading{cdpath: strings.Contains(command, "CDPATH")}
	if c.Parsed {
		var reads []agenttool.FactCall
		for _, st := range c.Stages {
			more, err := r.stage(an, st)
			if err != nil {
				return nil, nil, false, err
			}
			reads = append(reads, more...)
		}
		return slices.Concat(parsedCalls(c), r.impliedCalls(), reads), c, false, nil
	}
	if err := r.read(command); err != nil {
		return nil, nil, false, err
	}
	for _, p := range r.cmds {
		calls = append(calls, mkCall("", "command", p, p))
	}
	calls = append(calls, r.impliedCalls()...)
	reads, err := r.readCalls(an, an.Files.view().dir, r.opens, nil)
	if err != nil {
		return nil, nil, false, err
	}
	calls = append(calls, reads...)
	calls = append(calls, redirectCalls(an.Files.view(), r.cds, r.targets)...)
	calls = append(calls, mkCall("", "command", sentinel+cmd, cmd))
	return calls, c, len(r.targets) > 0, nil
}

func mkCall(tool, field, match, text string) agenttool.FactCall {
	a, _ := json.Marshal(map[string]string{field: match})
	return agenttool.FactCall{Args: a, Tool: tool, Text: text}
}

// redirectCalls is what the redirects of a line outside the safe subset
// write, each decided as the write tool's call on the file it opens, as
// a file tool's path is (pathCalls): the name, normalised against the
// workspace's root from the directory the line is in when it opens it,
// and what the links on its way lead to, read through the workspace, so
// `echo x > notes` is a write of .env when notes is a link to it.
//
// The line is read and not run, so where it is is not known for certain:
// a target is read from the root and from each directory a plain
// `cd DIR` before it leads to, and is a write of
// every name that gives. A cd in a pipe or a subshell may not hold, and
// one with anything to expand is not followed; reading the root too
// keeps the name the target had before any cd. A target bash expands
// ($, a glob, ~) or one outside the workspace is its text, as it was. A
// target whose links lead out of the workspace adds a write no rule
// names; one whose links the workspace cannot read adds a subject no
// rule names (LinksUnknown), so the call asks.
func redirectCalls(v view, cds []string, targets []target) []agenttool.FactCall {
	var calls []agenttool.FactCall
	seen := map[string]bool{}
	add := func(tool, p, text string) {
		c := mkCall(tool, "path", p, text)
		if k := tool + "\x00" + string(c.Args); !seen[k] {
			seen[k] = true
			calls = append(calls, c)
		}
	}
	for _, t := range targets {
		if strings.HasPrefix(t.text, "~") || strings.ContainsAny(t.text, "$`*?[\\") {
			add("write", t.text, t.text)
			continue
		}
		for _, cwd := range cdDirs(v.dir, cds[:t.cds]) {
			text := t.text
			if crel, ok := v.rel(cwd); ok && crel != "." && !filepath.IsAbs(t.text) {
				text += " (from " + crel + ")"
			}
			name := t.text
			if !filepath.IsAbs(name) {
				name = filepath.Join(cwd, name)
			}
			rel, ok := v.rel(name)
			if ok {
				add("write", rel, text)
			} else {
				add("write", t.text, text)
			}
			switch to, r := v.reach(cwd, t.text); {
			case r.in() && (!ok || to != rel):
				add("write", to, text+" -> "+to)
			case r == outside && ok:
				add("write", sentinel+t.text, text+"  [a link on its way leads out of the workspace]")
			case r == unknown:
				if !ok {
					rel = t.text
				}
				add(LinksUnknown, rel, text+"  [where its links lead cannot be read]")
			}
		}
	}
	return calls
}

// reach is where a redirect to p in the directory cwd, absolute in the
// workspace's namespace, opens its file: from where cwd really is, its
// links followed, then p's names one at a time, a ".." from where the
// name before it leads, as the kernel takes them.
func (v view) reach(cwd, p string) (string, reach) {
	if filepath.IsAbs(p) {
		for _, base := range []string{v.dir, v.real} {
			if base == "" {
				continue
			}
			if p == base || strings.HasPrefix(p, strings.TrimSuffix(base, string(filepath.Separator))+string(filepath.Separator)) {
				return v.resolve(strings.TrimPrefix(p, base))
			}
		}
		return "", outside
	}
	crel, ok := v.rel(cwd)
	if !ok {
		return "", outside
	}
	dir, r := v.resolve(crel)
	if !r.in() {
		return "", r
	}
	return v.resolve(filepath.ToSlash(dir) + "/" + filepath.ToSlash(p))
}

// cdDirs are the directories, absolute in the workspace's namespace, a
// line may be in after cds: root, and the one each leads to from the one
// before, as bash's cd takes it, with its ".." taken off the names
// before it. A "" is a move to a directory not known, after which a
// relative one is also taken from root.
func cdDirs(root string, cds []string) []string {
	dirs := []string{root}
	add := func(dir string) {
		if !slices.Contains(dirs, dir) {
			dirs = append(dirs, dir)
		}
	}
	cur, lost := root, false
	for _, dir := range cds {
		switch {
		case dir == "":
			lost = true
			continue
		case filepath.IsAbs(dir):
			cur = filepath.Clean(dir)
		default:
			cur = filepath.Join(cur, dir)
			if lost {
				add(filepath.Join(root, dir))
			}
		}
		add(cur)
	}
	return dirs
}

// parsedCalls is what a line in the safe subset would touch, from its
// analysis c: each stage as a command, what it reads (a read of the
// path and of where its links lead) and, for a governed stage whose
// arguments fail or a git whose configuration names a program, a
// subject no rule names. It is the claim's calls and what an
// auto-allowed line's stamp signs (stampOfCheck). Never nil: a line
// that analyses to nothing is no calls, which a policy refuses, and not
// the call itself, which a rule could allow.
func parsedCalls(c *Check) []agenttool.FactCall {
	mk := mkCall
	calls := []agenttool.FactCall{}
	for _, st := range c.Stages {
		calls = append(calls, mk("", "command", st.Match, st.Text))
		// What a stage reads is also a read of that path, so the
		// rules for secret-looking files and the user's own path
		// rules apply to cat, head, grep and git show as to read.
		for _, r := range st.Reads {
			calls = append(calls, mk("read", "path", r, st.Text+"  [reads "+r+"]"))
		}
		if st.Governed && !st.OK {
			calls = append(calls, mk("", "command", sentinel+st.Text, st.Text+"  ["+st.Why+"]"))
		}
	}
	return calls
}

// subjectsOf is calls as agentpolicy's subjects, nil for nil.
func subjectsOf(calls []agenttool.FactCall) []agentpolicy.Subject {
	if calls == nil {
		return nil
	}
	out := make([]agentpolicy.Subject, 0, len(calls))
	for _, c := range calls {
		out = append(out, agentpolicy.Subject{Args: c.Args, Tool: c.Tool, Text: c.Text, Constrain: c.Implied})
	}
	return out
}

// reading is what a line outside the safe subset holds, read with a
// parser of bash's grammar: the simple commands anywhere in it, each
// text once, what they imply (imply), the directories its plain cds name,
// the files its redirects write, in the line's order, and what it opens to
// read.
type reading struct {
	cmds    []string
	seen    map[string]bool
	implied []string
	told    map[string]bool
	cds     []string
	cdpath  bool // the line names CDPATH, so no cd says where it goes
	targets []target
	opens   []opened
	// looked and listed are the files looked up and the names told (readCalls).
	looked, listed map[string]bool
	// stageCds are the cds of the safe subset's stages so far, and lost
	// whether one of them was not followed (stage).
	stageCds []string
	lost     bool
	size     int // what the reading cost so far, see spend
}

// target is a redirect's target: its text, the quotes taken off when it
// is plain, and how many of the reading's cds come before it.
type target struct {
	text string
	cds  int
}

// spend counts n bytes against the most a reading may cost: commands
// nested in each other repeat their text at every level, and a redirect
// is looked up from every directory before it, so a short line can ask
// for a very long analysis.
func (r *reading) spend(n int) error {
	if r.size += n; r.size > 4<<20 {
		return errTooMuch
	}
	return nil
}

var errTooMuch = errors.New("the command holds too much to be checked, so it was not run; split it into several calls")

// place is what matters of where a node stands.
type place struct {
	subst  bool         // the command of a $( ) itself
	quoted bool         // in double quotes, or in a here-document that expands
	text   bool         // directly in what is quoted, where <( is text
	doc    *syntax.Word // the here-document of the redirect around it
}

// cr stands for a carriage return in what the parser reads: to bash that is
// a letter, and the parser takes it for a blank.
const cr = "\x01"

// read adds what src, bash source, holds. One that cannot be read, or that
// the parser is known to read otherwise than bash does, is an error that
// says so: what it runs could not be said.
func (r *reading) read(src string) error {
	if err := r.spend(len(src)); err != nil {
		return err
	}
	if strings.Contains(src, cr) {
		return unread("it holds a control character, \\x01; leave it out, or write it as $'\\x01'")
	}
	f, err := syntax.NewParser().Parse(strings.NewReader(strings.ReplaceAll(src, "\r", cr)), "")
	if err != nil {
		return fmt.Errorf("the command cannot be read as bash, so it was not run; at line:column %w%s", err, hint(src, err.Error()))
	}
	return r.walk(f, src, place{})
}

// unread is the error of a line that is not read, with what to write instead.
func unread(why string) error {
	return errors.New("the command cannot be read as bash, so it was not run: " + why)
}

// hereDoc is a here-document's opening: what quotes its word, and the word.
var hereDoc = regexp.MustCompile(`<<-?[ \t]*(['"\\]?)([A-Za-z_0-9]+)`)

// hint is what to write instead of src, which the parser refused saying says.
func hint(src, says string) string {
	var at int
	fmt.Sscanf(says, "%d:", &at) // the line
	for _, m := range hereDoc.FindAllStringSubmatchIndex(src, -1) {
		word, rest := src[m[4]:m[5]], src[m[1]:]
		if strings.Contains(rest, "\n"+word+")") {
			return "; put the ) on a line of its own after " + word
		}
		from := 1 + strings.Count(src[:m[0]], "\n")
		body, _, _ := strings.Cut(rest, "\n"+word+"\n")
		if m[2] == m[3] && at > from && at <= from+strings.Count(body, "\n") {
			return "; quote the closing word, <<'" + word + "', to pass the text as it is"
		}
	}
	parens, sum := strings.Contains(src, "(("), strings.Contains(says, "arithmetic")
	switch {
	case (strings.Contains(says, "floating point") || sum && !parens) && strings.Contains(src, "["):
		return `; quote an array's key, as in m["a.b"]`
	case strings.Contains(says, "closing quote") && strings.Contains(src, "`"):
		return "; a quote in backquotes must close in them, and they are plainer as $( )"
	case parens && (sum || strings.Contains(says, "((")):
		return "; where (( opens a subshell and not arithmetic, put a space after the first parenthesis, as in $( (a) | b )"
	}
	return ""
}

// walk adds what node, parsed from src and standing at in, holds.
func (r *reading) walk(node syntax.Node, src string, in place) (err error) {
	at := func(from, to syntax.Pos) string { return src[from.Offset():to.Offset()] }
	var around []place
	syntax.Walk(node, func(n syntax.Node) bool {
		if n == nil {
			in, around = around[len(around)-1], around[:len(around)-1]
			return true
		}
		if err != nil {
			return false
		}
		next := in
		next.text, next.subst = false, false
		switch n := n.(type) {
		case *syntax.Stmt:
			err = r.stmt(n, at, in.subst)
		case *syntax.TimeClause, *syntax.CoprocClause, *syntax.TestClause, *syntax.LetClause, *syntax.ArithmCmd:
			err = r.add(strings.TrimRight(at(n.Pos(), n.End()), "; &"))
		case *syntax.ParamExp:
			// In quotes a ' is a letter in the word of ${x:-word}.
			if !in.quoted || n.Exp == nil || n.Exp.Word == nil || !strings.ContainsAny(n.Exp.Op.String(), "-=+?") {
				break
			}
			for _, p := range n.Exp.Word.Parts {
				if q, ok := p.(*syntax.SglQuoted); ok && strings.ContainsAny(q.Value, "$`}\"\\") {
					err = unread("the single quotes of " + at(q.Pos(), q.End()) + " quote nothing where they stand; leave them out")
				}
			}
		case *syntax.Redirect:
			next.doc = n.Hdoc
		case *syntax.Word:
			if n == in.doc {
				next.quoted, next.text = true, true
			}
		case *syntax.DblQuoted:
			next.quoted, next.text = true, true
		case *syntax.CmdSubst:
			if n.Backquotes {
				err = r.backquoted(src, int(n.Left.Offset())+1, int(n.Right.Offset()))
				return false
			}
			next = place{subst: true}
		case *syntax.ProcSubst:
			next = place{}
		case *syntax.Lit:
			if !in.text && (strings.Contains(n.Value, "<(") || strings.Contains(n.Value, ">(")) {
				err = unread("a process substitution stands in an expansion or a pattern; put what it gives in a variable first")
			}
		case *syntax.ExtGlob:
			// The parser keeps the pattern as text, up to a parenthesis it
			// counted without regard to quotes.
			if strings.ContainsAny(n.Pattern.Value, "'\"\\<>`") || strings.Contains(n.Pattern.Value, "$(") {
				err = unread("the pattern " + at(n.Pos(), n.End()) + " holds quotes or a substitution; put it in a variable first")
			}
			return false
		}
		if err != nil {
			return false
		}
		in, around = next, append(around, in)
		return true
	})
	return err
}

// backquoted adds what the backquotes around src[from:to] hold. bash takes
// the text up to the next bare backquote, whatever quotes are in it, takes
// off its backslashes and reads that; the parser reads on through quotes.
func (r *reading) backquoted(src string, from, to int) error {
	end := from
	for ; end < len(src) && src[end] != '`'; end++ {
		if src[end] == '\\' {
			end++
		}
	}
	err := unread("a quote in them is not closed")
	if end == to {
		err = r.read(unescape(src[from:to], "$`\\"))
		if err == nil && strings.Contains(src[from:to], `\"`) { // in double quotes that goes too
			err = r.read(unescape(src[from:to], "$`\\\""))
		}
	}
	if err != nil {
		return fmt.Errorf("in backquotes, which are plainer as $( ): %w", err)
	}
	return nil
}

func (r *reading) add(cmd string) error {
	cmd = strings.ReplaceAll(cmd, cr, "\r")
	if cmd == "" || r.seen[cmd] {
		return nil
	}
	if r.seen == nil {
		r.seen = map[string]bool{}
	}
	r.seen[cmd] = true
	r.cmds = append(r.cmds, cmd)
	return r.spend(len(cmd))
}

// stmt adds a statement's own command, not the ones nested in it: its
// words, each plain one with its quotes and backslashes taken off, and,
// when that is another text, the command as written, with its leading
// assignments and the redirects that write no file.
// Where the first words may expand to nothing ($SUDO rm x), what follows
// them is a command too.
func (r *reading) stmt(st *syntax.Stmt, at func(from, to syntax.Pos) string, subst bool) error {
	written := map[uint]string{} // by where each part begins
	keep := func(n syntax.Node, to syntax.Pos) string {
		text := at(n.Pos(), to)
		written[n.Pos().Offset()] = text
		return text
	}
	var words, bare []string // bare without the quotes of a word that expands, as imply takes them
	var also error
	gone := 0 // how many first words may expand to nothing
	switch c := st.Cmd.(type) {
	case *syntax.CallExpr:
		for _, a := range c.Assigns {
			keep(a, a.End())
		}
		for _, w := range c.Args {
			word := keep(w, w.End())
			text, plain := wordText(w.Parts, false, at)
			if plain {
				word = text
			} else if gone == len(words) && strings.Contains(word, "$'") {
				return unread("the escapes of " + word + " are not read; write the command's name plainly")
			}
			if mayVanish(w, at) {
				if gone == len(words) {
					gone++
				}
				text = vanishing + text
			}
			words, bare = append(words, word), append(bare, text)
		}
		if len(c.Args) > 0 {
			if g, ok := c.Args[0].Parts[0].(*syntax.ExtGlob); ok && g.Op == syntax.GlobExcept {
				return unread("!( may be a pattern or a command; put a space after the !")
			}
		}
		if len(words) > 1 && words[0] == "--" { // time -- rm x
			also = r.read(at(c.Args[1].Pos(), st.End()))
		}
	case *syntax.DeclClause: // export, declare, local ...
		for _, a := range c.Assigns {
			keep(a, a.End())
		}
		words = append(words, keep(c.Variant, c.Variant.End()))
		for _, a := range c.Args {
			words = append(words, keep(a, a.End()))
		}
	}
	simple := len(written) > 0
	for _, rd := range st.Redirs {
		switch {
		case writesFile(rd, at):
			text, plain := wordText(rd.Word.Parts, false, at)
			if !plain {
				text = strings.Trim(at(rd.Word.Pos(), rd.Word.End()), `'"`)
			}
			if !plain && strings.Contains(text, "$'") {
				return unread("the escapes of " + text + " are not read; write the file's name plainly")
			}
			if text == "" || text == "/dev/null" {
				continue
			}
			r.targets = append(r.targets, target{strings.ReplaceAll(text, cr, "\r"), len(r.cds)})
			if err := r.spend(256 * (1 + len(r.cds))); err != nil {
				return err
			}
		case simple:
			keep(rd, rd.Word.End())
		}
		if rd.Op == syntax.RdrIn || rd.Op == syntax.RdrInOut {
			if text, _ := wordText(rd.Word.Parts, false, at); text != "/dev/null" {
				if err := r.open("", "< "+text, text); err != nil {
					return err
				}
			}
		}
	}
	var texts []string
	for _, pos := range slices.Sorted(maps.Keys(written)) {
		texts = append(texts, written[pos])
	}
	err := errors.Join(r.add(strings.Join(words, " ")), r.add(strings.Join(texts, " ")), r.add(strings.Join(words[gone:], " ")), also)
	if err == nil && gone < len(bare) {
		err = r.imply(bare[gone:])
	}
	// After imply: what eval runs starts where the line was.
	r.cds, _ = r.moved(r.cds, words[gone:])
	for _, rd := range st.Redirs {
		if err == nil {
			// $(cat <<EOF) is a way to write text, a commit's message.
			text := subst && (len(words) == 1 || len(words) == 2 && words[1] == "-") && words[0] == "cat"
			switch {
			case rd.Hdoc != nil && !text:
				err = r.lines(rd, at)
			case rd.Op == syntax.WordHdoc: // bash <<< 'rm x'
				line, _ := wordText(rd.Word.Parts, false, at)
				err = r.script(line)
			}
		}
	}
	return err
}

// mayVanish says whether bash may expand w to no word at all: it is
// expansions alone, not in quotes but for "$@" and its like.
func mayVanish(w *syntax.Word, at func(from, to syntax.Pos) string) bool {
	return !slices.ContainsFunc(w.Parts, func(p syntax.WordPart) bool {
		switch p := p.(type) {
		case *syntax.ParamExp, *syntax.CmdSubst:
			return false
		case *syntax.DblQuoted:
			return !strings.Contains(at(p.Pos(), p.End()), "@")
		}
		return true
	})
}

// lines adds the lines of the here-document rd, for a deny or ask rule to
// name: a shell may be what reads them. They are not read as bash, since
// most are a file's text.
func (r *reading) lines(rd *syntax.Redirect, at func(from, to syntax.Pos) string) error {
	end := rd.Hdoc.End()
	if rd.ClosePos.IsValid() {
		end = rd.ClosePos // before the closing word
	}
	for line := range strings.Lines(at(rd.Hdoc.Pos(), end)) {
		if err := r.add(strings.TrimSpace(line)); err != nil {
			return err
		}
	}
	return nil
}

// writesFile says whether a redirect opens a file to write: not a
// descriptor's copy or close (>&2, >&-) nor a pipe to a process (> >(cmd)).
func writesFile(rd *syntax.Redirect, at func(from, to syntax.Pos) string) bool {
	switch rd.Op {
	case syntax.DplOut:
		w := at(rd.Word.Pos(), rd.Word.End())
		return strings.Trim(strings.TrimSuffix(w, "-"), "0123456789") != ""
	case syntax.RdrOut, syntax.AppOut, syntax.RdrInOut, syntax.RdrClob, syntax.RdrAll, syntax.AppAll:
		_, pipe := rd.Word.Parts[0].(*syntax.ProcSubst)
		return !pipe
	}
	return false
}

// wordText is a word's parts as one text with the quotes and backslashes
// bash takes off taken off, what it expands as written, and whether
// there was nothing to expand. quoted says the parts are in double quotes.
func wordText(parts []syntax.WordPart, quoted bool, at func(from, to syntax.Pos) string) (string, bool) {
	var b strings.Builder
	plain := true
	for _, p := range parts {
		text, ok := "", true
		switch p := p.(type) {
		case *syntax.Lit:
			only := ""
			if quoted {
				only = "$`\"\\\n"
			}
			text = unescape(p.Value, only)
		case *syntax.SglQuoted:
			if text = p.Value; p.Dollar {
				if text, ok = ansiText(p.Value); !ok {
					text = at(p.Pos(), p.End())
				}
			}
		case *syntax.DblQuoted:
			text, ok = wordText(p.Parts, true, at)
		default:
			text, ok = at(p.Pos(), p.End()), false
		}
		b.WriteString(text)
		plain = plain && ok
	}
	return b.String(), plain
}

// unescape takes off the backslashes bash takes off: before any byte, or
// those of only when it is not empty. One before a newline goes with it.
func unescape(s, only string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) && (only == "" || strings.IndexByte(only, s[i+1]) >= 0) {
			if i++; s[i] == '\n' {
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// ansi turns what $'...' holds into what a Go string literal does.
var ansi = strings.NewReplacer(`\\`, `\\`, `\'`, `'`, `\"`, `\"`, `"`, `\"`, "\n", `\n`, `\e`, `\x1b`, `\E`, `\x1b`, `\?`, `?`)

// ansiText is the text of a $'...' string. ok is false for the escapes Go
// has not (\c, a short \x, \u or octal) and for a NUL, where bash ends it.
func ansiText(s string) (text string, ok bool) {
	text, err := strconv.Unquote(`"` + ansi.Replace(s) + `"`)
	return text, err == nil && !strings.Contains(text, "\x00")
}

// LinksUnknown is the subject a call is decided as when the workspace
// cannot say where a path's links lead: no rule names it, so the call
// falls to the policy's default, which asks, whatever a bare rule for the
// file tool says. A link called notes.txt might be .env.
const LinksUnknown = "workspace-mcp:links-unknown"

// PathSubjects returns the subjects splitter of a file tool: its one
// subject is the path in field, normalised against the workspace's root
// (see normalizePath), so a rule written for docs/** meets docs/../.git/x
// as .git/x, ./.env and a/../.env as .env and the absolute path of a
// file as the same name. The name the model used is matched, and so is
// what its links lead to, read through the workspace: a file called
// notes.txt that is a link to .env is .env to the rules. A workspace
// that cannot read links adds a subject no rule allows, so the call
// asks. A path that leaves the workspace gets a subject no rule names,
// so it asks. When the field is absent the subject is def, which is the
// directory a search defaults to. Arguments with a key that is field in
// another case are an error, which blocks the call (exactKeys): the
// tool would decode that key, and this reads field.
func PathSubjects(f *Files, field, def string) agentpolicy.Subjects {
	v := f.view()
	return func(_ context.Context, args json.RawMessage) ([]agentpolicy.Subject, error) {
		calls, err := pathCalls(v, field, def, args, false)
		if err != nil {
			return nil, err
		}
		return subjectsOf(calls), nil
	}
}

// PathCalls is what a read of name, a path as a file tool takes it,
// would touch, as the file tools claim it: name normalised
// against the workspace's root, and what its links lead to, read
// through f's workspace. The calls name no tool (Tool is empty, the
// tool that reads), except the one a workspace that cannot read links
// adds, which names a tool no rule names, so it asks. It is exported
// for an extension whose tool reads a workspace file by another name,
// a harness's skill tool reading a file of its own skill, so its
// facts claim can name the file as a read would (see
// extension.Extension.HeldTo).
func PathCalls(f *Files, name string) ([]agenttool.FactCall, error) {
	args, err := json.Marshal(map[string]string{"path": name})
	if err != nil {
		return nil, err
	}
	return pathCalls(f.view(), "path", "", args, false)
}

// RefPrefix starts the subject of a reading tool's path (read, grep,
// glob, ls) that is in one of the workspace's read roots, the path
// absolute: ref:/home/u/go/pkg/mod/x. A rule tells a read root's file
// apart from the project's by it, and a secret-looking name under a
// root is still one (Read(ci:*/.env*) matches ref:/r/.env).
const RefPrefix = "ref:"

// readsRoots reports whether the file tool name reads the workspace's
// read roots: the reading tools alone, never a write.
func readsRoots(name string) bool {
	switch name {
	case "read", "grep", "glob", "ls":
		return true
	}
	return false
}

// rootCalls is what a reading tool's call of raw, an absolute path
// outside the workspace, touches when raw is in one of v's read roots:
// the path as a ref: subject, and what its links lead to inside that
// root, read through the root's own files; a link that leads out of
// the root gets a subject no rule names, and a root whose links
// cannot be read a call no rule names, so each asks. ok is false when
// raw is in no read root.
func rootCalls(v view, raw string) (calls []agenttool.FactCall, ok bool) {
	if v.rooted == nil || !filepath.IsAbs(raw) {
		return nil, false
	}
	root, rel, ok := underRoot(v.roots, raw)
	if !ok {
		return nil, false
	}
	subject := func(rel string) json.RawMessage {
		a, _ := json.Marshal(map[string]string{"path": RefPrefix + filepath.Join(root, rel)})
		return a
	}
	a := subject(rel)
	calls = []agenttool.FactCall{{Args: a, Text: raw}}
	fsys, err := v.rooted.ReadRootFS(root)
	if err != nil {
		return append(calls, agenttool.FactCall{Args: a, Tool: LinksUnknown, Text: raw + " (the read root cannot be read)"}), true
	}
	rv := view{dir: root, fsys: fsys}
	rv.links, _ = fsys.(fs.ReadLinkFS)
	switch target, r := rv.resolve(rel); {
	case r == inside && target != rel:
		calls = append(calls, agenttool.FactCall{Args: subject(target), Text: raw + " -> " + filepath.Join(root, target)})
	case r == outside:
		sa, _ := json.Marshal(map[string]string{"path": sentinel + raw})
		calls = append(calls, agenttool.FactCall{Args: sa, Text: raw + "  [a link on its way leads out of the read root]"})
	case r == unknown:
		calls = append(calls, agenttool.FactCall{Args: a, Tool: LinksUnknown, Text: raw + " (where its links lead cannot be read)"})
	}
	return calls, true
}

// pathCalls is what a file tool's call would touch: the path in field,
// normalised, and what its links lead to (see PathSubjects).
// roots says the tool reads the workspace's read roots (readsRoots): a
// path in one is then a ref: subject (rootCalls) rather than outside.
func pathCalls(v view, field, def string, args json.RawMessage, roots bool) ([]agenttool.FactCall, error) {
	if err := exactKeys(args, field); err != nil {
		return nil, err
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(args, &m); err != nil {
		return nil, err
	}
	var raw string
	if val, ok := m[field]; ok {
		if err := json.Unmarshal(val, &raw); err != nil {
			return nil, err
		}
	}
	if raw == "" {
		raw = def
	}
	rel, ok := v.rel(raw)
	if !ok {
		if roots {
			if calls, in := rootCalls(v, raw); in {
				return calls, nil
			}
		}
		rel = sentinel + raw
	}
	a, _ := json.Marshal(map[string]string{"path": rel})
	calls := []agenttool.FactCall{{Args: a, Text: raw}}
	if ok {
		switch target, r := v.resolve(rel); {
		case r.in() && target != rel:
			ta, _ := json.Marshal(map[string]string{"path": target})
			calls = append(calls, agenttool.FactCall{Args: ta, Text: raw + " -> " + target})
		case r == outside:
			// A link on the way leads out, into no directory the
			// workspace follows: the workspace refuses the call, and
			// the policy asks rather than decide it on the name.
			sa, _ := json.Marshal(map[string]string{"path": sentinel + raw})
			calls = append(calls, agenttool.FactCall{Args: sa, Text: raw + "  [a link on its way leads out of the workspace]"})
		case r == unknown:
			calls = append(calls, agenttool.FactCall{Args: a, Tool: LinksUnknown, Text: raw + " (where its links lead cannot be read)"})
		}
	}
	return calls, nil
}

// pathFacts is a file tool's facts claim over f: the path in field, or
// def when the call names none, and the arguments carrying the stamp of
// those facts (factsStamp), which the tool checks when it runs. A key
// that is field or the stamp field in another case is an error (exactKeys).
func pathFacts(f *Files, name, field, def string) func(context.Context, json.RawMessage) (agenttool.Facts, error) {
	v := f.view()
	return func(_ context.Context, args json.RawMessage) (agenttool.Facts, error) {
		if err := exactKeys(args, "stamp"); err != nil {
			return agenttool.Facts{}, err
		}
		calls, err := pathCalls(v, field, def, args, readsRoots(name))
		if err != nil {
			return agenttool.Facts{}, err
		}
		rewrite, err := WithStamp(args, factsStamp(name, calls))
		return agenttool.Facts{Calls: calls, Rewrite: rewrite}, err
	}
}

// pathsFacts is the facts claim of a file tool that takes one path in
// "path" and more in "paths" (grep, ls): each path's calls, as pathFacts
// gives them for a call of that path alone, path's first and then those
// of paths in order, or def's when the call names none; and the
// arguments carrying the stamp of them all. A key that is path, paths
// or the stamp field in another case is an error (exactKeys).
func pathsFacts(f *Files, name, def string) func(context.Context, json.RawMessage) (agenttool.Facts, error) {
	v := f.view()
	return func(_ context.Context, args json.RawMessage) (agenttool.Facts, error) {
		if err := exactKeys(args, StampField, "path", "paths"); err != nil {
			return agenttool.Facts{}, err
		}
		var in struct {
			Path  string
			Paths []string
		}
		var m map[string]json.RawMessage
		if err := json.Unmarshal(args, &m); err != nil {
			return agenttool.Facts{}, err
		}
		if raw, ok := m["path"]; ok {
			if err := json.Unmarshal(raw, &in.Path); err != nil {
				return agenttool.Facts{}, err
			}
		}
		if raw, ok := m["paths"]; ok {
			if err := json.Unmarshal(raw, &in.Paths); err != nil {
				return agenttool.Facts{}, err
			}
		}
		calls, err := pathsCalls(v, def, searchPaths(in.Path, in.Paths), readsRoots(name))
		if err != nil {
			return agenttool.Facts{}, err
		}
		rewrite, err := WithStamp(args, factsStamp(name, calls))
		return agenttool.Facts{Calls: calls, Rewrite: rewrite}, err
	}
}

// pathsCalls is what a file tool's call of each of paths would touch,
// in order (pathCalls), or of def when paths is empty.
func pathsCalls(v view, def string, paths []string, roots bool) ([]agenttool.FactCall, error) {
	if len(paths) == 0 {
		return pathCalls(v, "path", def, json.RawMessage(`{}`), roots)
	}
	var calls []agenttool.FactCall
	for _, p := range paths {
		args, _ := json.Marshal(map[string]string{"path": p})
		c, err := pathCalls(v, "path", def, args, roots)
		if err != nil {
			return nil, err
		}
		calls = append(calls, c...)
	}
	return calls, nil
}

// checkTouchedPaths is checkTouched for a tool that takes several
// paths (pathsFacts): the call runs only if what each of paths touches,
// read now, is what it was allowed on.
func (f *Files) checkTouchedPaths(name, def string, paths []string, stamp string) error {
	if stamp == "" {
		return nil
	}
	calls, err := pathsCalls(f.view(), def, paths, readsRoots(name))
	if err != nil || !hmac.Equal([]byte(factsStamp(name, calls)), []byte(stamp)) {
		return ErrTouched
	}
	return nil
}

// checkTouched is a file tool's side of its stamp: a call that carries
// one runs only if the facts of path, read now, are the facts it was
// allowed on, so a path that became a link to somewhere else since is
// refused (ErrTouched). A call with no stamp, one run with the policy
// off, is not checked. What is left is the moment between this reading
// and the tool's own open.
func (f *Files) checkTouched(name, def, path, stamp string) error {
	if stamp == "" {
		return nil
	}
	args := json.RawMessage(`{}`)
	if path != "" {
		args, _ = json.Marshal(map[string]string{"path": path})
	}
	calls, err := pathCalls(f.view(), "path", def, args, readsRoots(name))
	if err != nil || !hmac.Equal([]byte(factsStamp(name, calls)), []byte(stamp)) {
		return ErrTouched
	}
	return nil
}
