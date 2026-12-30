package tools

import (
	"bytes"
	"context"
	"crypto/hmac"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/ChristopherDavenport/agenttool"
	workspace "github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/openresponses"
)

const (
	defaultBashTimeout = 2 * time.Minute
	// maxBashBytes bounds what a command's output keeps in memory, its
	// first and last halves; the session cuts what the model sees much
	// lower (bash_max_output), keeping the whole as a blob of the
	// session.
	maxBashBytes = 1 << 20
	// progressEvery is how often a running command's output is reported
	// as progress, and progressBytes the most a report holds: what the
	// command printed since the last one, or its last progressBytes when
	// it printed more. The final result the model sees is untouched.
	progressEvery = 250 * time.Millisecond
	progressBytes = 4096
)

// BashArgs are the arguments of the bash tool.
type BashArgs struct {
	Command string `json:"command" desc:"The command to run"`
	Timeout int    `json:"timeout_seconds,omitempty" desc:"Kill the command after this many seconds (default 120)"`
	// Stamp is set by the harness when the policy allowed the command without
	// asking; a value the harness did not set makes the call fail.
	Stamp string `json:"stamp,omitempty" desc:"Set by the harness; leave it out"`
}

// Limit is how long the command may run before it is killed: Timeout
// seconds when it is positive, else the default two minutes. It is
// exported so the terminal client can show a running call's limit
// beside the time it has run.
func (a BashArgs) Limit() time.Duration {
	if a.Timeout > 0 {
		return time.Duration(a.Timeout) * time.Second
	}
	return defaultBashTimeout
}

// BashOption configures the bash tool.
type BashOption func(*bashConfig)

type bashConfig struct {
	maxFile int64
	oneShot bool
}

// WithMaxFile sets the largest file the auto-allowed cat, head, tail,
// wc and grep may be given; see Analyzer.
func WithMaxFile(n int64) BashOption { return func(c *bashConfig) { c.maxFile = n } }

// WithOneShot says that the processes a call starts end when the call
// returns, as they do where each call is its own process and the workspace
// closes once the call has returned. The description adds a sentence to
// that effect, and a call whose output a process left running holds says
// so too, in place of the note that such a process keeps running after the
// call.
func WithOneShot() BashOption { return func(c *bashConfig) { c.oneShot = true } }

// Bash returns a tool that runs a shell command at the workspace's
// root, on whichever machine the workspace is, with the environment the
// workspace gives its processes. It is a barrier (agenttool.Barrier):
// a command runs alone in its place in the batch, after every call
// before it and before every call after it, so it never races an edit,
// while the calls on either side of it still overlap each other.
//
// Its facts claim is what a call would touch, from the same analysis the
// policy's bash rules read (BashSubjects), and, for a line the analysis
// allows unasked, the arguments carrying the stamp of that plan and of
// those facts: the tool then runs only that plan, and only while the
// line still touches what it was allowed on (command). A line outside
// the analysis that writes through a redirect carries the stamp of the
// files its redirects write, and runs as typed only while they are the
// same.
func Bash(f *Files, opts ...BashOption) agenttool.Tool {
	var cfg bashConfig
	for _, o := range opts {
		o(&cfg)
	}
	an := &Analyzer{Files: f, MaxFile: cfg.maxFile}
	return exactArgs[BashArgs](bashTool(f, cfg, agenttool.WithFacts(func(ctx context.Context, args json.RawMessage) (agenttool.Facts, error) {
		calls, rewrite, err := bashFacts(ctx, an, args, true)
		return agenttool.Facts{Calls: calls, Rewrite: rewrite}, err
	})))
}

func bashTool(f *Files, cfg bashConfig, claim agenttool.Option) agenttool.Tool {
	desc := "Run a bash command in the working directory (the workspace root) and return its combined output and exit code. For builds, tests, git and other programs, not for looking at files: use read (not cat, sed -n, head, tail, wc), grep (not grep, rg), glob (not find) and ls (not ls). Call several tools in one response rather than chaining looks with && or ;. Give paths relative to the workspace root, or absolute inside it, rather than cd."
	if cfg.oneShot {
		desc += " " + oneShotSentence
	}
	return agenttool.New("bash", desc,
		func(ctx context.Context, in BashArgs) (agenttool.Result, error) {
			if strings.TrimSpace(in.Command) == "" {
				return agenttool.Result{}, errors.New("command is required")
			}
			timeout := in.Limit()
			cmd, plan, err := command(ctx, &Analyzer{Files: f, MaxFile: cfg.maxFile}, in)
			if err != nil {
				return agenttool.Result{}, err
			}
			out := &capWriter{max: maxBashBytes, redact: plan}
			cmd.Stream = io.MultiWriter(out, &progressWriter{ctx: ctx})
			cmd.Timeout = timeout
			res, runErr := f.Workspace().Exec(ctx, cmd)

			var b strings.Builder
			failed := false
			b.WriteString(out.String())
			if b.Len() > 0 && !strings.HasSuffix(b.String(), "\n") {
				b.WriteByte('\n')
			}
			switch {
			case errors.Is(runErr, fs.ErrNotExist):
				// The workspace has no bash: a program not found is
				// not-exist on every backend and over every wire
				// (agentworkspace RFC 0001 §5); the Dir is the root,
				// which exists. Said to the model as the call's output,
				// so it can go on with the file tools rather than retry
				// a shell it does not have. No sh in its place: the
				// analyzer and the stamp read bash's grammar.
				return agenttool.Text(noBashOutput), nil
			case errors.Is(runErr, workspace.ErrCutShort):
				// The command itself exited, and something it left
				// running still holds its output: the call ends with
				// what came and the command's status, and the model
				// learns the job outlives it.
				code := 0
				if res != nil {
					code = res.ExitCode
				}
				note := backgroundNote
				if cfg.oneShot {
					note = oneShotNote
				}
				fmt.Fprintf(&b, note, code)
				failed = code != 0
			case runErr != nil:
				return agenttool.Result{}, runErr
			case res.TimedOut:
				fmt.Fprintf(&b, "[killed after %s]", timeout)
				failed = true
			default:
				fmt.Fprintf(&b, "[exit %d]", res.ExitCode)
				failed = res.ExitCode != 0
			}
			// The text says how it ended; the flag says the command
			// failed (a non-zero status, a signal's among them, or the
			// timeout), whatever else it left running.
			result := agenttool.Text(b.String())
			result.IsError = failed
			return result, nil
		}, agenttool.WithBarrier(), claim)
}

// backgroundNote, given the command's exit code, ends the output of a
// command that exited while a job it started in the background still
// held its output open.
const backgroundNote = "[exit %d; a process it left running in the background still holds its output and keeps running after this call; send a background job's output to a file (cmd > job.log 2>&1 &) so the call does not wait on it]"

// oneShotSentence is what a bash tool built WithOneShot adds to its
// description, and oneShotNote is backgroundNote in that case.
const oneShotSentence = "A command's processes end when the call returns: anything it leaves running, including a job started with `&`, is killed. Do not use setsid or nohup to escape that. So let a command finish, write long output to a file, and do not start servers with `&`."

const oneShotNote = "[exit %d; this call's processes end when the call returns; anything it leaves running, including a job started with `&`, is killed; do not use setsid or nohup to escape that; so let a command finish, write long output to a file, and do not start servers with `&`]"

// noBashOutput is what bash says in a workspace that has no bash.
const noBashOutput = "Error: this workspace has no bash, so no command can run here; read, write and edit still work."

// progressWriter reports a command's output as it arrives: as
// [agenttool.Progress] the window since the last report, at most one
// report per progressEvery, so the terminal client shows the command
// running instead of waiting for it to end. A report reaches the
// fronts of the run only, never the model or the session record, so it
// is not redacted where the result of an auto-allowed command is: what
// is on the user's own screen is what their command printed.
type progressWriter struct {
	ctx context.Context

	mu    sync.Mutex
	since []byte    // the output since the last report, its last progressBytes
	last  time.Time // when the last report went, zero before the first
}

func (w *progressWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	w.since = append(w.since, p...)
	if len(w.since) > progressBytes {
		w.since = append(w.since[:0], w.since[len(w.since)-progressBytes:]...)
	}
	var window string
	if w.last.IsZero() || time.Since(w.last) >= progressEvery {
		// Copy: the next write reuses the slice while the report
		// travels without the lock.
		window = string(w.since)
		w.since, w.last = w.since[:0], time.Now()
	}
	w.mu.Unlock()
	if window != "" {
		agenttool.Progress(w.ctx, agenttool.Result{
			Output: openresponses.FunctionCallOutputData{Text: window},
		})
	}
	return len(p), nil
}

// command is what runs a bash call, and in which environment.
//
// A line the analysis allows unasked carries the stamp of its plan and
// of the facts the policy decided it on (StampArgs, planStamp), whether
// the policy then allowed it or a person approved it when a rule asked.
// It runs only if the line, analysed again now, is still auto-allowed
// to that plan on those facts: as the plan rendered, every word quoted
// and --no-ext-diff --no-textconv added to git diff, log and show, in an
// environment with autoEnv added. If the line has changed since,
// because a file is different, a path it reads or cds into leads
// somewhere else (notes.txt is a link to .env now) or the repository's
// git config now names a program, the call fails with errChanged, and
// the original line is never run instead. What is left is the moment
// between this analysis and bash's own opens. plan says the call runs
// a plan, whose output has URL credentials taken out.
//
// A line outside the analysis that writes through a redirect carries,
// once the policy lets it run, the stamp of the line and of the files
// its redirects write (lineStamp): it runs as typed only if they are
// still those files, so a target that has become a link to .env since
// the yes fails with errChanged. A call without a stamp, any other line
// a person approved or a rule allowed, or one run with no policy, is
// bash -c exactly as given, in the workspace's environment, the user's
// minus its credential variables: their hooks, their sshCommand and their
// GIT_CONFIG_* are theirs. Their CDPATH alone is emptied, here and in a
// plan.
func command(ctx context.Context, an *Analyzer, in BashArgs) (cmd workspace.Command, plan bool, err error) {
	// Without the person's CDPATH, a relative cd goes where the check read it to.
	env := []string{"CDPATH="}
	asTyped := workspace.Command{Args: []string{"bash", "-c", in.Command}, Env: env}
	if in.Stamp == "" {
		return asTyped, false, nil
	}
	c := an.Check(ctx, in.Command)
	if c.Auto && hmac.Equal([]byte(stampOfCheck(c)), []byte(in.Stamp)) {
		return workspace.Command{Args: []string{"bash", "-c", c.Render()}, Env: append(autoEnv(), env...)}, true, nil
	}
	if c.Parsed {
		return workspace.Command{}, false, errChanged
	}
	calls, _, writes, err := bashCalls(ctx, an, in.Command)
	if err != nil || !writes || !hmac.Equal([]byte(lineStamp(in.Command, calls)), []byte(in.Stamp)) {
		return workspace.Command{}, false, errChanged
	}
	return asTyped, false, nil
}

// capWriter keeps the first and the last max/2 bytes written to it and
// counts the rest between them, so the output of a command is bounded in
// memory and its end, where a build or a test says what failed, is
// kept.
type capWriter struct {
	redact  bool
	mu      sync.Mutex
	max     int
	buf     bytes.Buffer // the head
	tail    []byte       // the last bytes after the head, at most max/2
	dropped int
}

func (c *capWriter) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := len(p)
	half := c.max / 2
	if room := half - c.buf.Len(); room > 0 {
		k := min(room, len(p))
		c.buf.Write(p[:k])
		p = p[k:]
	}
	c.tail = append(c.tail, p...)
	if over := len(c.tail) - (c.max - half); over > 0 {
		c.dropped += over
		c.tail = append(c.tail[:0], c.tail[over:]...)
	}
	return n, nil
}

func (c *capWriter) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.buf.String()
	if c.dropped > 0 {
		s += fmt.Sprintf("\n... [%d bytes left out] ...\n", c.dropped)
	}
	s += string(c.tail)
	if c.redact {
		// The tail goes through the same redaction as the head.
		s = redactUserinfo(s)
	}
	return s
}

var userinfo = regexp.MustCompile(`(://)[^/@\s]+@`)

// redactUserinfo replaces the user:password@ or token@ of a URL.
func redactUserinfo(s string) string { return userinfo.ReplaceAllString(s, "${1}***@") }
