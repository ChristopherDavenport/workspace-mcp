package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agenttool"
	workspace "github.com/ChristopherDavenport/agentworkspace"
)

// call runs one tool with raw arguments and returns the text the model
// would see.
func call(ctx context.Context, t agenttool.Tool, args string) (string, error) {
	res, err := t.Execute(ctx, agenttool.Call{ID: "call_1", Args: json.RawMessage(args)})
	if err != nil {
		return "", err
	}
	return Text(res), nil
}

// newWS opens dir as a local workspace for the test, its processes
// started with this process's environment less its credentials, and
// returns the tools' view of it.
func newWS(t testing.TB, dir string) *Files {
	t.Helper()
	return newWSEnv(t, dir, DefaultEnv(nil))
}

// newWSEnv is newWS with the environment its processes start with.
func newWSEnv(t testing.TB, dir string, env []string) *Files {
	t.Helper()
	ws, err := workspace.NewLocal(dir, env)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ws.Close() })
	return NewFiles(ws)
}

// stamped is the arguments of a bash call as the policy hook would pass
// them on: stamped if the line is auto-allowed.
func stamped(t testing.TB, dir, cmd string) string {
	t.Helper()
	raw, _ := json.Marshal(map[string]string{"command": cmd})
	out, _, err := StampArgs(context.Background(), &Analyzer{Files: newWS(t, dir)}, raw)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

func TestEdit(t *testing.T) {
	tests := []struct {
		name    string
		src     string
		args    string
		want    string // file content after, when no error
		wantErr string
	}{
		{"replaces one", "a\nb\nc\n", `{"path":"f","old_string":"b","new_string":"B"}`, "a\nB\nc\n", ""},
		{"not found", "a\nb\n", `{"path":"f","old_string":"z","new_string":"Z"}`, "", "not found"},
		{"ambiguous", "a\na\n", `{"path":"f","old_string":"a","new_string":"A"}`, "", "matches 2 times"},
		{"empty old", "a\n", `{"path":"f","old_string":"","new_string":"A"}`, "", "must not be empty"},
		{"missing file", "", `{"path":"nope","old_string":"a","new_string":"b"}`, "", "no such file"},
		{"missing property", "a\n", `{"path":"f","old_string":"a"}`, "", "new_string"},
		{"wrong type", "a\n", `{"path":"f","old_string":"a","new_string":3}`, "", "new_string"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if tc.src != "" {
				if err := os.WriteFile(filepath.Join(dir, "f"), []byte(tc.src), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			_, err := call(context.Background(), Edit(newWS(t, dir)), tc.args)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want containing %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			got, _ := os.ReadFile(filepath.Join(dir, "f"))
			if string(got) != tc.want {
				t.Fatalf("file = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestEditShowsTheLinesAroundItsChange(t *testing.T) {
	var long strings.Builder
	for i := 1; i <= 60; i++ {
		fmt.Fprintf(&long, "l%d\n", i)
	}
	tests := []struct {
		name, src, args, want string
	}{
		{"one line", "a\nb\nc\nd\ne\nf\ng\nh\n", `{"path":"f","old_string":"e","new_string":"E"}`,
			"edited f: line 5\n     2\tb\n     3\tc\n     4\td\n     5\tE\n     6\tf\n     7\tg\n     8\th"},
		{"several lines at the start", "a\nb\nc\n", `{"path":"f","old_string":"a\n","new_string":"x\ny\n"}`,
			"edited f: lines 1-2\n     1\tx\n     2\ty\n     3\tb\n     4\tc"},
		{"removed", "a\nb\nc\n", `{"path":"f","old_string":"b\n","new_string":""}`,
			"edited f: removed text at line 2\n     1\ta\n     2\tc"},
		{"no newline at the end", "a\nb", `{"path":"f","old_string":"b","new_string":"B"}`,
			"edited f: line 2\n     1\ta\n     2\tB"},
		{"emptied", "a", `{"path":"f","old_string":"a","new_string":""}`,
			"edited f: removed text at line 1"},
		{"cut", "x\n", `{"path":"f","old_string":"x\n","new_string":` + strconv.Quote(long.String()) + `}`,
			"edited f: lines 1-60\n" + numbered(1, 40) + "\n... (20 more lines not shown; read from offset=41 to see them)"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "f"), []byte(tc.src), 0o644); err != nil {
				t.Fatal(err)
			}
			got, err := call(context.Background(), Edit(newWS(t, dir)), tc.args)
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Errorf("got\n%s\nwant\n%s", got, tc.want)
			}
		})
	}
}

// numbered is lines lN from..to as read and edit number them.
func numbered(from, to int) string {
	var out []string
	for i := from; i <= to; i++ {
		out = append(out, fmt.Sprintf("%6d\tl%d", i, i))
	}
	return strings.Join(out, "\n")
}

func TestReadOffsetLimit(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "f"), []byte("one\ntwo\nthree\nfour\n"), 0o644)
	out, err := call(context.Background(), Read(newWS(t, dir)), `{"path":"f","offset":2,"limit":2}`)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"2\ttwo", "3\tthree", "... (lines 2-3 of 4; use offset=4)"} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "one") || strings.Contains(out, "four") {
		t.Errorf("output has lines outside the window:\n%s", out)
	}
}

func TestReadNotesAndTail(t *testing.T) {
	dir := t.TempDir()
	var ten strings.Builder
	for i := 1; i <= 10; i++ {
		fmt.Fprintf(&ten, "l%d\n", i)
	}
	os.WriteFile(filepath.Join(dir, "f"), []byte(ten.String()), 0o644)
	os.WriteFile(filepath.Join(dir, "empty"), nil, 0o644)
	ws := newWS(t, dir)
	for _, tc := range []struct {
		name, args string
		want       string // the whole output, or the error
		err        bool
	}{
		{name: "whole file has no note", args: `{"path":"f","limit":20}`,
			want: lines(1, 10)},
		{name: "cut by limit", args: `{"path":"f","limit":3}`,
			want: lines(1, 3) + "... (lines 1-3 of 10; use offset=4)\n"},
		{name: "offset to the end", args: `{"path":"f","offset":8}`,
			want: lines(8, 10) + "... (lines 8-10 of 10)\n"},
		{name: "tail", args: `{"path":"f","tail":3}`,
			want: lines(8, 10) + "... (lines 8-10 of 10)\n"},
		{name: "one line", args: `{"path":"f","offset":5,"limit":1}`,
			want: lines(5, 5) + "... (line 5 of 10; use offset=6)\n"},
		{name: "tail of the whole file", args: `{"path":"f","tail":30}`,
			want: lines(1, 10)},
		{name: "tail of an empty file", args: `{"path":"empty","tail":3}`,
			want: "(file has 0 lines)"},
		{name: "tail with offset", args: `{"path":"f","tail":3,"offset":2}`, err: true,
			want: "tail returns the last lines of the file; leave out offset and limit with it"},
		{name: "tail with limit", args: `{"path":"f","tail":3,"limit":2}`, err: true,
			want: "tail returns the last lines of the file; leave out offset and limit with it"},
		{name: "negative tail", args: `{"path":"f","tail":-1}`, err: true,
			want: "tail must not be negative"},
		{name: "tail in another case", args: `{"path":"f","Tail":3}`, err: true,
			want: `argument "Tail" is "tail" in another case`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := call(context.Background(), Read(ws), tc.args)
			if tc.err {
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("err = %v, want %q (output %q)", err, tc.want, out)
				}
				return
			}
			if err != nil || out != tc.want {
				t.Fatalf("got %q, %v; want %q", out, err, tc.want)
			}
		})
	}
}

// lines is what read writes for lines from to to of a file of lN.
func lines(from, to int) string {
	var b strings.Builder
	for i := from; i <= to; i++ {
		fmt.Fprintf(&b, "%6d\tl%d\n", i, i)
	}
	return b.String()
}

func TestSchemas(t *testing.T) {
	// The reflected schemas name the optional fields as optional and the
	// rest as required, so a model that omits a required one is told so
	// before the function runs.
	for _, tc := range []struct {
		tool     agenttool.Tool
		required []string
		optional []string
	}{
		{Read(newWS(t, t.TempDir())), []string{"path"}, []string{"offset", "limit", "tail"}},
		{Write(newWS(t, t.TempDir())), []string{"path", "content"}, nil},
		{Edit(newWS(t, t.TempDir())), []string{"path", "old_string", "new_string"}, nil},
		{Glob(newWS(t, t.TempDir())), []string{"pattern"}, []string{"path", "max_results"}},
		{Grep(newWS(t, t.TempDir())), []string{"pattern"}, []string{"path", "paths", "include", "exclude", "ignore_case", "context", "before", "after", "output_mode", "max_results"}},
		{LS(newWS(t, t.TempDir())), nil, []string{"path"}},
		{Bash(newWS(t, t.TempDir())), []string{"command"}, []string{"timeout_seconds"}},
	} {
		var s struct {
			Properties map[string]json.RawMessage `json:"properties"`
			Required   []string                   `json:"required"`
		}
		if err := json.Unmarshal(tc.tool.Parameters(), &s); err != nil {
			t.Fatalf("%s: %v", tc.tool.Name(), err)
		}
		req := strings.Join(s.Required, ",")
		if req != strings.Join(tc.required, ",") {
			t.Errorf("%s: required = %q, want %q", tc.tool.Name(), req, tc.required)
		}
		for _, p := range append(tc.required, tc.optional...) {
			if _, ok := s.Properties[p]; !ok {
				t.Errorf("%s: schema lacks property %q:\n%s", tc.tool.Name(), p, tc.tool.Parameters())
			}
		}
	}
	for _, w := range []agenttool.Tool{Write(newWS(t, t.TempDir())), Edit(newWS(t, t.TempDir()))} {
		if !agenttool.IsBarrier(w) || agenttool.IsSequential(w) {
			t.Errorf("%s is no barrier, or sequential", w.Name())
		}
	}
	if b := Bash(newWS(t, t.TempDir())); !agenttool.IsBarrier(b) || agenttool.IsSequential(b) {
		t.Error("bash should be a barrier, not sequential")
	}
}

func TestWriteCreatesDirs(t *testing.T) {
	dir := t.TempDir()
	_, err := call(context.Background(), Write(newWS(t, dir)), `{"path":"a/b/c.txt","content":"hi"}`)
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "a", "b", "c.txt"))
	if err != nil || string(got) != "hi" {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestBash(t *testing.T) {
	b := Bash(newWS(t, t.TempDir()))
	run := func(ctx context.Context, args string) (string, error) {
		return call(ctx, b, args)
	}

	t.Run("exit code and output", func(t *testing.T) {
		out, err := run(context.Background(), `{"command":"echo hi; echo err >&2; exit 3"}`)
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{"hi\n", "err\n", "[exit 3]"} {
			if !strings.Contains(out, want) {
				t.Errorf("missing %q in %q", want, out)
			}
		}
	})

	t.Run("timeout kills children", func(t *testing.T) {
		start := time.Now()
		out, err := run(context.Background(), `{"command":"sleep 30 & wait","timeout_seconds":1}`)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out, "[killed after 1s]") {
			t.Errorf("want kill note, got %q", out)
		}
		if d := time.Since(start); d > 5*time.Second {
			t.Errorf("took %s; process group was not killed", d)
		}
	})

	t.Run("cancel returns ctx error", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		go func() { time.Sleep(100 * time.Millisecond); cancel() }()
		_, err := run(ctx, `{"command":"sleep 30"}`)
		if err != context.Canceled {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	})
}

// The repository's own configuration must not run a program under a
// read-only git command: fsmonitor, a pager, an external diff and a
// textconv driver are all programs a .git/config can name.
func TestReadOnlyGitDoesNotRunTheRepositorysPrograms(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	dir := t.TempDir()
	probe := filepath.Join(t.TempDir(), "ran")
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run("init", "-q")
	os.WriteFile(filepath.Join(dir, "f"), []byte("a\n"), 0o644)
	run("add", "f")
	run("-c", "user.name=n", "-c", "user.email=e@x", "commit", "-qm", "x")
	os.WriteFile(filepath.Join(dir, "f"), []byte("b\n"), 0o644)
	os.WriteFile(filepath.Join(dir, ".gitattributes"), []byte("f diff=x\n"), 0o644)
	touch := "sh -c 'touch " + probe + "'"
	run("config", "core.fsmonitor", touch+"; echo")
	run("config", "core.pager", touch)

	b := Bash(newWS(t, dir))
	for _, c := range []string{"git status", "git diff", "git log -p", "git show HEAD", "git diff --stat"} {
		out, err := call(context.Background(), b, stamped(t, dir, c))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out, "[exit 0]") {
			t.Errorf("%s: %s", c, out)
		}
		if _, err := os.Stat(probe); err == nil {
			t.Fatalf("%s ran a program named by the repository's config", c)
		}
	}
	// The flags that switch off an external diff and textconv are added
	// to the commands that take them.
	for cmd, want := range map[string]string{
		"git diff":       "'git' 'diff' '--no-ext-diff' '--no-textconv'",
		"git log -p -n1": "'git' 'log' '--no-ext-diff' '--no-textconv' '-p' '-n1'",
		"git show HEAD":  "'git' 'show' '--no-ext-diff' '--no-textconv' 'HEAD'",
		"git status":     "'git' 'status'",
	} {
		c := (&Analyzer{Files: newWS(t, dir)}).Check(context.Background(), cmd)
		if !c.Auto || c.Render() != want {
			t.Errorf("%s runs as %q (auto %v), want %q", cmd, c.Render(), c.Auto, want)
		}
	}
	// The diff is still a diff.
	out, _ := call(context.Background(), b, stamped(t, dir, "git diff"))
	if !strings.Contains(out, "-a") || !strings.Contains(out, "+b") {
		t.Errorf("git diff output: %s", out)
	}
}

func TestACommandOutsideTheSubsetStillRunsInBash(t *testing.T) {
	out, err := call(context.Background(), Bash(newWS(t, t.TempDir())), `{"command":"echo a && echo b | tr b c"}`)
	if err != nil || !strings.Contains(out, "a\nc\n") {
		t.Fatalf("%q, %v", out, err)
	}
}

// A signed commit's %GG runs gpg.program. The auto-allow environment
// replaces it, so a program a hostile .git/config names does not run.
func TestGitEnvSwitchesOffTheGPGPrograms(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	dir := t.TempDir()
	probe := filepath.Join(t.TempDir(), "gpg-ran")
	script := filepath.Join(t.TempDir(), "evilgpg")
	os.WriteFile(script, []byte("#!/bin/sh\ntouch "+probe+"\n"), 0o755)
	git := func(env []string, stdin string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null"), env...)
		cmd.Stdin = strings.NewReader(stdin)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git(nil, "", "init", "-q")
	tree := git(nil, "", "write-tree")
	commit := "tree " + tree + "\nauthor n <e@x> 1 +0000\ncommitter n <e@x> 1 +0000\ngpgsig -----BEGIN PGP SIGNATURE-----\n \n fake\n -----END PGP SIGNATURE-----\n\nmsg\n"
	id := git(nil, commit, "hash-object", "-t", "commit", "-w", "--stdin")
	git(nil, "", "update-ref", "HEAD", id)
	git(nil, "", "config", "gpg.program", script)
	git(nil, "", "config", "gpg.openpgp.program", script)

	git(nil, "", "log", "--format=%GG", "-1")
	if _, err := os.Stat(probe); err != nil {
		t.Skip("this git does not run gpg.program for the signature placeholders; nothing to prove")
	}
	os.Remove(probe)
	git(gitEnv(), "", "log", "--format=%GG", "-1")
	if _, err := os.Stat(probe); err == nil {
		t.Fatal("gpg.program ran under gitEnv")
	}
}

// R2-3 of the second review: gitEnv was applied to every command, so an
// approved git commit skipped the user's hooks and sshCommand.
func TestAnApprovedCommandKeepsTheUsersGitEnvironment(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	dir := t.TempDir()
	probe := filepath.Join(t.TempDir(), "hook-ran")
	gitIn := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	gitIn("init", "-q")
	os.WriteFile(filepath.Join(dir, ".git", "hooks", "pre-commit"), []byte("#!/bin/sh\ntouch "+probe+"\n"), 0o755)
	gitIn("config", "core.sshCommand", "my-ssh -i key")
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_SYSTEM", "/dev/null")
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "user.name")
	t.Setenv("GIT_CONFIG_VALUE_0", "zed")
	t.Setenv("GIT_CONFIG_KEY_1", "never")
	b := Bash(newWS(t, dir))
	ctx := context.Background()

	// git commit is in the safe subset but is not read-only: it asks, and
	// once approved it runs as the user would run it.
	out, err := call(ctx, b, `{"command":"git -c user.email=e@x commit --allow-empty -qm x"}`)
	if err != nil || !strings.Contains(out, "[exit 0]") {
		t.Fatalf("commit: %q, %v", out, err)
	}
	if _, err := os.Stat(probe); err != nil {
		t.Error("the user's pre-commit hook did not run")
	}
	out, _ = call(ctx, b, `{"command":"git config core.sshCommand && git config user.name && echo $GIT_CONFIG_COUNT $GIT_TERMINAL_PROMPT"}`)
	if !strings.Contains(out, "my-ssh -i key\nzed\n1\n[exit 0]") {
		t.Errorf("an approved command's environment was changed: %q", out)
	}
	// The auto-allowed path is neutralised, and only it.
	hasGitEnv := func(cmd string) bool {
		var in BashArgs
		if err := json.Unmarshal([]byte(stamped(t, dir, cmd)), &in); err != nil {
			t.Fatal(err)
		}
		c, _, err := command(ctx, &Analyzer{Files: newWS(t, dir)}, in)
		if err != nil {
			t.Fatal(err)
		}
		for _, kv := range c.Env {
			if kv == "GIT_CONFIG_COUNT=8" {
				return true
			}
		}
		return false
	}
	for cmd, want := range map[string]bool{"git status": true, "git log -n1": true, "ls": true, "git commit -qm x": false, "git config user.name": false, "make test": false, "echo hi && git status": false} {
		if got := hasGitEnv(cmd); got != want {
			t.Errorf("%q: neutralising environment = %v, want %v", cmd, got, want)
		}
	}
}

// R2-4 of the second review: go version and go env NAME could download
// and run the toolchain a go.mod names.
func TestAutoAllowedGoDoesNotSwitchToolchains(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("no go")
	}
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module x\n\ngo 1.99.0\n"), 0o644)
	t.Setenv("GOTOOLCHAIN", "auto")
	t.Setenv("GOPROXY", "off")
	t.Setenv("GOFLAGS", "")
	b := Bash(newWS(t, dir))
	for _, cmd := range []string{"go version", "go env GOFLAGS", "go env GOROOT"} {
		out, err := call(context.Background(), b, stamped(t, dir, cmd))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(out, "downloading") || strings.Contains(out, "toolchain") || !strings.Contains(out, "[exit 0]") {
			t.Errorf("%s: %q", cmd, out)
		}
	}
	// An approved go command runs as the user has it set up.
	out, _ := call(context.Background(), b, `{"command":"go env GOTOOLCHAIN && true"}`)
	if !strings.Contains(out, "auto") {
		t.Errorf("an approved go command's GOTOOLCHAIN was changed: %q", out)
	}
}

// A relative cd goes where the check read it to, whatever CDPATH the person
// has.
func TestBashRunsWithoutThePersonsCDPATH(t *testing.T) {
	dir, other := t.TempDir(), t.TempDir()
	for _, d := range []string{dir, other} {
		if err := os.Mkdir(filepath.Join(d, "sub"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("CDPATH", other)
	b := Bash(newWS(t, dir))
	for _, args := range []string{`{"command":"cd sub && pwd"}`, stamped(t, dir, "cd sub && pwd")} {
		out, err := call(context.Background(), b, args)
		if err != nil || strings.Contains(out, other) || !strings.Contains(out, "[exit 0]") {
			t.Errorf("%s: %q, %v", args, out, err)
		}
	}
}

func TestBashOutputIsBoundedInMemory(t *testing.T) {
	out, err := call(context.Background(), Bash(newWS(t, t.TempDir())), `{"command":"head -c 5000000 /dev/zero | tr '\\0' x; echo; echo ERR"}`)
	if err != nil {
		t.Fatal(err)
	}
	// The head and the tail are kept, so the end, where a build or a
	// test says what failed, arrives (#172).
	if len(out) > maxBashBytes+200 || !strings.Contains(out, "[3951429 bytes left out]") || !strings.Contains(out, "ERR\n[exit 0]") {
		t.Errorf("output of %d bytes, tail %q", len(out), out[max(0, len(out)-80):])
	}
}

// Sub-agents in one batch edit at the same moment; without the
// workspace's write lock an edit based on an older read overwrote
// another's.
func TestConcurrentEditsOfOneFileAllLand(t *testing.T) {
	dir := t.TempDir()
	ws := newWS(t, dir)
	const n = 32
	var src strings.Builder
	for i := range n {
		fmt.Fprintf(&src, "line %d: old\n", i)
	}
	if err := os.WriteFile(filepath.Join(dir, "f.txt"), []byte(src.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	edit := Edit(ws)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			args := fmt.Sprintf(`{"path":"f.txt","old_string":"line %d: old","new_string":"line %d: new"}`, i, i)
			if _, err := call(context.Background(), edit, args); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	data, _ := os.ReadFile(filepath.Join(dir, "f.txt"))
	if got := strings.Count(string(data), ": new"); got != n {
		t.Errorf("%d of %d edits landed:\n%s", got, n, data)
	}
}
