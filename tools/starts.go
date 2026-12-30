package tools

import (
	"errors"
	"io/fs"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ChristopherDavenport/agenttool"
)

// starter is how a program that starts another is written: its options and
// what stands before the command it starts. One not named here is not
// known to start any.
type starter struct {
	// takes are the options whose value is the next word, none those with
	// which it starts nothing, and script those whose value is a command
	// line.
	takes, none, script map[string]bool
	// assigns is whether NAME=value words come before the command, and
	// words how many other ones do, which are left out when they are to be
	// numbers and are not.
	assigns, numbers bool
	words            int
	// split is whether the words after a script are its last ones, late
	// whether options are read after other words too, and line whether a
	// shell reads the command's words as one line.
	split, late, line bool
}

// noWords are the words of a starter that starts a command line alone.
const noWords = 1 << 30

var starters = map[string]starter{
	"env":     {takes: set("-u", "--unset", "-C", "--chdir", "-a", "--argv0", "-P"), script: set("-S", "--split-string"), assigns: true, split: true},
	"command": {none: set("-v", "-V")},
	"builtin": {},
	"exec":    {takes: set("-a")},
	"coproc":  {assigns: true}, // bash's words, so assignments may follow them
	"time":    {takes: set("-f", "--format", "-o", "--output"), assigns: true},
	"nohup":   {},
	"setsid":  {},
	"busybox": {none: set("--list", "--install")},
	"nice":    {takes: set("-n", "--adjustment")},
	"ionice":  {takes: set("-c", "--class", "-n", "--classdata"), none: set("-p", "--pid", "-P", "--pgid", "-u", "--uid")},
	"timeout": {takes: set("-k", "--kill-after", "-s", "--signal"), words: 1},
	"stdbuf":  {takes: set("-i", "--input", "-o", "--output", "-e", "--error")},
	"xargs": {takes: set("-a", "--arg-file", "-d", "--delimiter", "-E", "-I", "-J", "-L", "-n", "--max-args", "-P", "--max-procs",
		"-R", "-S", "-s", "--max-chars", "--process-slot-var")},
	"sudo": {takes: set("-u", "--user", "-g", "--group", "-h", "--host", "-p", "--prompt", "-C", "--close-from", "-D", "--chdir", "-R", "--chroot",
		"-r", "--role", "-t", "--type", "-T", "--command-timeout", "-U", "--other-user"),
		none: set("-l", "--list", "-e", "--edit", "-v", "--validate", "-V", "--version", "-K", "--remove-timestamp"), assigns: true},
	"doas":   {takes: set("-u", "-C", "-a")},
	"pkexec": {takes: set("-u", "--user")},
	"su": {takes: set("-s", "--shell", "-g", "--group", "-G", "--supp-group", "-w", "--whitelist-environment"),
		script: set("-c", "--command", "--session-command"), late: true, words: noWords},
	// With -u; without, it is written as su is (imply).
	"runuser": {takes: set("-u", "--user", "-g", "--group", "-G", "--supp-group", "-w", "--whitelist-environment")},
	"chroot":  {takes: set("--groups", "--userspec", "-u", "-g", "-G"), words: 1},
	"unshare": {takes: set("--map-user", "--map-group", "--map-users", "--map-groups", "--propagation", "--setgroups", "-R", "--root", "-w", "--wd",
		"-S", "--setuid", "-G", "--setgid", "--monotonic", "--boottime")},
	"setpriv": {takes: set("--ambient-caps", "--inh-caps", "--bounding-set", "--ruid", "--euid", "--rgid", "--egid", "--reuid", "--regid", "--groups",
		"--securebits", "--pdeathsig", "--selinux-label", "--apparmor-profile"), none: set("-d", "--dump")},
	"taskset": {none: set("-p", "--pid"), words: 1},
	"chrt": {takes: set("-T", "--sched-runtime", "-P", "--sched-period", "-D", "--sched-deadline"), none: set("-m", "--max", "-p", "--pid"),
		words: 1, numbers: true},
	"flock": {takes: set("-w", "--timeout", "--wait", "-E", "--conflict-exit-code"), script: set("-c", "--command"), words: 1},
	"strace": {takes: set("-a", "--columns", "-b", "--detach-on", "-e", "--trace", "--signal", "--status", "--trace-fds", "--inject", "--fault", "-E", "--env",
		"-I", "--interruptible", "-o", "--output", "-O", "--summary-syscall-overhead", "-p", "--attach", "-P", "--trace-path", "-s", "--string-limit",
		"-S", "--summary-sort-by", "-u", "--user", "-U", "--summary-columns", "-X", "--const-print-style", "--argv0")},
	"watch": {takes: set("-n", "--interval", "-q", "--equexit", "-s", "--shotsdir"), line: true},
}

// shells take a command line as the argument of -c.
var shells = set("sh", "bash", "rbash", "dash", "ash", "ksh", "mksh", "zsh", "fish", "csh", "tcsh")

// vanishing starts a word given to imply that may expand to no word at all.
const vanishing = "\x02"

// maxImplied is the most commands a line may imply: each is a subject the
// rules are read for.
const maxImplied = 1000

// imply notes what follows from the command words, its quotes taken off:
// the command by its base name when a path names it, and what it starts,
// as far as that stands in words. They are for deny and ask rules, so a
// reading that finds too much is only stricter; one that finds nothing
// says nothing. A word that starts with vanishing is also read as left out.
func (r *reading) imply(words []string) error {
	if len(words) == 0 {
		return nil
	}
	name := path.Base(words[0])
	if name != words[0] && name != "/" && name != "." {
		words = append([]string{name}, words[1:]...)
		if err := r.follows(words); err != nil {
			return err
		}
	}
	args := words[1:]
	if name == "env" { // env -C runs it elsewhere
		next, _, _ := starters[name].starts(args)
		if dir, ok := chdir(args[:len(args)-len(next)]); ok {
			defer func(cds []string) { r.cds = cds }(r.cds)
			r.cds = append(slices.Clone(r.cds), "", dir)
		}
	}
	if err := r.open(name, strings.Join(words, " "), args...); err != nil {
		return err
	}
	if name == "runuser" && !slices.ContainsFunc(args, func(a string) bool {
		return strings.HasPrefix(a, "-u") || strings.HasPrefix(a, "--user")
	}) {
		name = "su"
	}
	switch s, ok := starters[name]; {
	case ok:
		for {
			next, script, gone := s.starts(args)
			if s.line {
				next, script = nil, strings.Join(next, " ")
			}
			if err := r.script(script); err != nil {
				return err
			}
			if err := r.start(next); err != nil || gone < 0 {
				return err
			}
			// The options and what else stands before the command may come
			// after a word that is none.
			args = slices.Delete(slices.Clone(args), gone, gone+1)
			if err := r.spend(len(args)); err != nil {
				return err
			}
		}
	case name == "eval":
		return r.script(strings.Join(args, " "))
	case shells[name]:
		return r.script(shellScript(args))
	case name == "find":
		for i := 0; i < len(args); i++ {
			switch args[i] {
			case "-exec", "-execdir", "-ok", "-okdir":
				from := i + 1
				for i = from; i < len(args) && args[i] != ";" && (args[i] != "+" || args[i-1] != "{}"); i++ {
				}
				if err := r.start(args[from:i]); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// start notes the command words that another starts, and what follows from it.
func (r *reading) start(words []string) error {
	if len(words) == 0 {
		return nil
	}
	if err := r.follows(words); err != nil {
		return err
	}
	if err := r.imply(words); err != nil {
		return err
	}
	if strings.HasPrefix(words[0], vanishing) {
		return r.start(words[1:])
	}
	return nil
}

// follows notes one implied command. It is spent though noted before,
// since what comes of it is read again.
func (r *reading) follows(words []string) error {
	cmd := asTyped(strings.Join(words, " "))
	if err := r.spend(len(cmd) + 1); err != nil {
		return err
	}
	if strings.TrimSpace(cmd) != "" && !r.told[cmd] {
		if r.told == nil {
			r.told = map[string]bool{}
		}
		r.told[cmd] = true
		if r.implied = append(r.implied, cmd); len(r.implied) > maxImplied {
			return errTooMuch
		}
	}
	return nil
}

var unmark = strings.NewReplacer(cr, "\r", vanishing, "")

// asTyped is s without the marks a reading puts in words.
func asTyped(s string) string { return unmark.Replace(s) }

// script notes the commands of src, a command line given as an argument.
// One that is not read as bash, as another shell's may not be, is its
// lines as they stand, like those of a here-document.
func (r *reading) script(src string) error {
	if src == "" {
		return nil
	}
	src = asTyped(src)
	in := reading{size: r.size, cdpath: r.cdpath}
	err := in.read(src)
	r.size = in.size
	if errors.Is(err, errTooMuch) {
		return err
	}
	found := append(in.cmds, in.implied...)
	for _, o := range in.opens {
		o.cds = slices.Concat(r.cds, o.cds)
		r.opens = append(r.opens, o)
		if err := r.spend(64 + 16*len(o.cds)); err != nil {
			return err
		}
	}
	if err != nil {
		found = strings.Split(src, "\n")
		for _, line := range found {
			if err := r.openLine(line); err != nil {
				return err
			}
		}
	}
	for _, c := range found {
		if c = strings.TrimSpace(c); c == "" {
			continue
		}
		if err := r.follows([]string{c}); err != nil {
			return err
		}
	}
	return nil
}

// What a lookup of a name to read costs a reading (spend), so that a line
// names some thousands of files at most, and the most cds they are read
// after: each is a directory to read from, and their paths grow.
const (
	lookCost   = 1 << 10
	maxReadCds = 1000
)

// opened is a command that reads files, as far as its words say which, or
// a redirect that reads one (name ""), and the plain cds before it.
type opened struct {
	name, text string
	args, cds  []string
}

// open notes that the command name with args, or a redirect from args,
// reads files, if name is one known to: fileCmds, git and source. text is it
// as a person is told.
func (r *reading) open(name, text string, args ...string) error {
	if name == "egrep" || name == "fgrep" {
		name = "grep"
	}
	switch name {
	case "", "git", "source", ".":
	default:
		if _, reader := fileCmds[name]; !reader {
			return nil
		}
	}
	if len(args) == 0 {
		return nil
	}
	words := make([]string, len(args))
	for i, a := range args {
		words[i] = asTyped(a)
	}
	r.opens = append(r.opens, opened{name, asTyped(text), words, slices.Clone(r.cds)})
	return r.spend((256 + len(text)) * (1 + len(r.cds)))
}

// openLine notes what a line of a script that is not read as bash may open:
// the files of the command each part of it starts with, and what follows a <.
func (r *reading) openLine(line string) error {
	for _, part := range strings.FieldsFunc(line, func(c rune) bool { return c == ';' || c == '|' || c == '&' }) {
		if err := r.openWords(part, strings.Fields(part)); err != nil {
			return err
		}
	}
	return nil
}

// openWords is openLine's one command, text, as its words.
func (r *reading) openWords(text string, words []string) error {
	for i := range words {
		words[i] = strings.Trim(words[i], `"'`)
	}
	if len(words) > 0 && words[0] != "" {
		if err := r.open(path.Base(words[0]), text, words[1:]...); err != nil {
			return err
		}
	}
	for i, w := range words {
		from, ok := strings.CutPrefix(strings.TrimLeft(w, "0123456789"), "<")
		if !ok || strings.HasPrefix(from, "<") { // << and <<< name no file
			continue
		}
		if from = strings.TrimPrefix(from, ">"); from == "" && i+1 < len(words) {
			from = words[i+1]
		}
		if err := r.open("", "< "+from, from); err != nil {
			return err
		}
	}
	return nil
}

// files are the words of o that name what it reads in cwd. A word that is
// plainly no file, a pattern, a flag's value, a revision or what a
// substitution gives, is left out, since a rule may match it by chance. A name
// that starts at $PWD is also the one in cwd.
func (o opened) files(v view, cwd string) []string {
	var names []string
	switch o.name {
	case "":
		names = o.args
	case "git":
		names = gitFiles(o.args, cwd, v)
	case "source", ".":
		args := o.args
		if len(args) > 1 && args[0] == "--" {
			args = args[1:]
		}
		names = args[:min(1, len(args))]
	default:
		names = readerFiles(o.name, o.args)
	}
	names = slices.DeleteFunc(slices.Clone(names), noFile)
	for _, name := range names {
		if full, ok := fromPWD(name, cwd); ok {
			names = append(names, full)
		}
	}
	return names
}

// fromPWD is w, a name that starts at $PWD, in the directory dir.
func fromPWD(w, dir string) (string, bool) {
	for _, pwd := range []string{"$PWD/", "${PWD}/"} {
		if rest, ok := strings.CutPrefix(w, pwd); ok {
			return filepath.Join(dir, rest), true
		}
	}
	return "", false
}

// under is the file name is in the directory dir.
func under(dir, name string) string {
	if full, ok := fromPWD(name, dir); ok {
		return full
	}
	if filepath.IsAbs(name) {
		return name
	}
	return filepath.Join(dir, name)
}

// unreadEscapes says whether w holds a $'...' that was not read.
func unreadEscapes(w string) bool { return strings.Contains(w, "$'") }

// noFile says whether the word cannot be a file's name as it stands:
// standard input, find's {}, an operator, an expansion alone or what a
// command puts out.
func noFile(w string) bool {
	switch {
	case w == "-" || w == "{}" || strings.Trim(w, "<>|&;()") == "":
		return true
	case strings.HasPrefix(w, "$") && !strings.Contains(w, "/") && !unreadEscapes(w), strings.HasSuffix(w, "`"):
		return true
	}
	return strings.HasSuffix(w, ")") && (strings.Contains(w, "$(") || strings.Contains(w, "<(") || strings.Contains(w, ">("))
}

// gitFiles are the files whose contents git, run with args in cwd, prints or
// reads, by the ways that name them: a path of diff, log, show, blame or grep,
// <rev>:<path> and --contents. It takes more than gitStage does, flags it does
// not know among them, since it is for deny and ask rules alone. What prints a
// file without naming it (log -p, show HEAD) is not found.
func gitFiles(args []string, cwd string, v view) []string {
	dir := cwd
	for len(args) > 0 && strings.HasPrefix(args[0], "-") { // git's own flags
		flag := args[0]
		args = args[1:]
		switch flag {
		case "-C", "-c", "--git-dir", "--work-tree", "--namespace", "--config-env":
			if len(args) == 0 {
				return nil
			}
			if flag == "-C" { // a cd
				dir = under(dir, args[0])
			}
			args = args[1:]
		}
	}
	if len(args) == 0 {
		return nil
	}
	sub, args := args[0], args[1:]
	var words []string
	switch sub {
	case "grep":
		words = readerFiles("grep", args)
	case "annotate", "diff", "log", "show", "blame", "cat-file":
		spaced := gitSpecs[sub].spaced
		for i := 0; i < len(args); i++ {
			a := args[i]
			switch value, contents := strings.CutPrefix(a, "--contents="); {
			case a == "--":
				words = append(words, args[i+1:]...)
				i = len(args)
			case contents:
				words = append(words, value)
			case spaced[a]:
				i++
			case !strings.HasPrefix(a, "-"):
				words = append(words, a)
			}
		}
	default:
		return nil
	}
	after := map[string]bool{} // these are paths, there or not
	if i := slices.Index(args, "--"); i >= 0 {
		after = set(args[i+1:]...)
	}
	var names []string
	for _, w := range words {
		if file, ok := objectPath(w); ok && !after[w] {
			// The path is the repository's, from its top unless it says here.
			from := dir
			if !strings.HasPrefix(file, "./") && !strings.HasPrefix(file, "../") {
				from = repoTop(v, dir)
			}
			names = append(names, filepath.Join(from, file))
			continue
		}
		name := strings.TrimPrefix(w, ":/")
		// A word before -- that is not there is a revision to git.
		if _, err := v.stat(under(dir, name)); errors.Is(err, fs.ErrNotExist) && !after[w] && !unreadEscapes(w) {
			continue
		}
		if dir != cwd && !strings.HasPrefix(name, "$") {
			name = under(dir, name)
		}
		names = append(names, name)
	}
	return names
}

// objectPath is the path of w when it names a file of a revision or of the
// index: rev:path, :path, :0:path. It is not one of a pathspec's magic.
func objectPath(w string) (string, bool) {
	s := w
	if i := strings.LastIndex(s, "}:"); i >= 0 { // HEAD@{...}, whose date has colons
		s = s[i+1:]
	}
	_, file, ok := strings.Cut(s, ":")
	if ok && strings.HasPrefix(w, ":") && len(file) > 1 && file[1] == ':' && strings.Contains("0123", file[:1]) {
		file = file[2:]
	}
	if !ok || file == "" || strings.HasSuffix(file, "}") || strings.HasPrefix(w, ":") && strings.ContainsAny(file[:1], "(!^/") {
		return "", false
	}
	return file, true
}

// repoTop is the directory at or above dir that holds .git, and the
// workspace's root when none does.
func repoTop(v view, dir string) string {
	for d := dir; ; d = filepath.Dir(d) {
		if rel, ok := v.rel(d); !ok || rel == "." {
			return v.dir
		}
		if _, err := v.stat(filepath.Join(d, ".git")); err == nil {
			return d
		}
	}
}

// readerFiles are the words of args, those of the command name in fileCmds,
// that name files: no flag, no flag's value that is not a file and not
// grep's pattern. Of a flag not known here, one word too many is found
// rather than one too few.
func readerFiles(name string, args []string) (names []string) {
	spec := fileCmds[name]
	var words []string // the words that are no flag's
	given := false     // whether a flag gave grep its pattern
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--":
			words = append(words, args[i+1:]...)
			i = len(args)
		case !strings.HasPrefix(a, "-") || a == "-":
			words = append(words, a)
		case strings.HasPrefix(a, "--"):
			flag, value, has := strings.Cut(a, "=")
			if !has && spec.takesLong[flag] && i+1 < len(args) {
				i++
				value = args[i]
			}
			switch flag {
			case "--regexp":
				given = true
			case "--file", "--exclude-from", "--files0-from":
				given = given || flag == "--file"
				names = append(names, value)
			}
		default:
			for j := 1; j < len(a); j++ {
				if strings.IndexByte(spec.takes, a[j]) < 0 {
					continue
				}
				value := a[j+1:]
				if value == "" && i+1 < len(args) {
					i++
					value = args[i]
				}
				if name == "grep" && (a[j] == 'e' || a[j] == 'f') {
					given = true
					if a[j] == 'f' {
						names = append(names, value)
					}
				}
				break
			}
		}
	}
	// An -e or -f may stand after the files, so the pattern is found last.
	if spec.pattern && !given && len(words) > 0 {
		words = words[1:]
	}
	return append(names, words...)
}

// readCalls are the reads of files that opens come to in the directory cwd,
// and in those the cds before each lead to, but for the names in known and
// those told before. Each name is looked up through the workspace, so the
// lookups are spent (spend) like the rest of a reading.
func (r *reading) readCalls(an *Analyzer, cwd string, opens []opened, known []string) (calls []agenttool.FactCall, err error) {
	if r.looked == nil {
		r.looked, r.listed = map[string]bool{}, map[string]bool{}
	}
	for _, name := range known {
		r.listed[name] = true
	}
	v := an.Files.view()
	for _, o := range opens {
		if len(o.cds) > maxReadCds {
			return nil, errTooMuch
		}
		lost := slices.Contains(o.cds, "")
		for _, dir := range cdDirs(cwd, o.cds) {
			for _, a := range o.args { // git's are looked at to say which are files
				if err := r.spend(128 + len(dir) + len(a)); err != nil {
					return nil, err
				}
			}
			files := o.files(v, dir)
			for _, file := range files {
				// Where the directory is not known, a .. may climb to
				// anywhere: the name without it is read too.
				if up := filepath.Clean(file); lost && strings.HasPrefix(up, "../") {
					for strings.HasPrefix(up, "../") {
						up = up[len("../"):]
					}
					files = append(files, up)
				}
			}
			for _, file := range files {
				if unreadEscapes(file) {
					return nil, unread("the escapes of " + file + " are not read; write the file's name plainly")
				}
				key := dir + "\x00" + file
				if r.looked[key] {
					continue
				}
				r.looked[key] = true
				if err := r.spend(lookCost + len(dir) + len(file)); err != nil {
					return nil, err
				}
				for _, name := range an.readNames(v, dir, file) {
					if r.listed[name] || name == "." || name == ".." {
						continue
					}
					r.listed[name] = true
					c := mkCall("read", "path", name, o.text+"  [reads "+name+"]")
					c.Implied = true
					calls = append(calls, c)
				}
			}
		}
	}
	return calls, nil
}

// readNames are the names the rules for read meet file by, as a command in
// dir opens it: in the workspace, its name there and where its links lead;
// outside, the path it comes to.
func (an *Analyzer) readNames(v view, dir, file string) []string {
	names := an.rels(dir, []string{file})
	if names == nil {
		_, in := v.rel(dir)
		switch {
		case filepath.IsAbs(file):
			names = []string{file}
			if clean := filepath.Clean(file); clean != file {
				names = append(names, clean)
			}
		case in:
			names = []string{file}
		default: // after a cd out of the workspace
			names = []string{filepath.Join(dir, file)}
		}
	}
	// A .. after a link is taken from where the link leads (reach).
	if to, r := v.reach(dir, file); r.in() && !slices.Contains(names, to) {
		names = append(names, to)
	}
	return names
}

// stage notes what the stage st of a line in the safe subset implies, and
// returns the reads of files that comes to and st does not name itself.
// After a move the check does not follow (cd .., pushd, eval), where a stage
// is is not known, so its files are also read as those of a line outside the
// subset.
func (r *reading) stage(an *Analyzer, st StageCheck) ([]agenttool.FactCall, error) {
	if r.seen == nil {
		r.seen = map[string]bool{}
	}
	r.seen[st.Match], r.told = true, nil // told in another directory maybe
	from := len(r.opens)
	if err := r.imply(st.Words); err != nil {
		return nil, err
	}
	reads, err := r.readCalls(an, st.cwd, r.opens[from:], st.Reads)
	if err != nil {
		return nil, err
	}
	if r.lost {
		opens := slices.Clone(r.opens[from:])
		for i := range opens {
			opens[i].cds = slices.Concat(r.stageCds, opens[i].cds)
		}
		more, err := r.readCalls(an, an.Files.view().dir, opens, nil)
		if err != nil {
			return nil, err
		}
		reads = append(reads, more...)
	}
	if cds, ok := r.moved(r.stageCds, st.Words); ok {
		r.stageCds = cds
		// The check follows cd DIR alone, and st.cwd with it.
		r.lost = r.lost || r.cdpath || !st.OK || len(st.Words) != 2 || st.Words[0] != "cd"
	}
	return reads, nil
}

// moved is cds with the move the command words make, if they make one. Under
// a CDPATH the directory they name may not be where it goes, so it is also not
// known.
func (r *reading) moved(cds, words []string) ([]string, bool) {
	dir, ok := moves(words)
	switch {
	case !ok:
		return cds, false
	case r.cdpath:
		cds = append(cds, "")
	}
	return append(cds, dir), true
}

// chdir is the directory the options of env start its command in.
func chdir(opts []string) (dir string, ok bool) {
	for i, a := range opts {
		opt, value, has := strings.Cut(a, "=")
		if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") {
			opt, value, has = starters["env"].short(a)
		}
		if opt != "-C" && opt != "--chdir" {
			continue
		}
		if !has && i+1 < len(opts) {
			value = opts[i+1]
		}
		return value, true
	}
	return "", false
}

// moves says whether the command words may move the shell to another
// directory, and dir is where when they say it exactly: "" is a directory not
// known. eval and source may run a cd.
func moves(words []string) (dir string, ok bool) {
	for len(words) > 0 {
		switch w := words[0]; {
		case w == "!" || w == "time" || w == "builtin" || w == "command" || w == "-p" || strings.Contains(w, "="):
			words = words[1:]
			continue
		}
		break
	}
	if len(words) == 0 {
		return "", false
	}
	switch words[0] {
	case "popd", "eval", "source", ".":
		return "", true
	case "cd", "pushd":
	default:
		return "", false
	}
	args := words[1:]
	for len(args) > 0 && len(args[0]) > 1 && args[0][0] == '-' && strings.Trim(args[0][1:], "LPe@") == "" {
		args = args[1:]
	}
	if len(args) > 0 && args[0] == "--" {
		args = args[1:]
	}
	if len(args) != 1 || strings.HasPrefix(args[0], "-") || strings.HasPrefix(args[0], "+") || strings.ContainsAny(args[0], "$`'\"\\~*?[]{}()") {
		return "", true
	}
	return args[0], true
}

// impliedCalls are the implied commands that no call names already.
func (r *reading) impliedCalls() (calls []agenttool.FactCall) {
	for _, cmd := range r.implied {
		if !r.seen[cmd] {
			r.seen[cmd] = true
			c := mkCall("", "command", cmd, cmd)
			c.Implied = true
			calls = append(calls, c)
		}
	}
	return calls
}

// starts is the command that args, s's arguments, start: its words, or a
// command line. Both are empty when there is none. gone is the first word up
// to the command, no option's value, that may vanish, or -1.
func (s starter) starts(args []string) (words []string, script string, gone int) {
	all := args
	gone = -1
	pass := func() { // args[0] is none of an option's
		if gone < 0 && strings.HasPrefix(args[0], vanishing) {
			gone = len(all) - len(args)
		}
	}
	for len(args) > 0 {
		a := args[0]
		if !strings.HasPrefix(a, "-") {
			if !s.late {
				break
			}
			pass()
			args = args[1:]
			continue
		}
		args = args[1:]
		if a == "--" {
			if s.late {
				continue // what follows is the shell's, which has a -c too
			}
			break
		}
		opt, value, has := strings.Cut(a, "=")
		if !strings.HasPrefix(a, "--") {
			opt, value, has = s.short(a)
		}
		switch {
		case s.none[opt]:
			return nil, "", gone
		case s.takes[opt] || s.script[opt]:
			if !has && len(args) > 0 {
				value, args = args[0], args[1:]
			}
			if s.script[opt] {
				if s.split {
					value = strings.Join(append([]string{value}, args...), " ")
				}
				return nil, value, gone
			}
		}
	}
	for s.assigns && len(args) > 0 && strings.Contains(args[0], "=") {
		args = args[1:]
	}
	for n := s.words; n > 0 && len(args) > 0 && !(s.numbers && strings.Trim(args[0], "0123456789") != ""); n-- {
		pass()
		args = args[1:]
	}
	if len(args) > 1 && s.script[args[0]] { // flock file -c 'rm x'
		return nil, args[1], gone
	}
	if len(args) > 0 {
		pass()
	}
	return args, "", gone
}

// short is the first option of a, short ones written together, that means
// anything to s, and the value written behind it in the same word.
func (s starter) short(a string) (opt, value string, has bool) {
	for i := 1; i < len(a); i++ {
		opt = "-" + a[i:i+1]
		if s.none[opt] || s.takes[opt] || s.script[opt] {
			return opt, a[i+1:], i+1 < len(a)
		}
	}
	return a, "", false
}

// shellScript is the command line of a shell's arguments, "" for none.
func shellScript(args []string) string {
	given := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		value, long := strings.CutPrefix(a, "--command=") // fish's
		switch {
		case long:
			return value
		case strings.HasPrefix(a, vanishing):
		case a == "--command":
			given = true
		case a == "--" || a == "-":
			i++
			if given && i < len(args) {
				return args[i]
			}
			return ""
		case a == "--rcfile" || a == "--init-file":
			i++
		case strings.HasPrefix(a, "--"):
		case strings.HasPrefix(a, "-") || strings.HasPrefix(a, "+"):
			given = given || a[0] == '-' && strings.Contains(a, "c")
			if strings.HasSuffix(a, "o") || strings.HasSuffix(a, "O") { // -o pipefail
				i++
			}
		case given:
			return a
		default:
			return ""
		}
	}
	return ""
}
