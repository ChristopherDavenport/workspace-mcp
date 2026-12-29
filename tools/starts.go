package tools

import (
	"errors"
	"path"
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
	"coproc":  {},
	"time":    {takes: set("-f", "--format", "-o", "--output")},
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

// asTyped is s without the marks a reading puts in words.
func asTyped(s string) string {
	return strings.NewReplacer(cr, "\r", vanishing, "").Replace(s)
}

// script notes the commands of src, a command line given as an argument.
// One that is not read as bash, as another shell's may not be, is its
// lines as they stand, like those of a here-document.
func (r *reading) script(src string) error {
	if src == "" {
		return nil
	}
	src = asTyped(src)
	in := reading{size: r.size}
	err := in.read(src)
	r.size = in.size
	if errors.Is(err, errTooMuch) {
		return err
	}
	found := append(in.cmds, in.implied...)
	if err != nil {
		found = strings.Split(src, "\n")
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

// stage notes what the stage st of a line in the safe subset implies, and
// returns the reads of files that comes to, which plain cat .env has too.
func (r *reading) stage(an *Analyzer, st StageCheck) (reads []agenttool.FactCall, err error) {
	if r.seen == nil {
		r.seen = map[string]bool{}
	}
	r.seen[st.Match], r.told = true, nil // told in another directory maybe
	from := len(r.implied)
	if err := r.imply(st.Words); err != nil {
		return nil, err
	}
	for _, cmd := range r.implied[from:] {
		var words []word
		args := strings.Fields(cmd)
		for _, w := range args {
			words = append(words, word{text: w})
		}
		_, ok, _, names := an.stageFirst(words, st.cwd)
		if _, reader := fileCmds[args[0]]; reader && !ok {
			// The plain command would ask for want of a check; here any
			// argument may be a file.
			names = an.rels(st.cwd, args[1:])
		}
		for _, name := range names {
			c := mkCall("read", "path", name, cmd+"  [reads "+name+"]")
			c.Implied = true
			reads = append(reads, c)
		}
	}
	return reads, nil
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
