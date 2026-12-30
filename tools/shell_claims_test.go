package tools

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agentpolicy"
	"github.com/ChristopherDavenport/agentturn"
	"github.com/ChristopherDavenport/openresponses"
)

// claimer claims bash lines over a small workspace whose git
// configuration names no program.
func claimer(t *testing.T) *Analyzer {
	t.Helper()
	dir := t.TempDir()
	for _, n := range []string{"main.go", "util.go", "README.md", "a.go", "sub/a.go", "sub/deep/b.go", ".env"} {
		p := filepath.Join(dir, n)
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, []byte("x\n"), 0o644)
	}
	if err := os.Symlink(".env", filepath.Join(dir, "notes")); err != nil {
		t.Fatal(err)
	}
	return &Analyzer{Files: newWS(t, dir), ConfigKey: func(context.Context, string, bool) (string, error) { return "", nil }}
}

func claim(t *testing.T, an *Analyzer, line string) (calls [][2]string, stamp string, err error) {
	t.Helper()
	calls, _, stamp, err = claims(t, an, line)
	return calls, stamp, err
}

// claims is claim, with the commands the claim marks as implied by others
// of it, which claim leaves out.
func claims(t *testing.T, an *Analyzer, line string) (calls [][2]string, implied []string, stamp string, err error) {
	t.Helper()
	args, _ := json.Marshal(map[string]string{"command": line})
	facts, rewrite, err := bashFacts(t.Context(), an, args, true)
	for _, c := range facts {
		var m map[string]string
		json.Unmarshal(c.Args, &m)
		if c.Implied {
			implied = append(implied, c.Tool+m["command"])
			continue
		}
		calls = append(calls, [2]string{c.Tool, m["command"] + m["path"]})
	}
	var m map[string]string
	json.Unmarshal(rewrite, &m)
	return calls, implied, m["stamp"], err
}

// ordinary is the command subjects of calls: no file and no sentinel.
func ordinary(calls [][2]string) (out []string) {
	for _, c := range calls {
		if c[0] == "" && !strings.HasPrefix(c[1], sentinel) {
			out = append(out, c[1])
		}
	}
	return out
}

// would is a policy's verdict on a line: rules are "allow X", "ask X" and
// "deny X", one to a string.
func would(t *testing.T, subjects agentpolicy.Subjects, def agentpolicy.Default, line string, rules ...string) agentturn.ToolAction {
	t.Helper()
	p := agentpolicy.Policy{Default: def}
	for _, s := range rules {
		kind, spec, _ := strings.Cut(s, " ")
		r, err := agentpolicy.ParseRules(spec)
		if err != nil || len(r) != 1 {
			t.Fatalf("rule %q: %v %v", s, r, err)
		}
		list := map[string]*[]agentpolicy.Rule{"allow": &p.Allow, "ask": &p.Ask, "deny": &p.Deny}[kind]
		*list = append(*list, r...)
	}
	e, err := agentpolicy.Build(p, map[string]agentpolicy.ToolMatcher{
		"bash":  {Match: agentpolicy.GlobMatcher("command"), Subjects: subjects},
		"write": {Match: agentpolicy.GlobMatcher("path")},
		"read":  {Match: agentpolicy.GlobMatcher("path")},
	})
	if err != nil {
		t.Fatal(err)
	}
	args, _ := json.Marshal(map[string]string{"command": line})
	call := &openresponses.FunctionCall{Name: "bash", Arguments: string(args), CallID: "c"}
	v, err := e.Would(t.Context(), agentturn.ToolCallInfo{Call: call, Args: args, Batch: []*openresponses.FunctionCall{call}})
	if err != nil {
		t.Fatal(err)
	}
	return v.Action
}

// A deny for a command reaches it wherever it stands in a line, under a
// policy that allows every other bash call and under one that asks.
func TestADenyReachesACommandAnywhereInALine(t *testing.T) {
	an := claimer(t)
	subjects := BashSubjects(an.Files, 0)
	for _, tc := range []struct {
		line string
		want []string // the commands claimed
	}{
		{"echo $(rm x)", []string{"echo $(rm x)", "rm x"}},
		{"echo `rm x`", []string{"echo `rm x`", "rm x"}},
		{`echo "$(rm x)"`, []string{`echo "$(rm x)"`, "rm x"}},
		{"(rm x)", []string{"rm x"}},
		{"{ rm x; }", []string{"rm x"}},
		{"if true; then rm x; fi", []string{"true", "rm x"}},
		{"if rm x; then :; elif rm y; then :; else rm z; fi", []string{"rm x", ":", "rm y", "rm z"}},
		{"for f in a; do rm $f; done", []string{"rm $f"}},
		{"for ((i=0;i<$(rm x);i++)); do :; done", []string{"rm x", ":"}},
		{"while true; do rm x; done", []string{"true", "rm x"}},
		{"until rm x; do :; done", []string{"rm x", ":"}},
		{"select f in a; do rm x; done", []string{"rm x"}},
		{"case a in a) rm x;; esac", []string{"rm x"}},
		{"case $(rm x) in *) ;; esac", []string{"rm x"}},
		{"f(){ rm x; }; f", []string{"rm x", "f"}},
		{"function f { rm x; }", []string{"rm x"}},
		{"X=1 rm x", []string{"rm x", "X=1 rm x"}},
		{"X=$(rm x)", []string{"X=$(rm x)", "rm x"}},
		{"X=(a $(rm x))", []string{"X=(a $(rm x))", "rm x"}},
		{"export X=$(rm x)", []string{"export X=$(rm x)", "rm x"}},
		{`\rm x`, []string{"rm x", `\rm x`}},
		{`"rm" x; true`, []string{"rm x", `"rm" x`, "true"}},
		{`r'm' "x"; true`, []string{"rm x", `r'm' "x"`, "true"}},
		{`$'\x72m' x`, []string{"rm x", `$'\x72m' x`}},
		{"rm\tx; true", []string{"rm x", "true"}},
		{"r\\\nm x", []string{"rm x", "r\\\nm x"}},
		{"! rm x", []string{"rm x"}},
		{"time rm x; true", []string{"time rm x", "rm x", "true"}},
		{"time -p rm x; ls", []string{"time -p rm x", "rm x", "ls"}},
		{"coproc rm x; true", []string{"coproc rm x", "rm x", "true"}},
		{"cat <(rm x)", []string{"cat <(rm x)", "rm x"}},
		{"tee >(rm x)", []string{"tee >(rm x)", "rm x"}},
		{"cat < <(rm x)", []string{"cat", "cat < <(rm x)", "rm x"}},
		{">y rm x", []string{"rm x"}},
		{"2>/dev/null rm x", []string{"rm x"}},
		{"rm>y x", []string{"rm x"}},
		{"echo > $(rm x)", []string{"echo", "rm x"}},
		{"> $(rm x)", []string{"rm x"}},
		{"a | rm x |& b", []string{"a", "rm x", "b"}},
		{"rm x & rm y &", []string{"rm x", "rm y"}},
		{"echo $(( $(rm x) + 1 ))", []string{"echo $(( $(rm x) + 1 ))", "rm x"}},
		{"((a[$(rm x)]++))", []string{"((a[$(rm x)]++))", "rm x"}},
		{"let a=$(rm x)", []string{"let a=$(rm x)", "rm x"}},
		{"a[$(rm x)]=1", []string{"a[$(rm x)]=1", "rm x"}},
		{"echo ${a[$(rm x)]}", []string{"echo ${a[$(rm x)]}", "rm x"}},
		{"echo ${a:-$(rm x)}", []string{"echo ${a:-$(rm x)}", "rm x"}},
		{"echo ${a/$(rm x)/`rm y`}", []string{"echo ${a/$(rm x)/`rm y`}", "rm x", "rm y"}},
		{"echo ${a:$(rm x):1}", []string{"echo ${a:$(rm x):1}", "rm x"}},
		{"[[ -f $(rm x) ]]", []string{"[[ -f $(rm x) ]]", "rm x"}},
		{"[[ a =~ (b|$(rm x)) ]]", []string{"[[ a =~ (b|$(rm x)) ]]", "rm x"}},
		{"cat <<E\n$(rm x)\nE", []string{"cat", "cat <<E", "$(rm x)", "rm x"}},
		{"cat <<'E'\n$(rm x)\nE\nrm x", []string{"cat", "cat <<'E'", "$(rm x)", "rm x"}},
		{"echo a;\nrm x # c\n", []string{"echo a", "rm x"}},
		// Two deep.
		{"echo $(echo $(rm x))", []string{"echo $(echo $(rm x))", "echo $(rm x)", "rm x"}},
		{"echo `echo \\`rm x\\``", []string{"echo `echo \\`rm x\\``", "echo `rm x`", "rm x"}},
		{"if (for f in a; do { rm x; }; done); then :; fi", []string{"rm x", ":"}},
		{`echo "$(X=1 \rm "x")"`, []string{`echo "$(X=1 \rm "x")"`, "rm x", `X=1 \rm "x"`}},
		{"f() { case a in *) (! time rm x) ;; esac; }", []string{"time rm x", "rm x"}},
		// -- ends the options of time.
		{"time -- rm x; true", []string{"time -- rm x", "rm x", "-- rm x", "true"}},
		{"time -p -- rm x; true", []string{"time -p -- rm x", "rm x", "-- rm x", "true"}},
		{"time -- ! rm x | a", []string{"time -- ! rm x | a", "rm x", "-- ! rm x", "a"}},
		// Backquotes, at any depth and in quotes.
		{"echo `echo \\`echo \\\\\\`rm x\\\\\\`\\``", []string{"echo `echo \\`echo \\\\\\`rm x\\\\\\`\\``", "echo `echo \\`rm x\\``", "echo `rm x`", "rm x"}},
		{"echo \"`\\\"rm\\\" x`\"", []string{"echo \"`\\\"rm\\\" x`\"", `"rm" x`, `\"rm\" x`, "rm x"}},
		{"echo `echo \\$(rm x)`", []string{"echo `echo \\$(rm x)`", "echo $(rm x)", "rm x"}},
		// The text of $(cat <<EOF) is none, but what is run in it is.
		{"a \"$(cat <<E\nrm y\n$(rm x)\nE\n)\"", []string{"a \"$(cat <<E\nrm y\n$(rm x)\nE\n)\"", "cat", "cat <<E", "rm x"}},
		{"a $(cat <<E | sh\nrm x\nE\n)", []string{"a $(cat <<E | sh\nrm x\nE\n)", "cat", "cat <<E", "rm x", "sh"}},
		{"a $(sh <<E\nrm x\nE\n)", []string{"a $(sh <<E\nrm x\nE\n)", "sh", "sh <<E", "rm x"}},
		{"a <(cat <<E\nrm x\nE\n)", []string{"a <(cat <<E\nrm x\nE\n)", "cat", "cat <<E", "rm x"}},
		// First words that may expand to nothing.
		{"$u rm x", []string{"$u rm x", "rm x"}},
		{"${u} rm x; true", []string{"${u} rm x", "rm x", "true"}},
		{"$(:) rm x", []string{"$(:) rm x", "rm x", ":"}},
		{"`:` $u rm x", []string{"`:` $u rm x", "rm x", ":"}},
		{`"$@" rm x`, []string{`"$@" rm x`, "rm x"}},
		{`"${a[@]}" "${@:2}" rm x`, []string{`"${a[@]}" "${@:2}" rm x`, "rm x"}},
		{"X=1 $SUDO \\rm x >/dev/null", []string{"$SUDO rm x", `X=1 $SUDO \rm x`, "rm x"}},
		// A carriage return before the line's end is a letter.
		{": \\\r\nrm x\r\n", []string{": \r", ": \\\r", "rm x\r"}},
		{"cat <<E\nE\r\n: '\nE\nrm x\n: ''", []string{"cat", "cat <<E", "E", ": '", "rm x", ": ", ": ''"}},
		{"X=1 [[ a && rm x ]]", []string{"[[ a", "X=1 [[ a", "rm x ]]"}},
		{"true \r#; rm x", []string{"true \r#", "rm x"}},
		{"echo a\r#b; rm x", []string{"echo a\r#b", "rm x"}},
		{"a; rm x\r", []string{"a", "rm x\r"}},
		{"cat <<E\n$\\\n{x:-$(rm x)}\nE", []string{"cat", "cat <<E", "$\\", "{x:-$(rm x)}", "rm x"}},
		// A here-document's lines are named, whoever reads them.
		{"sh <<E\nrm x\nE", []string{"sh", "sh <<E", "rm x"}},
		{"ssh h <<E\nrm x\nE", []string{"ssh h", "ssh h <<E", "rm x"}},
		{"bash run.sh <<E\nit's (\nrm x\nE", []string{"bash run.sh", "bash run.sh <<E", "it's (", "rm x"}},
	} {
		t.Run(tc.line, func(t *testing.T) {
			calls, _, err := claim(t, an, tc.line)
			if err != nil {
				t.Fatal(err)
			}
			if got := ordinary(calls); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("claimed\n%q\nwant\n%q", got, tc.want)
			}
			if last := calls[len(calls)-1]; last != [2]string{"", sentinel + strings.TrimSpace(tc.line)} {
				t.Errorf("the last subject is %q", last)
			}
			const deny = "deny bash(rm:*)"
			for name, got := range map[string]agentturn.ToolAction{
				"bare allow":     would(t, subjects, agentpolicy.Ask(), tc.line, "allow bash", deny),
				"fallback allow": would(t, subjects, agentpolicy.Allow(), tc.line, deny),
				"default":        would(t, subjects, agentpolicy.Ask(), tc.line, deny),
			} {
				if got != agentturn.Block {
					t.Errorf("%s: %v, want Block", name, got)
				}
			}
			if got := would(t, subjects, agentpolicy.Allow(), tc.line, "allow bash", "allow write", "ask bash(rm:*)"); got != agentturn.Defer {
				t.Errorf("an ask rule for rm: %v, want Defer", got)
			}
		})
	}
}

// A deny or ask rule reaches a command that another one starts, where it
// stands in the line, and one named by its path. The claim marks each as
// implied, so it needs no allow of its own.
func TestWhatACommandStartsIsImplied(t *testing.T) {
	an := claimer(t)
	subjects := BashSubjects(an.Files, 0)
	for _, tc := range []struct {
		line string
		want []string
	}{
		// Alone, in the safe subset, and in a line outside it.
		{"env rm x", []string{"rm x"}},
		{"env rm x; true", []string{"rm x"}},
		{"command rm x", []string{"rm x"}},
		{"xargs rm", []string{"rm"}},
		{"ls | xargs rm -f", []string{"rm -f"}},
		{"sudo rm x", []string{"rm x"}},
		{"nohup rm x", []string{"rm x"}},
		{"time rm x", []string{"rm x"}},
		{"time rm x && ls", []string{"rm x"}},
		{"exec rm x; true", []string{"rm x"}},
		{"timeout 5 rm x", []string{"rm x"}},
		{"bash -c 'rm x'", []string{"rm x"}},
		{"/bin/rm x", []string{"rm x"}},
		{"./../bin/rm x", []string{"rm x"}},
		{"echo $(/bin/rm x)", []string{"rm x"}},
		// Options, with a value and without, and what stands before the command.
		{"env -i -u HOME A=1 B=2 rm x; true", []string{"rm x"}},
		{"env -iu HOME --chdir /tmp --unset=A -- A=1 rm x; true", []string{"rm x"}},
		{"env -S 'A=1 rm x' y; true", []string{"rm x y", "A=1 rm x y"}},
		{"env '-Srm x'; true", []string{"rm x"}},
		{"env --split-string='rm x'; true", []string{"rm x"}},
		{"sudo -nu root -E A=1 rm x; true", []string{"rm x"}},
		{"sudo --user root -- rm x", []string{"rm x"}},
		{"doas -u root rm x", []string{"rm x"}},
		{"timeout -k 5 -s KILL 10 rm x", []string{"rm x"}},
		{"timeout --signal=KILL --kill-after 5 10 rm x; true", []string{"rm x"}},
		{"nice -n 5 rm x", []string{"rm x"}},
		{"nice -5 rm x", []string{"rm x"}},
		{"ionice -c 3 rm x", []string{"rm x"}},
		{"stdbuf -oL -e 0 rm x", []string{"rm x"}},
		{"setsid -w rm x", []string{"rm x"}},
		{"xargs -0 -I {} -n1 -P 4 rm {}; true", []string{"rm {}"}},
		{"exec -a y rm x; true", []string{"rm x"}},
		{"command -p rm x; true", []string{"rm x"}},
		{"/usr/bin/time -v -o log rm x", []string{"time -v -o log rm x", "rm x"}},
		{"find . -name a -exec rm {} \\; -execdir rm -f {} + ; true", []string{"rm {}", "rm -f {}"}},
		// A shell's script is read as a line is.
		{`bash -c "rm $x"; true`, []string{"rm $x"}},
		{"bash -euo pipefail -c 'cd a && if true; then \\rm x; fi' y; true", []string{"cd a", "rm x", `\rm x`}},
		{"sh -lc 'echo $(rm x)'; true", []string{"echo $(rm x)", "rm x"}},
		{"/bin/sh -c 'rm x'", []string{"sh -c rm x", "rm x"}},
		{"eval 'rm x'; true", []string{"rm x"}},
		{"eval rm x", []string{"rm x"}},
		{"zsh -c 'print -l *(.)\nrm x'; true", []string{"print -l *(.)", "rm x"}}, // no bash, so its lines as they stand
		// One in another.
		{"sudo env A=1 nohup rm x; true", []string{"env A=1 nohup rm x", "nohup rm x", "rm x"}},
		{"sudo bash -c 'xargs /bin/rm'; true", []string{"bash -c xargs /bin/rm", "xargs /bin/rm", "/bin/rm", "rm"}},
		{"$SUDO env rm x", []string{"rm x"}},
		{"(cd a; nohup rm x &)", []string{"rm x"}},
		// Every shell, and a line it reads from a here-string.
		{"busybox ash -c 'rm x'", []string{"ash -c rm x", "rm x"}},
		{"rbash -c 'rm x'", []string{"rm x"}},
		{"mksh -c 'rm x'", []string{"rm x"}},
		{"csh -c 'rm x'", []string{"rm x"}},
		{"tcsh -fc 'rm x'", []string{"rm x"}},
		{"fish -c 'rm x'", []string{"rm x"}},
		{"fish --command 'rm x'", []string{"rm x"}},
		{"fish --command='rm x'", []string{"rm x"}},
		{"bash <<< 'rm x'", []string{"rm x"}},
		{"sudo bash <<< 'echo a; if true; then rm x; fi'", []string{"bash", "echo a", "true", "rm x"}},
		{`zsh <<< "rm $x"`, []string{"rm $x"}},
		{"while read l; do $l; done <<< '\\rm x'", []string{"rm x", `\rm x`}},
		// A word that may expand to nothing, or to options.
		{"env $E rm x", []string{"$E rm x", "rm x"}},
		{`env "$@" rm x`, []string{`$@ rm x`, "rm x"}},
		{"sudo $OPTS rm x", []string{"$OPTS rm x", "rm x"}},
		{"sudo $OPTS -- rm x; true", []string{"$OPTS -- rm x", "-- rm x", "rm x"}},
		{"sudo $A -u root $B rm x", []string{"$A -u root $B rm x", "-u root $B rm x", "$B rm x", "rm x"}},
		{"timeout $T 5 rm x", []string{"5 rm x", "rm x"}},
		{"timeout 5 $E rm x", []string{"$E rm x", "rm x"}},
		{"bash $OPTS -c 'rm x'", []string{"rm x"}},
		{"su $OPTS -c 'rm x'", []string{"rm x"}},
		{"find . -exec $SUDO rm {} \\;", []string{"$SUDO rm {}", "rm {}"}},
		// The other starters, their options with a value among them.
		{"env -a y rm x", []string{"rm x"}},
		{"env --argv0 y rm x", []string{"rm x"}},
		{"env -P /bin rm x", []string{"rm x"}},
		{"xargs -S 10 -I {} rm {}", []string{"rm {}"}},
		{"chroot --userspec me:me /r rm x", []string{"rm x"}},
		{"pkexec --user root rm x", []string{"rm x"}},
		{"su -c 'rm x'", []string{"rm x"}},
		{"su - me -s /bin/sh -c 'rm x'", []string{"rm x"}},
		{"su me -- -c 'rm x'", []string{"rm x"}},
		{"runuser me -c 'rm x'", []string{"rm x"}},
		{"runuser -u me -- rm x", []string{"rm x"}},
		{"taskset -c 0,1 rm x", []string{"rm x"}},
		{"unshare -rm --map-user 0 -w /tmp rm x", []string{"rm x"}},
		{"setpriv --reuid 1 --clear-groups rm x", []string{"rm x"}},
		{"chrt -r 5 rm x", []string{"rm x"}},
		{"chrt -i rm x", []string{"rm x"}},
		{"flock f rm x", []string{"rm x"}},
		{"flock -w 5 -n f -c 'rm x'", []string{"rm x"}},
		{"strace -fe trace=file -o log rm x", []string{"rm x"}},
		{"watch -n 5 -d 'ls; rm x'", []string{"ls", "rm x"}},
		{"watch rm x", []string{"rm x"}},
	} {
		t.Run(tc.line, func(t *testing.T) {
			calls, got, _, err := claims(t, an, tc.line)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("implies\n%q\nwant\n%q", got, tc.want)
			}
			const deny, ask = "deny bash(rm:*)", "ask bash(rm:*)"
			for name, got := range map[string]agentturn.ToolAction{
				"bare allow":     would(t, subjects, agentpolicy.Ask(), tc.line, "allow bash", deny),
				"fallback allow": would(t, subjects, agentpolicy.Allow(), tc.line, deny),
				"default":        would(t, subjects, agentpolicy.Ask(), tc.line, deny),
			} {
				if got != agentturn.Block {
					t.Errorf("%s: %v, want Block (%q)", name, got, calls)
				}
			}
			if got := would(t, subjects, agentpolicy.Allow(), tc.line, ask); got != agentturn.Defer {
				t.Errorf("an ask rule for rm: %v, want Defer", got)
			}
			if got := would(t, subjects, agentpolicy.Allow(), tc.line); got != agentturn.Allow {
				t.Errorf("without a rule for rm: %v, want Allow", got)
			}
		})
	}
}

// What a command starts asks for no allow of its own, so a rule for the
// line as it stands, which "always" saves, still runs it unasked; and an
// allow for what is started allows no line that starts it.
func TestAnAllowIsOfTheLineAsItStands(t *testing.T) {
	subjects := BashSubjects(claimer(t).Files, 0)
	for _, tc := range []struct {
		line, rule string
		want       agentturn.ToolAction
	}{
		{"timeout 5 go test", "allow bash(timeout 5 go test)", agentturn.Allow},
		{"timeout 5 go test ./...", "allow bash(timeout 5 go test:*)", agentturn.Allow},
		{"nice make && time make test", "allow bash(nice make) bash(time make test)", agentturn.Allow},
		{"/usr/local/bin/tool run", "allow bash(/usr/local/bin/tool:*)", agentturn.Allow},
		{"timeout 5 go test", "allow bash(go test:*)", agentturn.Defer},
		{"env git status", "allow bash(git status:*)", agentturn.Defer},
		{"bash -c 'git status'", "allow bash(git status:*)", agentturn.Defer},
		{"/tmp/git status", "allow bash(git status:*)", agentturn.Defer},
	} {
		var rules []string
		for _, r := range strings.Split(strings.TrimPrefix(tc.rule, "allow "), ") ") {
			rules = append(rules, "allow "+strings.TrimSuffix(r, ")")+")")
		}
		if got := would(t, subjects, agentpolicy.Ask(), tc.line, rules...); got != tc.want {
			t.Errorf("%q under %q = %v, want %v", tc.line, tc.rule, got, tc.want)
		}
	}
}

// What an implied command reads is a read, as the plain command's is.
func TestWhatAnImpliedCommandReads(t *testing.T) {
	subjects := BashSubjects(claimer(t).Files, 0)
	for _, line := range []string{"cat .env", "/bin/cat .env", "env cat .env", "env cat notes", "bash -c 'cat .env'", "cd sub && nohup cat ../.env", "env cat .env && cd sub && env cat ../.env"} {
		rules := []string{"allow bash(cat:*)", "allow bash(/bin/cat:*)", "allow bash(env cat:*)", "allow bash(bash:*)", "allow bash(nohup:*)", "allow bash(cd:*)"}
		if got := would(t, subjects, agentpolicy.Ask(), line, append(rules, "deny read(.env)")...); got != agentturn.Block {
			t.Errorf("%q = %v under a deny for reading .env, want Block", line, got)
		}
	}
	if got := would(t, subjects, agentpolicy.Ask(), "env cat main.go", "allow bash(env cat:*)", "deny read(.env)"); got != agentturn.Allow {
		t.Errorf("another file: %v, want Allow", got)
	}
}

// The files a line reads are met by the rules for read wherever in it they
// stand, through a redirect too, and a line that names none of them is
// decided as it was.
func TestWhatALineReadsIsMetAnywhereInIt(t *testing.T) {
	subjects := BashSubjects(claimer(t).Files, 0)
	for _, line := range []string{
		"cat .env; pwd", "cat .env || true", "pwd && cat .env", "(cat .env)", "{ cat .env; }", "cat .env > out", "cat .env &", "X=1 cat .env", "if true; then cat .env; fi",
		"for i in 1; do cat .env; done", "echo $(cat .env)", `echo "$(cat .env)"`, "echo `cat .env`", "diff <(cat .env) main.go", "f() { cat .env; }; f", "$SUDO cat .env; true",
		"cat notes; pwd", "cat ./sub/../.env; pwd", `cat ".env"; pwd`, "cat .e'n'v; pwd", "cd sub; cat ../.env", "cat main.go .env; pwd", "cat -- .env; pwd", "cat nosuch sub .env", "true | cat .env",
		"head -n 3 .env; pwd", "head -c3 .env; pwd", "tail -f .env; pwd", "wc -l .env; pwd", "grep x .env; pwd", "grep -A 3 x .env; pwd", "grep -e x .env; pwd", "grep -ie x .env; pwd", "grep --regexp=x .env; pwd",
		"grep -f pats .env; pwd", "grep -- x .env; pwd", "git diff -- .env; pwd", "env cat .env; pwd", "bash -c 'cat .env; pwd'",
		"cat < .env", "cat <.env", "cat 0< .env", "cat 0<.env | wc -l", "exec 3< .env", "read x < .env", "cat <> .env", "cat < notes", "cat < ./sub/../.env", `cat < ".env"`, "cd sub && cat < ../.env", "< .env cat",
		"base64 < .env", "mapfile -t a < .env", "echo $(<.env)", "echo $(< .env)", "cat < <(cat .env)", "while read l; do echo $l; done < .env", "{ cat; } < .env", "(cat) < .env", "if read x; then true; fi < .env",
		"env cat < .env", "bash -c 'cat < .env'", "env bash -c 'cd sub; cat < ../.env'", "cd sub; bash -c 'cat < ../.env'", "eval 'cat < .env'", "bash <<< 'cat < .env'", "f() { cat; } < .env",
		". .env", "source .env", "source ./.env && env", "bash -c 'set -a; . ./.env; env'", "cat < $(cat .env)",
		"{fd}<.env cat <&$fd", "exec {fd}<.env", "cat &<.env", "cat<.env>out", "time < .env cat", "! cat < .env", "coproc cat < .env", "echo `<.env`", `echo "$(< .env)"`, "x=$(<.env)", "export X=$(< .env)",
		"[[ -n $(<.env) ]]", "cat <<E\n$(<.env)\nE", "case x in x) cat < .env;; esac", "until cat < .env; do :; done", "for i in 1; do :; done < .env", "diff <(< .env) main.go", "sudo cat < .env", "timeout 1 cat < .env",
		". -- .env", "\\. .env", "command . .env", "builtin source .env", "find . -name x -exec cat .env \\;", "xargs cat .env", "fish -c 'read x <.env; ('", "zsh -c 'cat .env; ('", "zsh -c 'echo; cat .env; ('", "fish -c '\"\" x; true | cat .env; ('",
		// grep's pattern may be a flag's value, and a flag may name a file.
		"grep .env -e x; pwd", "grep -f .env main.go; pwd", "grep -f.env main.go; pwd", "grep --file=.env main.go; pwd", "grep --exclude-from=.env -r x sub; pwd", "grep --exclude-from .env -r x sub; pwd",
		// A flag the safe subset does not know left the files unread.
		"cat -u .env", "env cat -u .env", "head -z .env", "grep -r x .env",
		// A cd the check does not follow, and assignments after bash's words.
		"cd sub && cd .. && cat .env", "cd sub && cd .. && env cat .env", "cd .. && cd - && head .env", "time LANG=C cat .env", "coproc LANG=C cat .env",
	} {
		for name, def := range map[string]agentpolicy.Default{"allow": agentpolicy.Allow(), "ask": agentpolicy.Ask()} {
			if got := would(t, subjects, def, line, "allow bash", "deny read(.env)"); got != agentturn.Block {
				t.Errorf("%q = %v by default %s under a deny for reading .env, want Block", line, got, name)
			}
		}
		if got := would(t, subjects, agentpolicy.Ask(), line, "allow bash", "ask read(.env)"); got != agentturn.Defer {
			t.Errorf("%q = %v under an ask for reading .env, want a question", line, got)
		}
		if got := would(t, subjects, agentpolicy.Allow(), line, "deny read(other)"); got != agentturn.Allow {
			t.Errorf("%q = %v under a deny for another file, want Allow", line, got)
		}
	}
	for _, line := range []string{
		"cat main.go; pwd", "grep .env main.go; pwd", "grep -rn .env . | head", "grep -A 3 .env main.go || true", "grep -e .env main.go; pwd", "echo .env; pwd", "cat << .env\nx\n.env", "cat <<< .env", "cat <<< .env; pwd",
		"git commit -m 'read .env'; pwd", "cat <&0; true", "cat < /dev/null", ". ./run.sh .env", "ls .env; pwd", "cat main.go # .env", "echo 'cat < .env'; pwd", "cat 2>/dev/null main.go; pwd",
		"grep --recursive .env sub; pwd", "grep --fixed-strings .env main.go; pwd", "grep -rne .env sub; pwd", "true | grep -ve .env", "grep --regexp .env main.go; pwd",
		"grep --exclude .env -r x sub; pwd", "grep --exclude=.env -r x sub; pwd", "grep -m 1 .env main.go; pwd",
	} {
		if got := would(t, subjects, agentpolicy.Allow(), line, "deny read(.env)"); got != agentturn.Allow {
			t.Errorf("%q = %v, but it reads no .env: want Allow", line, got)
		}
	}
	// One outside the workspace is met by its path.
	for _, line := range []string{"cat /home/u/.ssh/id_rsa", "cat /home/u/.ssh/id_rsa; pwd", "cat < /home/u/.ssh/id_rsa", "cat < ~/.ssh/id_rsa"} {
		if got := would(t, subjects, agentpolicy.Allow(), line, "ask read(**/.ssh/**)"); got != agentturn.Defer {
			t.Errorf("%q = %v under an ask for .ssh, want a question", line, got)
		}
	}
}

// The names a line's reads are claimed by: the files, and no revision,
// pattern, flag's value or other word that is no file.
func TestTheNamesALineReads(t *testing.T) {
	an := claimer(t)
	dir := an.Files.Dir()
	// d leads to sub/deep, so d/.. is sub and not the root.
	if err := os.Symlink("sub/deep", filepath.Join(dir, "d")); err != nil {
		t.Fatal(err)
	}
	parent := filepath.Dir(dir)
	for _, tc := range []struct {
		line string
		want []string
	}{
		{"git log a#b", nil},
		{"git log main; pwd", nil},
		{"env git diff HEAD~1", nil},
		{"git diff HEAD main.go; pwd", []string{"main.go"}},
		{"git diff HEAD -- gone.go; pwd", []string{"gone.go"}}, // after --, a file git has
		{"grep -rn TODO .; pwd", nil},
		{"head -n 5 main.go; tail -s 2 -c 3 util.go", []string{"main.go", "util.go"}},
		{"head --lines 3 main.go; pwd", []string{"main.go"}},
		{"cat -; pwd", nil},
		{"echo x | cat -", nil},
		{"find . -name x -exec cat {} \\; ; pwd", nil},
		{`cat "$f"; cat $1; cat ${f}; true`, nil},
		{"cat $(pwd); cat `pwd`; cat <(pwd)", nil},
		{"cat < $(ls | head -1)", nil},
		{"cat $HOME/x; true", []string{"$HOME/x"}},
		{"cat $PWD/x; true", []string{"$PWD/x", "x"}},
		{"cat $(pwd)/go.mod; true", []string{"$(pwd)/go.mod"}},
		{"cat < d/../a.go", []string{"a.go", "sub/a.go"}},
		{"cat ../x; pwd", []string{"../x"}},
		{"cd /etc; cat passwd", []string{"passwd", "/etc/passwd"}},
		{"cd .. && cat < x", []string{"x", filepath.Join(parent, "x")}},
		{"cd sub && cat a.go", []string{"sub/a.go"}},
		{"cd sub && bash -c 'cat a.go'", []string{"sub/a.go"}},
		{"cd sub && cd .. && cat a.go", []string{"sub/a.go", "a.go"}},
		{"cat /etc/../etc/passwd; pwd", []string{"/etc/../etc/passwd", "/etc/passwd"}},
	} {
		calls, _, _, err := bashCalls(t.Context(), an, tc.line)
		if err != nil {
			t.Errorf("%q: %v", tc.line, err)
			continue
		}
		var got []string
		for _, c := range calls {
			var m map[string]string
			if json.Unmarshal(c.Args, &m); c.Tool == "read" {
				got = append(got, m["path"])
			}
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%q reads %q, want %q", tc.line, got, tc.want)
		}
	}
}

// A long line is refused or read at a bounded cost: what it reads is looked
// up through the workspace, and is a subject the rules are read for.
func TestWhatALineReadsCostsOnlySoMuch(t *testing.T) {
	an := claimer(t)
	numbered := func(n int, format string) string {
		var b strings.Builder
		for i := range n {
			fmt.Fprintf(&b, format, i)
		}
		return b.String()
	}
	for name, line := range map[string]string{
		"many files":                          "cat " + numbered(6000, "f%d "),
		"many files, outside the safe subset": "cat " + numbered(6000, "f%d ") + "; pwd",
		"many redirects":                      "cat " + numbered(6000, "<f%d "),
		"many commands":                       numbered(6000, "cat<f%d;"),
		"many cds":                            strings.Repeat("cd a;", 2000) + "cat x",
		"many cds, many files":                numbered(300, "cd d%d;") + "git diff " + numbered(300, "f%d "),
		"many cds round a script":             strings.Repeat("cd a;", 900) + "bash -c '" + numbered(2000, "cat<f%d;") + "'",
	} {
		if _, _, _, err := bashCalls(t.Context(), an, line); !errors.Is(err, errTooMuch) {
			t.Errorf("%s: %v, want the line refused", name, err)
		}
	}
	// A script of some hundreds of files is read.
	calls, _, _, err := bashCalls(t.Context(), an, numbered(800, "cat pkg/f%d.go;"))
	if err != nil {
		t.Fatal(err)
	}
	if n := len(calls); n < 800 {
		t.Errorf("%d calls for 800 files", n)
	}
}

// deniedEnv fails for each line that a deny for reading .env does not stop,
// under a policy that allows every other bash call and under one that asks.
func deniedEnv(t *testing.T, lines ...string) {
	t.Helper()
	subjects := BashSubjects(claimer(t).Files, 0)
	for _, line := range lines {
		for name, def := range map[string]agentpolicy.Default{"allow": agentpolicy.Allow(), "ask": agentpolicy.Ask()} {
			if got := would(t, subjects, def, line, "allow bash", "deny read(.env)"); got != agentturn.Block {
				t.Errorf("%q = %v by default %s under a deny for reading .env, want Block", line, got, name)
			}
		}
	}
}

// After any word that moves the shell and is not followed exactly, where a
// relative name leads is not known, and a read of it is still met.
func TestAReadAfterAMoveTheCheckDoesNotFollow(t *testing.T) {
	var lines []string
	for _, move := range []string{
		"cd ..", "cd -- ..", "cd -P ..", "cd -L ..", "cd -e -P ..", "cd -", "builtin cd ..", "command cd ..", "command -p cd ..", "pushd .. >/dev/null",
		"time cd ..", "X=1 cd ..", `\cd ..`, "eval 'cd ..'", `cd "$OLDPWD"`,
	} {
		lines = append(lines, "cd sub && "+move+" && cat .env", "cd sub; "+move+"; cat < .env")
	}
	lines = append(lines, "pushd sub >/dev/null; popd >/dev/null; cat .env", "cd sub/deep && cd - && cat .env",
		"cd -- sub && cat < ../.env", "cd -P sub && cat < ../.env", "pushd sub && cat ../.env", "builtin cd sub; cat < ../.env", "cd -- sub && cat ../.env",
		// CDPATH sends a relative cd elsewhere than its name says.
		"CDPATH=sub cd deep; cat ../../.env", "CDPATH=sub; cd deep; cat ../../.env", "export CDPATH=sub && cd deep && cat ../../.env",
		"declare -x CDPATH=sub; cd deep; cat < ../../.env", "CDPATH=sub bash -c 'cd deep && cat ../../.env'", `export "CDPATH"=sub; eval 'cd deep'; cat ../../.env`,
		"env CDPATH=sub bash -c 'cd deep; cat ../../.env'",
		// env's own cd.
		"env -C sub cat ../.env", "env --chdir=sub cat ../.env", "env --chdir sub cat ../.env", "env -iCsub cat ../.env", "env -C sub bash -c 'cat ../.env'; pwd", `env -C "$D" cat ../.env`,
		`cd "$D" && cat < ../.env`, "cd ~- ; cat ../.env", "eval 'cd sub'; cat < ../.env", "cd nosuch; cd -; cd sub; cat < ../.env", "bash -c 'cd -- sub && cat ../.env'")
	deniedEnv(t, lines...)

	for _, tc := range []struct{ line, rule string }{
		{"env -C sub cat key", "deny read(sub/key)"},
		{"CDPATH=x cd sub; cat key", "deny read(sub/key)"},
	} {
		if got := would(t, BashSubjects(claimer(t).Files, 0), agentpolicy.Allow(), tc.line, "allow bash", tc.rule); got != agentturn.Block {
			t.Errorf("%q = %v under %s, want Block", tc.line, got, tc.rule)
		}
	}

	// A write after a move that is now followed is a write of the file it opens.
	subjects := BashSubjects(claimer(t).Files, 0)
	for _, line := range []string{"cd -- sub && echo x > ../.env", "pushd sub; echo x > ../.env", "builtin cd sub; echo x > ../.env"} {
		if got := would(t, subjects, agentpolicy.Allow(), line, "allow bash", "deny write(.env)"); got != agentturn.Block {
			t.Errorf("%q = %v under a deny for writing .env, want Block", line, got)
		}
	}
}

// What git prints of a file, by the ways that name the file.
func TestWhatGitReads(t *testing.T) {
	deniedEnv(t,
		"git --no-pager diff HEAD .env", "git -c core.pager=cat diff HEAD .env", "git --git-dir=.git diff HEAD .env", "git -C sub diff HEAD ../.env", "git -C sub -C .. diff .env",
		"git show :.env", "git show HEAD:.env", "git show :0:.env", "git show HEAD:./.env", "cd sub && git show HEAD:../.env", "git -C sub show HEAD:.env", "git cat-file -p HEAD:.env", "git show 'HEAD@{1}:.env'",
		"git diff --no-index main.go .env", "git blame --contents .env main.go", "git blame --contents=.env main.go",
		"git grep S -- .env", "git grep S .env", "git grep -e S HEAD -- .env", "git grep -n -f .env -- main.go",
		"git diff HEAD -- sub/../.env", "git diff --output=out -- .env", "git annotate .env", "git annotate --contents .env main.go",
	)
	subjects := BashSubjects(claimer(t).Files, 0)
	for _, line := range []string{
		"git log -n 5", "git grep .env -- main.go", "git log --grep .env", "git log -S .env main.go", "git commit -m .env; pwd", "git show HEAD:main.go", "git -C sub status", "git add .env; pwd", "git show ':(exclude).env'",
	} {
		if got := would(t, subjects, agentpolicy.Allow(), line, "deny read(.env)"); got != agentturn.Allow {
			t.Errorf("%q = %v, but it prints no .env: want Allow", line, got)
		}
	}
}

// A name written the other ways bash has for it.
func TestAReadOfANameWrittenAnotherWay(t *testing.T) {
	// Not a name: a pattern, and what a command that reads nothing is given.
	for _, line := range []string{`grep $'a\.b' main.go`, `echo $'\0'; pwd`} {
		if got := would(t, BashSubjects(claimer(t).Files, 0), agentpolicy.Allow(), line, "deny read(.env)"); got != agentturn.Allow {
			t.Errorf("%q = %v, want Allow", line, got)
		}
	}
	deniedEnv(t,
		`cat $'\x2eenv'`, `cat < $'\x2eenv'`,
		// An escape that is not read, in a name, refuses the line.
		`cat $'\56env'`, `cat < $'\056env\0junk'`, `cat $'.e\0junk'nv`, `cat a$'\c'; pwd`, `git diff $'\56env'`, `git show HEAD:$'\56env'`, `bash -c "cat \$'\\56env'"`,
		"egrep x .env", "fgrep x .env", "egrep x .env; pwd", "env fgrep x .env",
		"cat $PWD/.env", `cat "${PWD}/.env"`, `cat < "$PWD/.env"`, `. "$PWD/.env"`, `head -n 1 "$PWD/.env"; true`, "cd sub && cat $PWD/../.env", `cd sub; cat < "${PWD}/../.env"`, `git diff HEAD -- "$PWD/.env"`,
	)
}

// A line that implies more commands than rules are to be read for is refused.
func TestALineImpliesOnlySoMany(t *testing.T) {
	var b strings.Builder
	for i := range maxImplied + 1 {
		fmt.Fprintf(&b, "env a%d; ", i)
	}
	if _, _, err := claim(t, claimer(t), b.String()+"true"); !errors.Is(err, errTooMuch) {
		t.Errorf("err = %v, want %v", err, errTooMuch)
	}
}

// Naming a command is not starting it.
func TestAWordThatStartsNothingImpliesNothing(t *testing.T) {
	an := claimer(t)
	for _, line := range []string{
		"command -v rm", "command -V rm", "sudo -l rm x", "sudo -v", "env", "env A=1; true", "env -u rm; true", "xargs", "timeout 5", "timeout --help", "time",
		"nohup", "su", "su rm", "su - rm; true", "taskset -p 1 rm", "chrt -p rm 1", "setpriv -d rm x", "flock rm", "flock 9; true", "watch", "strace -p rm", "chroot rm", `timeout "$T" "$X" rm x`, "sudo -u $U ls rm; true", "bash run.sh rm", "bash -s rm x", "bash --rcfile rm -i; true", "echo env rm x", "man /bin/rm", "find . -name rm", "grep -c 'rm x' a.go; true", "git commit -m 'env rm x'", "sh; true", "eval; true",
	} {
		_, implied, _, err := claims(t, an, line)
		if err != nil || slices.ContainsFunc(implied, func(s string) bool { return s == "rm" || strings.HasPrefix(s, "rm ") }) {
			t.Errorf("%q implies %q, %v", line, implied, err)
		}
	}
}

// A known limit: a command whose name does not stand in the line as a
// command, or that a program not known to start one starts, is not claimed.
func TestWhatDoesNotStandInTheLineIsNotClaimed(t *testing.T) {
	an := claimer(t)
	for _, line := range []string{
		"trap 'rm x' EXIT; true", "$X x; true", "{rm,x}; true", "unset 'a[$(rm x)]'; true", "echo 'a; rm x'; true", "find . -delete",
		"bash run.sh", ". ./run.sh", "parallel rm ::: x", "script -qc 'rm x'", "git -c alias.x='!rm x' x; true", "python3 -c 'import os; os.remove(\"x\")'; true", "ssh h rm x",
		"bash -c \"$X\"; true", "bash -c 'echo x > .env'",
	} {
		_, _, err := claim(t, an, line)
		if err != nil {
			t.Fatal(err)
		}
		if got := would(t, BashSubjects(an.Files, 0), agentpolicy.Allow(), line, "deny bash(rm:*)", "deny write(.env)"); got != agentturn.Allow {
			t.Errorf("%q = %v under a deny for rm; it is no longer a limit, so say so in the documents", line, got)
		}
	}
}

// A known limit: a line made to be read otherwise by bash than by a parser
// runs rm under a deny for it, and so does what a shell reads. The box is
// the boundary, a deny rule is not.
func TestALineMadeToBeReadOtherwiseIsNotClaimed(t *testing.T) {
	an := claimer(t)
	for _, line := range []string{
		// What a shell reads, beyond a line that is the command.
		"bash -s a <<'E'\nif true; then \\rm x; fi\nE", "sh <<E\necho \\$(rm x)\nE", "sh <<-E\n\t(rm x)\n\tE", "sh <<A\nsh <<B\n(rm x)\nB\nA",
		"{ bash; } <<E\n(rm x)\nE", "cat <<E | bash\nif rm x; then :; fi\nE",
		"bash -c \"$(cat <<'E'\nrm x\nE\n)\"",
		// Single quotes in arithmetic, an index and a slice.
		"echo $(( '$(rm x)' ))", "(( '$(rm x)' ))", "for ((i='$(rm x)';;)); do :; done", "a['$(rm x)']=1", "a=(['$(rm x)']=1)", "echo ${a['$(rm x)']}", "echo ${a:'$(rm x)'}", "a[0<(rm)]=1",
		// A comment that is none.
		"a=(b)#c; rm x", "declare a=(b)#; rm x", "a=([0]=#; rm x\n)",
		// A here-document bash ends at another line.
		"cat <<E\n${x}E\n'\nE\nrm x\n: '\nE", "cat <<E\n\\\nE\n(rm x)\n: '\nE\n#'", "cat <<E\n${x:-\nE\n(rm x)\n}\nE", "echo $(cat <<E\nE); (rm x); : '\nE\n)\n' ' #'", "cat <<$'\\x45'\n\\x45\n'\nE\nrm x\n: '",
		// A line broken after a $.
		"echo \"$\\\n(rm x)\"",
	} {
		calls, _, err := claim(t, an, line)
		if got := would(t, BashSubjects(an.Files, 0), agentpolicy.Allow(), line, "deny bash(rm:*)"); err != nil || got != agentturn.Allow {
			t.Errorf("%q = %v under a deny for rm (%v, %q); it is no longer a limit, so say so in the documents", line, got, err, calls)
		}
	}
}

// What is written every day is read, and a deny for rm leaves it alone.
func TestAnOrdinaryLineRunsUnderADeny(t *testing.T) {
	an := claimer(t)
	b, err := os.ReadFile("testdata/ordinary_lines.txt")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(string(b), "\n"), "\n----\n")
	crlf := "cat > a.bat <<'EOF'\n@echo off\r\necho it's (done)\rx\r\nEOF"
	for _, line := range append(lines, crlf, "cat > a.txt <<EOF\na\r\nb\r\nEOF", "printf 'a\r\nb' > a.txt", "go vet ./...\r\ngo test ./...\r\n") {
		if _, _, err := claim(t, an, line); err != nil {
			t.Errorf("%q: %v", line, err)
			continue
		}
		subjects := BashSubjects(an.Files, 0)
		if a, b := would(t, subjects, agentpolicy.Ask(), line, "allow bash", "allow write", "deny bash(rm:*)"), would(t, subjects, agentpolicy.Allow(), line, "deny bash(rm:*)"); a != agentturn.Allow || b != agentturn.Allow {
			calls, _, _ := claim(t, an, line)
			t.Errorf("%q = %v and %v, want Allow: %q", line, a, b, calls)
		}
	}
}

// A known limit: valid but rare lines the parser does not take are
// refused, as lines that are not bash are, with words that name the
// place. Each has a common spelling that is read.
func TestALineThatCannotBeReadIsRefusedWithThePlace(t *testing.T) {
	an := claimer(t)
	const (
		alone = "; put the ) on a line of its own after EOF"
		pass  = "; quote the closing word, <<'EOF', to pass the text as it is"
		paren = "put a space after the first parenthesis"
		key   = `quote an array's key, as in m["a.b"]`
	)
	for _, tc := range []struct {
		line, spelling string
		says           []string
	}{
		{"echo $((echo a) | cat)", "echo $( (echo a) | cat)", []string{"1:14", paren}},
		{"((echo a); echo b)", "( (echo a); echo b)", []string{"1:8", paren}},
		{"a[x y]=1", `a["x y"]=1`, []string{"1:5", key}},
		{"a[x.y]=1", `a["x.y"]=1`, []string{"1:4", key}},
		{"echo ${m[b c]}", `echo ${m["b c"]}`, []string{"1:12", key}},
		{"echo ${m[foo.go]}", `echo ${m["foo.go"]}`, []string{"1:13", key}},
		{"function h ( echo z )", "h() ( echo z )", []string{"1:1"}},
		{"! ! true", "! true", []string{"1:1"}},
		{"a[0]=1 cmd", "a[0]=1; cmd", []string{"1:1"}},
		{"echo ${x~}", "echo ${x^}", []string{"1:9"}},
		{"cat <<E$x\ny\nE$x", "cat <<'E$x'\ny\nE$x", []string{"1:8"}},
		{"git commit -m \"$(cat <<'EOF'\nit's (a)\nEOF)\"", "git commit -m \"$(cat <<'EOF'\nit's (a)\nEOF\n)\"", []string{"1:16", alone}},
		{"a <<EOF\nuse `x\nEOF\nb", "a <<'EOF'\nuse `x\nEOF\nb", []string{"2:5", pass}},
		{"a <<-EOF\n\tcall $(x\nEOF\nb", "a <<-'EOF'\n\tcall $(x\nEOF\nb", []string{"2:7", pass}},
		{"a <<EOF\n${{ x }}\nEOF\nb", "a <<'EOF'\n${{ x }}\nEOF\nb", []string{"2:3", pass}},
		// Not bash either.
		{"echo 'a", "echo 'a'", []string{"1:6", "quote"}},
		{"echo a\n\necho b)", "echo a\n\necho b", []string{"3:7"}},
		{"git status &&", "git status && ls", []string{"1:12"}},
		{"a <<EOF\nb\nEOF\necho 'c", "a <<EOF\nb\nEOF\necho 'c'", []string{"4:6"}},
		{"((a++)); echo 'b", "((a++)); echo 'b'", []string{"1:15"}},
	} {
		_, _, err := claim(t, an, tc.line)
		if err == nil {
			t.Errorf("%q is read", tc.line)
			continue
		}
		for _, hint := range []string{alone, pass, paren, key} {
			if strings.Contains(err.Error(), hint) && !slices.Contains(tc.says, hint) {
				t.Errorf("%q: %v\nis not about that", tc.line, err)
			}
		}
		for _, s := range append(tc.says, "cannot be read as bash, so it was not run") {
			if !strings.Contains(err.Error(), s) {
				t.Errorf("%q: %v\ndoes not say %q", tc.line, err, s)
			}
		}
		if got := would(t, BashSubjects(an.Files, 0), agentpolicy.Allow(), tc.line, "allow bash"); got != agentturn.Block {
			t.Errorf("%q = %v, want Block", tc.line, got)
		}
		if _, _, err := claim(t, an, tc.spelling); err != nil {
			t.Errorf("%q: %v", tc.spelling, err)
		}
	}
}

// A line the parser reads otherwise than bash is refused, with what to
// write instead. Each of these but the last few runs rm x in bash.
func TestALineBashReadsOtherwiseIsRefused(t *testing.T) {
	an := claimer(t)
	const (
		sub   = "a process substitution stands in"
		back  = "plainer as $( )"
		quote = "quote nothing where they stand; leave them out"
		glob  = "put it in a variable first"
		excl  = "put a space after the !"
		ansi  = "name plainly"
	)
	for _, tc := range []struct{ line, says, spelling string }{
		{"echo ${x:-<(rm x)}", sub, "y=<(rm x)"},
		{"echo ${x:->(rm x)}", sub, "y=>(rm x)"},
		{"echo ${x/a/<(rm x)}", sub, "y=<(rm x)"},
		{"echo ${x#<(rm x)}", sub, "y=<(rm x)"},
		{"[[ a =~ (<(rm x)) ]]", sub, "[[ a =~ ($y) ]]"},
		{"echo @(<(rm x))", glob, "echo @($y)"},
		{"[[ a == @(<(rm x)) ]]", glob, "[[ a == @($y) ]]"},
		{`[[ a == @(')') ]]; rm x; : 'b' \' ]]`, glob, "y=')'; [[ a == @($y) ]]; rm x"},
		{`[[ a == @(\() ]]; rm x; [[ a == \) ]]`, glob, "y='('; [[ a == @($y) ]]; rm x"},
		{"echo `: '`; rm x; : `'`", back, "echo $(: ''); rm x"},
		{"echo `: $'`; rm x; : `'`", back, "echo $(: ''); rm x"},
		{"echo `: \"`; rm x; : `\"`", back, "echo $(: ''); rm x"},
		{"echo `echo 'a`", back, "echo $(echo 'a')"},
		{`echo "${x:-'$(rm x)'}"`, quote, `echo "${x:-$(rm x)}"`},
		{"echo \"${x:='`rm x`'}\"", quote, "echo \"${x:=$(rm x)}\""},
		{`echo "${x+$'$(rm x)'}"`, quote, `echo "${x+$(rm x)}"`},
		{`echo "${x:-${y:='$(rm x)'}}"`, quote, `echo "${x:-${y:=$(rm x)}}"`},
		{"cat <<E\n${x:-'$(rm x)'}\nE", quote, "cat <<E\n${x:-$(rm x)}\nE"},
		{"[[ a == @(b|$(rm x)) ]]", glob, "y=$(rm x); [[ a == @(b|$y) ]]"},
		{"[[ a == @(b|@(`rm x`)) ]]", glob, "y=$(rm x); [[ a == @(b|@($y)) ]]"},
		{`$'\u72m' x`, ansi, "rm x"},
		{`X=1 $u $'rm\0' x`, ansi, "X=1 $u rm x"},
		{`echo x > $'rm\c@'`, ansi, "echo x > rm"},
		{`echo "${x:-'}"; rm x; echo "'}"`, quote, `echo "${x:-}"; rm x; echo "}"`}, // in posix mode
		{`echo "${x:-$'\x24(rm x)'}"`, quote, `echo "${x:-$(rm x)}"`},
		{"cat <<E\r\nE\x01\n: '\nE\r\nrm x\n: ' ' #'", "holds a control character", `echo a $'\x01' b`}, // it stands for \r in what the parser reads
		{"!(rm x)", excl, "! (rm x)"},
		{"if !(rm x); then :; fi", excl, "if ! (rm x); then :; fi"},
	} {
		_, _, err := claim(t, an, tc.line)
		if err == nil || !strings.Contains(err.Error(), tc.says) || !strings.Contains(err.Error(), "it was not run") {
			t.Errorf("%q: %v\ndoes not say %q", tc.line, err, tc.says)
		}
		subjects := BashSubjects(an.Files, 0)
		if a, b := would(t, subjects, agentpolicy.Ask(), tc.line, "allow bash"), would(t, subjects, agentpolicy.Allow(), tc.line); a != agentturn.Block || b != agentturn.Block {
			t.Errorf("%q = %v and %v, want Block", tc.line, a, b)
		}
		if _, _, err := claim(t, an, tc.spelling); err != nil {
			t.Errorf("%q: %v", tc.spelling, err)
		}
	}
}

// $'...' is its text, or is said not to be read. bash is asked by its
// parser alone (-n): the word that closes a here-document is the text, so
// the parenthesis after it is an error when the text is right.
func TestTheTextOfAnAnsiString(t *testing.T) {
	bash, _ := exec.LookPath("bash")
	file := filepath.Join(t.TempDir(), "line")
	parses := func(text string) bool {
		os.WriteFile(file, []byte(text), 0o600)
		return exec.Command(bash, "-n", file).Run() == nil
	}
	for s, want := range map[string]string{
		`\u0072m`: "rm", `\U00000072m`: "rm", `\x72m`: "rm", `\162\155`: "rm", `\x072m`: "\a2m",
		`r\'m`: "r'm", `r\"m`: `r"m`, `r"m`: `r"m`, `r\?m`: "r?m", `r\\m`: `r\m`, `r\\em`: `r\em`, `r\em`: "r\x1bm", `r\Em`: "r\x1bm", `r\am`: "r\am", `r\bm`: "r\bm", `r\fm`: "r\fm", `r\vm`: "r\vm", `r\tm`: "r\tm",
	} {
		if got, ok := ansiText(s); got != want || !ok {
			t.Errorf("$'%s' is %q, want %q", s, got, want)
		}
		if bash != "" && (parses("cat <<$'"+s+"'\n"+want+"\n)\n") || !parses("cat <<$'"+s+"'\n"+want+".\n)\n")) {
			t.Errorf("bash does not read $'%s' as %q", s, want)
		}
	}
	for _, s := range []string{`\u72m`, `\U72m`, `\x{72}m`, `r\155m\0`, `rm\0`, `rm\0y`, `rm\x00y`, `rm\u0000y`, `rm\c@`, `rm\400y`, `r\m`, `\`} {
		if got, ok := ansiText(s); ok {
			t.Errorf("$'%s' is read as %q", s, got)
		}
	}
}

// The parser takes the lines bash takes. bash only parses them (-n).
func TestTheLinesBashTakesAreRead(t *testing.T) {
	b, err := os.ReadFile("testdata/bash_lines.txt")
	if err != nil {
		t.Fatal(err)
	}
	bash, _ := exec.LookPath("bash")
	file := filepath.Join(t.TempDir(), "line")
	for _, line := range strings.Split(strings.TrimSuffix(string(b), "\n"), "\n----\n") {
		if err := new(reading).read(line); err != nil {
			t.Errorf("%q: %v", line, err)
		}
		if bash == "" {
			continue
		}
		os.WriteFile(file, []byte(line), 0o600)
		if out, err := exec.Command(bash, "-n", file).CombinedOutput(); err != nil {
			t.Logf("this bash does not take %q: %s", line, out)
		}
	}
}

// before is what the claim of a line was when a splitter of our own read
// what is outside the safe subset (v0.0.31), its stamp under a zero key.
type before struct {
	Line   string
	Parsed bool
	Calls  [][2]string
	Stamp  string
	Err    string
}

// claimsBefore are the string literals of this package's and dax's policy
// tests, claimed by v0.0.31.
func claimsBefore(t *testing.T) (out []before) {
	t.Helper()
	f, err := os.Open("testdata/claims_before.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for sc := bufio.NewScanner(f); sc.Scan(); {
		var b before
		if err := json.Unmarshal(sc.Bytes(), &b); err != nil {
			t.Fatal(err)
		}
		out = append(out, b)
	}
	return out
}

// noCommand are the first words the splitter took for a command's that
// are bash's own: no deny for them is lost, since none of them runs.
var noCommand = set("!", "{", "}", "(cd", "(rm", "f(){", "if", "then", "fi", "for", "select", "while", "until", "do", "done", "case", "esac", "2>&1",
	"rm\tx") // `rm<TAB>x`, claimed as `rm x` now

// The claim of a line in the safe subset is byte for byte what it was. Any
// other line keeps each deny that reached it, is claimed the same way
// twice (its stamp is checked by a second claim), and gets the verdict it
// got under every policy with no rule for a command nested in it.
func TestTheClaimsOfVersion0_0_31Hold(t *testing.T) {
	an := claimer(t)
	key := stampKey
	stampKey = make([]byte, 32)
	t.Cleanup(func() { stampKey = key })
	subset, other := 0, 0
	for _, was := range claimsBefore(t) {
		calls, stamp, err := claim(t, an, was.Line)
		if was.Parsed {
			subset++
			if err != nil || stamp != was.Stamp || !reflect.DeepEqual(calls, was.Calls) {
				t.Errorf("%q in the safe subset is claimed as\n%q %s %v\nwas\n%q %s", was.Line, calls, stamp, err, was.Calls, was.Stamp)
			}
			continue
		}
		if err != nil {
			continue // refused: it was blocked, or is not bash
		}
		if was.Err != "" {
			t.Errorf("%q was refused (%s) and is read now", was.Line, was.Err)
			continue
		}
		if last := calls[len(calls)-1]; !strings.HasPrefix(last[1], sentinel) {
			// In the subset but for a newline at its ends.
			if !reflect.DeepEqual(calls, was.Calls) {
				t.Errorf("%q is claimed as %q, was %q", was.Line, calls, was.Calls)
			}
			continue
		}
		other++
		if again, stamp2, _ := claim(t, an, was.Line); !reflect.DeepEqual(again, calls) || stamp2 != stamp {
			t.Errorf("%q is claimed as %q and then as %q", was.Line, calls, again)
		}
		for i, c := range calls {
			if slices.Contains(calls[:i], c) {
				t.Errorf("%q claims %q twice", was.Line, c)
			}
		}
		cmds := ordinary(calls)
		for _, c := range ordinary(was.Calls) {
			word, _, _ := strings.Cut(c, " ")
			if !noCommand[word] && !slices.ContainsFunc(cmds, func(s string) bool { return s == word || strings.HasPrefix(s, word+" ") }) {
				t.Errorf("a deny of bash(%s:*) reached %q and does not now: %q", word, was.Line, cmds)
			}
		}
		old := func(context.Context, json.RawMessage) ([]agentpolicy.Subject, error) {
			var out []agentpolicy.Subject
			for _, c := range was.Calls {
				field := "path"
				if c[0] == "" {
					field = "command"
				}
				a, _ := json.Marshal(map[string]string{field: c[1]})
				out = append(out, agentpolicy.Subject{Args: a, Tool: c[0]})
			}
			return out, nil
		}
		first, _, _ := strings.Cut(strings.TrimSpace(was.Line), " ")
		for name, p := range map[string]struct {
			def   agentpolicy.Default
			rules []string
		}{
			"ask":                     {agentpolicy.Ask(), nil},
			"bare allow":              {agentpolicy.Ask(), []string{"allow bash"}},
			"bare allow, writes too":  {agentpolicy.Ask(), []string{"allow bash", "allow write"}},
			"fallback allow":          {agentpolicy.Allow(), nil},
			"allow of its first word": {agentpolicy.Ask(), []string{"allow bash(" + first + ":*)", "allow write"}},
			"allow of the line":       {agentpolicy.Ask(), []string{"allow bash(" + strings.TrimSpace(was.Line) + ")", "allow write"}},
		} {
			// A line with a newline or a parenthesis is no rule.
			if strings.Contains(name, "allow of") && strings.ContainsAny(was.Line, "()\n*,") {
				continue
			}
			got, want := would(t, BashSubjects(an.Files, 0), p.def, was.Line, p.rules...), would(t, old, p.def, was.Line, p.rules...)
			if got != want {
				t.Errorf("%s: %q = %v, was %v", name, was.Line, got, want)
			}
			if strings.Contains(name, "allow of") && got != agentturn.Defer {
				t.Errorf("%s: %q = %v, want Defer", name, was.Line, got)
			}
		}
	}
	if subset < 500 || other < 150 {
		t.Errorf("only %d lines of the safe subset and %d others were compared", subset, other)
	}
}

// A name in quotes is the file it names, after a cd in quotes too.
func TestAQuotedRedirectIsTheFileItNames(t *testing.T) {
	an := claimer(t)
	for line, want := range map[string]string{
		`echo x > no"te"s`:                ".env",
		`echo x > .en\v`:                  ".env",
		`cd "sub" && echo x > '../notes'`: ".env",
		"echo $(cd sub; echo x > a.go)":   "sub/a.go",
		"cat <<E\n$(echo x > notes)\nE":   ".env",
		"echo x > 'a[b'":                  "a[b",
		"{ echo a; } >| notes":            ".env",
		"true <> notes":                   ".env",
		"echo x > a\r\nls":                "a\r",
	} {
		calls, stamp, err := claim(t, an, line)
		if err != nil || stamp == "" || !slices.Contains(calls, [2]string{"write", want}) {
			t.Errorf("%q claims %q (stamp %q, %v), want a write of %s", line, calls, stamp, err, want)
		}
	}
}

// A write in quotes is a write too, one that only looks like it is none,
// and what a here-document's lines write is not claimed: they may be data.
func TestANestedRedirectIsAWrite(t *testing.T) {
	an := claimer(t)
	for line, want := range map[string]agentturn.ToolAction{
		`echo "$(echo x > a.go)"`:      agentturn.Defer,
		"cat <<E\n$(echo x >a.go)\nE":  agentturn.Defer,
		"sh <<E\necho x > a.go\nE":     agentturn.Allow,
		"cat <<E\necho x > a.go\nE":    agentturn.Allow,
		"[[ a > b ]] && ((a > b)); ls": agentturn.Allow,
		"a=$(ls 2>&1 >/dev/null)":      agentturn.Allow,
	} {
		if got := would(t, BashSubjects(an.Files, 0), agentpolicy.Ask(), line, "allow bash"); got != want {
			t.Errorf("%q under a bare allow of bash = %v, want %v", line, got, want)
		}
	}
}

// A name bash expands is its text, and not a file looked up by it.
func TestAGlobIsNoFile(t *testing.T) {
	an := claimer(t)
	for _, line := range []string{"cd sub && echo x > a[b]", "cd sub && echo x > a*", "cd sub && echo x > 'a[b'"} {
		calls, _, err := claim(t, an, line)
		if err != nil || !slices.ContainsFunc(calls, func(c [2]string) bool { return c[0] == "write" }) ||
			slices.ContainsFunc(calls, func(c [2]string) bool { return c[0] == "write" && strings.HasPrefix(c[1], "sub/") }) {
			t.Errorf("%q claims %q, %v", line, calls, err)
		}
	}
}

// Whatever a line holds, its claim is made or refused, soon.
func TestAHostileLineIsReadOrRefusedSoon(t *testing.T) {
	an := claimer(t)
	for name, line := range map[string]string{
		"parentheses":           strings.Repeat("(", 200_000),
		"substitutions":         strings.Repeat("$(", 60_000),
		"closed substitutions":  strings.Repeat("echo $(", 5_000) + "rm x" + strings.Repeat(")", 5_000),
		"backquotes":            strings.Repeat("`", 100_000),
		"quotes":                strings.Repeat(`"$(`, 40_000),
		"expansions":            "echo " + strings.Repeat("${a:-", 9_000) + strings.Repeat("}", 9_000),
		"many commands":         strings.Repeat("a;", 100_000),
		"many different lines":  manyLines(30_000, "echo "),
		"redirects after cds":   manyLines(8_000, "cd a; echo x >"),
		"here-documents nested": strings.Repeat("sh <<A\n", 20_000),
		"quoted expansions":     `echo "` + strings.Repeat("${a:-", 9_000) + strings.Repeat("}", 9_000) + `"`,
		"subscripts":            "echo " + strings.Repeat("${a[", 4_000) + "'b'" + strings.Repeat("]}", 4_000),
		"arithmetic":            "echo " + strings.Repeat("$((1+", 4_000) + strings.Repeat("'a'+", 9_000) + "1" + strings.Repeat("))", 4_000),
		"escaped backquotes":    strings.Repeat("a`", 1) + strings.Repeat("\\`", 60_000) + "`",
		"backquotes in quotes":  strings.Repeat("\"`a \\\"b\\\"`\" ", 9_000),
		"here-documents":        strings.Repeat("a <<E\nb\nE\n", 20_000),
		"names that vanish":     strings.Repeat("$a ", 40_000) + "b",
		"starters":              strings.Repeat("env ", 100_000) + "rm x",
		"starters outside":      strings.Repeat("env ", 100_000) + "rm x; true",
		"evals":                 strings.Repeat("eval ", 100_000) + "rm x; true",
		"scripts":               strings.Repeat("bash -c 'a b c'; ", 20_000),
		"finds":                 strings.Repeat("find -exec ", 50_000) + ";",
		"extglobs":              "[[ a == " + strings.Repeat("@(", 9_000) + strings.Repeat(")", 9_000) + " ]]",
	} {
		t.Run(name, func(t *testing.T) {
			start := time.Now()
			_, _, err := claim(t, an, line)
			if d := time.Since(start); d > 10*time.Second {
				t.Errorf("took %s", d)
			}
			t.Logf("%s, %.120v", time.Since(start).Round(time.Millisecond), err)
		})
	}
}

func manyLines(n int, prefix string) string {
	var b strings.Builder
	for i := range n {
		b.WriteString(prefix)
		b.WriteString(strings.Repeat("a", 1+i%7))
		b.WriteString(string(rune('a'+i%26)) + string(rune('a'+i/26%26)) + string(rune('a'+i/676%26)) + string(rune('a'+i/17576%26)))
		b.WriteByte('\n')
	}
	return b.String()
}

// FuzzReading: no line makes the reading fail but by an error, and it is
// the same twice.
func FuzzReading(f *testing.F) {
	for _, s := range []string{
		"echo $(rm x) `rm y` ${a:-$(b)} $((1+$(c)))", "sh <<A\nrm x\nA", "cat <<-'A' <<B\n\ta\n\tA\nb\nB", "bash <<< \"rm $x\"", "a >& b 2>&1 {x}>c <>d &>>e",
		"[[ a == @(b|!(c)) && $x =~ (a|b) ]]", "time coproc x { \\a 'b' $'\\x72' $\"c\"; }", "declare -a a=(1 $(b)) b; let x=1", "f() (a) >b; case a in (b) c;; esac", "a=1 >b",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, line string) {
		var a, b reading
		errA, errB := a.read(line), b.read(line)
		if (errA == nil) != (errB == nil) || !reflect.DeepEqual(a, b) {
			t.Errorf("read twice: %v %v", errA, errB)
		}
	})
}
