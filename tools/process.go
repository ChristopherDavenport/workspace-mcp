package tools

// The background tool: a server or a watcher the model starts in the
// workspace and comes back to, which bash, whose call ends with its
// command, cannot hold. Its processes are the session's tools': they
// end when the tools are closed, with the session (agentworkspace RFC
// 0001 §8 then ends what they started).

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/ChristopherDavenport/agenttool"
	tasktools "github.com/ChristopherDavenport/agentturn/tools/tasks"
	workspace "github.com/ChristopherDavenport/agentworkspace"
)

// ProcessTool is the background tool's name.
const ProcessTool = "background"

const (
	// maxProcesses is the most processes one session's tool holds
	// running at once.
	maxProcesses = 8
	// processKeep is the most of a process's output kept, its last
	// bytes; processShow the most one output call returns.
	processKeep = 256 << 10
	processShow = 16 << 10
)

// startSettle is how long start waits for a process's end before it
// answers.
var startSettle = time.Second

// stopWait is how long stop, and the tool's close, wait for a process
// they ended to be reported ended.
var stopWait = 5 * time.Second

// closeWait is how long the tool's close waits for the workspace to end a
// process, longer than any end it bounds itself: Local's takes some 6 seconds
// of a process that ignores every signal it may.
var closeWait = 20 * time.Second

// waitDefault is how long a wait call waits when it names no timeout,
// and waitMost the longest it may name: a call held much longer drops
// some transports (an MCP client's request timeout), and the end comes
// as a notice anyway.
const (
	waitDefault = 60
	waitMost    = 120
)

// ProcessArgs are the background tool's arguments, every action's, which
// the model is offered WithoutTasks: nothing else there lists, reads, waits
// for or stops what it started. Without that option it is offered start
// alone (startArgs): under a harness that takes tasks the task tools do
// the rest, and a second set of verbs for the same thing competed with them
// when a real model was given both. There list, output, wait and stop are
// refused under a harness that takes tasks and answer under one that does
// not.
type ProcessArgs struct {
	Action  string `json:"action" enum:"start,list,output,wait,stop" desc:"start a command in the background, list the processes, read a process's new output, wait for one to end, or stop one"`
	Command string `json:"command,omitempty" desc:"For start: the bash command line to run, decided as bash's would be"`
	ID      int    `json:"id,omitempty" desc:"For output, wait and stop: the process's id, as start and list give it"`
	Timeout int    `json:"timeout_seconds,omitempty" desc:"For wait: the most seconds to wait, 1 to 120 (default 60)"`
	// Stamp is set by the harness when the policy allowed the command without
	// asking; a value the harness did not set makes the call fail.
	Stamp string `json:"stamp,omitempty" desc:"Set by the harness; leave it out"`
}

// startArgs are the arguments the model is offered where a process becomes a
// task: start only.
type startArgs struct {
	Action  string `json:"action" enum:"start" desc:"start: run the command in the background"`
	Command string `json:"command" desc:"the bash command line to run, decided as bash's would be"`
	Stamp   string `json:"stamp,omitempty" desc:"Set by the harness; leave it out"`
}

// ExitNotice is what the background tool says of a process that ended
// on its own, to the function WithExitNotice gives: everything the host
// needs to tell the session, and none of it framed, since the host
// frames it (a process's output is untrusted text).
type ExitNotice struct {
	// ID is the process's id, as start and list give it.
	ID int
	// Command is the command line the model started, whole.
	Command string
	// Status is the exit status, and Err what Wait said beside it, nil
	// for a plain exit.
	Status int
	Err    error
	// Duration is how long it ran.
	Duration time.Duration
	// Tail is the last bytes of the output the model has not read, at
	// most NoticeTail, with credentials in URLs removed where the call
	// was one the policy auto-allowed, as output calls remove them. Cut
	// is how many bytes of unread output were left out before it.
	Tail string
	Cut  int64
	// Call is the call_id of the start call that began the process, so a
	// front can link the notice to the call; "" when there was none.
	Call string
}

// NoticeTail is the most of a process's unread output an ExitNotice, and
// the result of a task's process, carries. It is what is delivered of the
// output once the process has ended.
const NoticeTail = 16 << 10

// ProcessOption configures the background tool.
type ProcessOption func(*processes)

// WithExitNotice calls fn, on its own goroutine's, once for each
// process that ends on its own: not one the model stopped, not one
// still running when the tool closes, and not one whose end a call
// already told the model (a process that ended within start's settle,
// or while a wait call waited on it). The model's own list and output calls do not change
// whether fn is called. fn must not block long: it runs where the
// process's wait ended, and the tool's close waits for it.
func WithExitNotice(fn func(ExitNotice)) ProcessOption {
	return func(p *processes) { p.notice = fn }
}

// WithOwner has the tool ask fn, of each start call's context, whose
// the process is, which ProcessInfo.Owner then says: "" is the host's
// main conversation. One tool holds the processes of every agent of a
// session, and a host tells each agent only its own.
func WithOwner(fn func(context.Context) string) ProcessOption {
	return func(p *processes) { p.owner = fn }
}

// WithoutTasks has the tool's calls make no tasks, as where its tools
// are served over a connection that takes none (HTTP): a process still
// running after the start call's settle runs on with no task, so no message
// comes when it ends, and there are no task tools to reach it with. So the
// model is offered every action (ProcessArgs), and the description says how
// a process is read, waited for and stopped with them.
func WithoutTasks() ProcessOption {
	return func(p *processes) { p.noTasks = true }
}

// WithList attaches l to the tool, so l reads the processes it holds.
// One list is attached to one tool; attaching it to a second moves it.
func WithList(l *ProcessList) ProcessOption {
	return func(p *processes) {
		l.mu.Lock()
		l.p = p
		l.mu.Unlock()
	}
}

// ProcessInfo is one background process as a ProcessList gives it.
type ProcessInfo struct {
	// ID is the process's id, as start and list give it.
	ID int
	// Command is the command line the model started, whole.
	Command string
	// Started is when it started.
	Started time.Time
	// Task says its start call's harness takes tasks (agenttool RFC
	// 0002), so its end is the call's late result and the harness
	// counts it among its tasks.
	Task bool
	// Owner is whose process it is, as WithOwner's function said of the
	// start call's context; "" without one, and for the main
	// conversation.
	Owner string
}

// ProcessList reads, and only reads, the processes a background tool
// holds (WithList), for the host that tells the model, request by
// request, what it still has running, and for a status line: the
// call that started a process scrolls back, or is compacted away, while
// it runs. The zero value lists nothing until it is attached.
type ProcessList struct {
	mu sync.Mutex
	p  *processes
}

// Running is the processes still running, by id: not one that ended,
// was stopped or was ended by the tool's close.
func (l *ProcessList) Running() []ProcessInfo {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	p := l.p
	l.mu.Unlock()
	if p == nil {
		return nil
	}
	p.mu.Lock()
	var out []ProcessInfo
	for _, r := range p.byID {
		if !r.exited() {
			out = append(out, ProcessInfo{ID: r.id, Command: r.command, Started: r.started, Task: r.asTask, Owner: r.owner})
		}
	}
	p.mu.Unlock()
	slices.SortFunc(out, func(a, b ProcessInfo) int { return a.ID - b.ID })
	return out
}

// Process returns the background tool over f's workspace, which must be a
// workspace.Starter for start. A start is decided as a bash call of its
// command (the same analysis, the same rules and the same stamp), and
// list, output, wait and stop touch only the processes this tool started;
// its facts claim says so. The model is offered start alone, since the task
// tools do the rest, or, WithoutTasks, every action (see ProcessArgs).
// Closing the tool stops every process it holds.
func Process(f *Files, maxFile int64, opts ...ProcessOption) agenttool.Tool {
	p := &processes{f: f, an: &Analyzer{Files: f, MaxFile: maxFile}, byID: map[int]*proc{}}
	for _, o := range opts {
		o(p)
	}
	p.ctx, p.cancel = context.WithCancel(context.Background())
	desc := "Run a long-lived command in the background in the working directory: a dev server, a watcher, or a long build, test run or release. " +
		"Use it instead of `cmd &` in bash. A command that ends within a second answers here; one still running becomes a task: " +
		"its end, with its exit status and the output you have not read, comes to you by itself as a message, so never sleep in bash to poll it. " +
		"To wait for it, end your turn: its end wakes you. Look at its output early with " + tasktools.OutputTool + ", " +
		"stop it with " + tasktools.CancelTool + ", and list it with " + tasktools.ListTool + ". Processes end with the session."
	claims := []agenttool.Option{agenttool.WithFacts(p.facts), agenttool.WithBarrier(), agenttool.WithCloser(p.close),
		agenttool.WithTaskResumer(p.resume)}
	t := agenttool.New(ProcessTool, desc,
		func(ctx context.Context, in startArgs) (agenttool.Result, error) {
			return p.run(ctx, ProcessArgs{Action: in.Action, Command: in.Command, Stamp: in.Stamp})
		}, claims...)
	if p.noTasks {
		t = agenttool.New(ProcessTool, noTasksDesc, p.run, claims...)
	}
	fields := jsonFields(reflect.TypeFor[ProcessArgs]())
	return agenttool.Wrap(t, func(ctx context.Context, c agenttool.Call) (agenttool.Result, error) {
		if err := exactKeys(c.Args, fields...); err != nil {
			return agenttool.Result{}, err
		}
		var in ProcessArgs
		if err := json.Unmarshal(c.Args, &in); err != nil {
			return agenttool.Result{}, err
		}
		if in.Action == "start" {
			return t.Execute(ctx, c)
		}
		// Under tasks the task tools are the one set of verbs. Where a call
		// makes no task these are, whether the model is offered them
		// (WithoutTasks) or not.
		if p.makesTasks(ctx) {
			return agenttool.Result{}, fmt.Errorf("action %q: the background tool only starts; a process still running is a task: "+
				"%s lists it, %s reads it, %s stops it, and ending your turn waits for it", in.Action, tasktools.ListTool, tasktools.OutputTool, tasktools.CancelTool)
		}
		return p.run(ctx, in)
	})
}

// noTasksDesc is the description WithoutTasks. No task is made, so it
// promises no message and names no task tool.
const noTasksDesc = "Run a long-lived command in the background in the working directory: a dev server, a watcher, or a long build, test run or release. " +
	"Use it instead of `cmd &` in bash. start answers with the end of a command that ends within a second; one still running runs on, and the answer gives its id. " +
	"list shows the processes, output gives what one has printed since you last read it, stop ends one, " +
	"and wait holds the call until one ends, at most 120 seconds. " +
	"No message comes when a process ends: go on with other work and look at it when you need it, or wait for it, and do not poll it in a loop. " +
	"Processes end with the session."

// makesTasks says a call under ctx makes a task of a process that runs on: its
// harness takes tasks (agenttool RFC 0002), and the tool was not built
// WithoutTasks.
func (p *processes) makesTasks(ctx context.Context) bool {
	_, ok := agenttool.TasksFrom(ctx)
	return ok && !p.noTasks
}

type processes struct {
	f      *Files
	an     *Analyzer
	ctx    context.Context
	cancel context.CancelFunc

	// notice is told of a process that ended on its own, or nil.
	notice func(ExitNotice)
	// owner says whose process a start call's is (WithOwner), or nil.
	owner func(context.Context) string
	// noTasks is WithoutTasks: no task is made, and every action is offered.
	noTasks bool

	mu     sync.Mutex
	next   int
	byID   map[int]*proc
	closed bool
	// noticing counts the notices in flight, which close waits for
	// (never the processes themselves, which it lets go after stopWait).
	noticing sync.WaitGroup
}

// proc is one started process and what it printed.
type proc struct {
	id      int
	command string
	// call is the start call's call_id, which the exit notice carries;
	// "" when the start had no call on its context.
	call    string
	started time.Time
	p       workspace.Process

	// owner is whose process it is (WithOwner), "" for the main
	// conversation's; set before the process is listed.
	owner string

	// rec is the start call's context without its cancellation, which
	// keeps the recorder and the call, so the ended record is filed
	// beside the call that started it (agenttool.Background).
	rec context.Context
	// endOnce writes the ended record once, by whichever path the
	// process ends; endReason is what stop or close say ended it, ""
	// for an end of its own.
	endOnce   sync.Once
	endReason string

	// redact says it runs an auto-allowed plan, whose output loses a
	// URL's credentials, as bash's does.
	redact bool

	// asTask says the start call's harness takes tasks (agenttool RFC
	// 0002): a process still running after the settle becomes a task,
	// whose late result is its end, so it gets no exit notice and
	// writes no "process" records of its own (the task's records stand
	// for them). tee is the task's writer (agenttool.TaskWriter), which
	// its output is copied to; it is guarded by mu.
	asTask bool
	tee    io.Writer

	mu      sync.Mutex
	out     []byte // the last processKeep bytes of its output
	total   int64  // every byte it printed
	read    int64  // what output calls have returned, by total
	done    chan struct{}
	status  int
	waitErr error
	// holds counts the calls waiting on the process's end, start's
	// settle and each wait: an end while one waits is reported by its
	// call's result, not by a notice. stopped is set by stop and close,
	// whose results say the end. finished is set with the status, under
	// mu, so a waiting call can tell an end that came as it gave up.
	holds             int
	stopped, finished bool
	ended             time.Time
}

func (r *proc) Write(b []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.out = append(r.out, b...)
	if len(r.out) > processKeep {
		r.out = slices.Clone(r.out[len(r.out)-processKeep:])
	}
	r.total += int64(len(b))
	if r.tee != nil {
		_, _ = r.tee.Write(b)
	}
	return len(b), nil
}

// teeTo copies the output to w from now on, after what is kept so far,
// so the task's output is the process's whole (as far as kept). An
// auto-allowed plan's output loses a URL's credentials on the way.
func (r *proc) teeTo(w io.Writer) {
	if w == io.Discard {
		return
	}
	if r.redact {
		w = &redactWriter{w: w}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	_, _ = w.Write(r.clean(r.out, r.dropped()))
	r.tee = w
}

// redactWriter is w with a URL's credentials taken out of what is
// written (redactUserinfo). A write that ends inside what may be a URL's
// credentials is held from there until the next says whether it was, so
// that a URL split between two writes shows none; what is held when the
// output ends is in the process's result.
type redactWriter struct {
	w    io.Writer
	held []byte
}

// openUserinfo is an end of text that may be the start of a URL's
// credentials (userinfo), and heldMost the most of one that is held.
var openUserinfo = regexp.MustCompile(`:(/(/[^/@\s]*)?)?$`)

const heldMost = 4 << 10

// openFrom is where in text an unfinished URL's credentials may start, or
// text's length.
func openFrom(text []byte) int {
	if at := openUserinfo.FindIndex(text); at != nil && len(text)-at[0] <= heldMost {
		return at[0]
	}
	return len(text)
}

// cutUserinfo is the rest of a URL's credentials that a cut fell inside.
var cutUserinfo = regexp.MustCompile(`^[^/@\s]+@`)

// dropped says the output's first bytes are no longer kept.
func (r *proc) dropped() bool { return r.total > int64(len(r.out)) }

// clean is text of the process's output with the credentials of its URLs
// taken out where the call was auto-allowed; cut says that text starts
// where output before it was dropped, which may be inside one.
func (r *proc) clean(text []byte, cut bool) []byte {
	if !r.redact {
		return text
	}
	if cut {
		text = cutUserinfo.ReplaceAll(text, []byte("***@"))
	}
	return []byte(redactUserinfo(string(text)))
}

func (rw *redactWriter) Write(b []byte) (int, error) {
	text := append(rw.held, b...)
	rw.held = nil
	if at := openFrom(text); at < len(text) {
		rw.held, text = slices.Clone(text[at:]), text[:at]
	}
	_, err := io.WriteString(rw.w, redactUserinfo(string(text)))
	return len(b), err
}

// facts claims a start as bash's calls for its command, and its stamp
// for the arguments; list, output, wait and stop as the call itself, which
// the process rules match by action.
func (p *processes) facts(ctx context.Context, args json.RawMessage) (agenttool.Facts, error) {
	if err := exactKeys(args, "action", "command", "id", "timeout_seconds", StampField); err != nil {
		return agenttool.Facts{}, err
	}
	var in ProcessArgs
	if err := json.Unmarshal(args, &in); err != nil {
		return agenttool.Facts{}, err
	}
	if in.Action != "start" {
		return agenttool.Facts{}, nil
	}
	bargs, err := json.Marshal(map[string]string{"command": in.Command})
	if err != nil {
		return agenttool.Facts{}, err
	}
	calls, rewrite, err := bashFacts(ctx, p.an, bargs, true)
	if err != nil {
		return agenttool.Facts{}, err
	}
	// Stages bash's claim gives as the claiming tool's are bash's here,
	// so bash's rules decide the line.
	for i := range calls {
		if calls[i].Tool == "" {
			calls[i].Tool = "bash"
		}
	}
	// rewrite is bashFacts' arguments, with the stamp in its field.
	var stamped map[string]json.RawMessage
	var value string
	if rewrite == nil || json.Unmarshal(rewrite, &stamped) != nil || json.Unmarshal(stamped[StampField], &value) != nil || value == "" {
		return agenttool.Facts{Calls: calls}, nil
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(args, &m); err != nil {
		return agenttool.Facts{}, err
	}
	s, _ := json.Marshal(value)
	m[StampField] = s
	out, err := json.Marshal(m)
	return agenttool.Facts{Calls: calls, Rewrite: out}, err
}

// run answers a call: a start's result may carry a task (agenttool RFC
// 0002); every other action's is text.
func (p *processes) run(ctx context.Context, in ProcessArgs) (agenttool.Result, error) {
	if in.Action == "start" {
		return p.start(ctx, in)
	}
	text, err := p.runText(ctx, in)
	res := agenttool.Text(text)
	if err == nil && in.Action != "list" {
		// output, wait and stop report an end when the process has ended.
		if r, gerr := p.get(in.ID); gerr == nil {
			res.IsError = r.failed()
		}
	}
	return res, err
}

func (p *processes) runText(ctx context.Context, in ProcessArgs) (string, error) {
	switch in.Action {
	case "list":
		return p.list(), nil
	case "output":
		r, err := p.get(in.ID)
		if err != nil {
			return "", err
		}
		return r.report(true), nil
	case "wait":
		r, err := p.get(in.ID)
		if err != nil {
			return "", err
		}
		return r.wait(ctx, in.Timeout, r.asTask || p.notice != nil)
	case "stop":
		r, err := p.get(in.ID)
		if err != nil {
			return "", err
		}
		r.mu.Lock()
		r.stopped = true
		if r.endReason == "" {
			r.endReason = "stopped"
		}
		r.mu.Unlock()
		r.p.Close()
		select {
		case <-r.done:
		case <-time.After(stopWait):
			// The model stopped it: its row ends here, whatever the
			// workspace says later.
			r.end("stopped")
			return r.report(true) + "\n[stopped, but the workspace did not say it ended]", nil
		}
		return r.report(true), nil
	}
	return "", fmt.Errorf("action %q: want start, list, output, wait or stop", in.Action)
}

func (p *processes) start(ctx context.Context, in ProcessArgs) (agenttool.Result, error) {
	if strings.TrimSpace(in.Command) == "" {
		return agenttool.Result{}, errors.New("command is required to start a process")
	}
	st, ok := p.f.Workspace().(workspace.Starter)
	if !ok {
		return agenttool.Result{}, errors.New("this workspace cannot run a process in the background; run the command with bash")
	}
	cmd, plan, err := command(ctx, p.an, BashArgs{Command: in.Command, Stamp: in.Stamp})
	if err != nil {
		return agenttool.Result{}, err
	}
	p.mu.Lock()
	running := 0
	for _, r := range p.byID {
		if !r.exited() {
			running++
		}
	}
	switch {
	case p.closed:
		p.mu.Unlock()
		return agenttool.Result{}, errors.New("the session's tools are closed")
	case running >= maxProcesses:
		p.mu.Unlock()
		return agenttool.Result{}, fmt.Errorf("%d processes are running; stop one first", running)
	}
	p.next++
	asTask := p.makesTasks(ctx)
	r := &proc{id: p.next, command: in.Command, started: time.Now(), done: make(chan struct{}), redact: plan, holds: 1, asTask: asTask}
	if c, ok := agenttool.CallFrom(ctx); ok {
		r.call = c.ID
	}
	if p.owner != nil {
		r.owner = p.owner(ctx)
	}
	p.byID[r.id] = r
	p.mu.Unlock()

	cmd.Stream = r
	// It outlives the call that started it: it ends with stop, or the
	// tool's close.
	proc, err := st.Start(p.ctx, cmd)
	if err != nil {
		p.mu.Lock()
		delete(p.byID, r.id)
		p.mu.Unlock()
		return agenttool.Result{}, err
	}
	// Under r.mu: the tool's close reads it, and r is in byID already.
	r.mu.Lock()
	r.p = proc
	r.mu.Unlock()
	proc.Stdin().Close()
	// The call's row shows it running until the ended record, which the
	// goroutine below writes however it ends.
	// Under tasks the task's records stand for the process's own.
	if !asTask {
		r.rec = context.WithoutCancel(ctx)
		_ = agenttool.BackgroundStart(ctx, "process", strconv.Itoa(r.id))
	}
	go func() {
		io.Copy(r, proc.Stdout())
		status, err := proc.Wait()
		r.mu.Lock()
		r.status, r.waitErr, r.finished, r.ended = status, err, true, time.Now()
		notify := p.notice != nil && r.holds == 0 && !r.stopped && !r.asTask
		if notify {
			// Counted under the lock close takes to set stopped, so
			// close's wait sees it.
			p.noticing.Add(1)
		}
		reason := r.endReason
		r.mu.Unlock()
		if reason == "" {
			reason = exitReason(status, err)
		}
		// Before done, so close's wait for it covers the write.
		r.end(reason)
		close(r.done)
		if notify {
			p.notice(r.exitNotice())
			p.noticing.Done()
		}
	}()
	select {
	case <-r.done:
	case <-time.After(startSettle):
	case <-ctx.Done():
	}
	if r.release() {
		// It ended as the wait gave up, with no notice: say so here.
		<-r.done
		return r.endResult(r.report(true)), nil
	}
	if !asTask {
		return r.endResult(r.report(true)), nil
	}
	// Still running under a harness that takes tasks: the rest of its
	// life is a task, whose late result is its end.
	return p.startTask(ctx, r)
}

// startTask hands back r's rest as a task (agenttool.RunAsTaskFunc): the
// immediate result is the output so far and the guidance; the work
// waits for the end and returns it, or ends the process when the task
// is cancelled (task_cancel, background stop, the session's close).
// The task says what it runs (agenttool.TaskAbout), and its message is the
// last line of the output, once there is one.
func (p *processes) startTask(ctx context.Context, r *proc) (agenttool.Result, error) {
	ctx = agenttool.ContextWithTaskAbout(ctx, r.command)
	// The task's started record carries the process's ref, what a later
	// harness needs to end it if this one dies without closing it.
	if ref, ok := workspace.RefOf(r.p); ok {
		ctx = agenttool.ContextWithTaskRef(ctx, ref)
	}
	return agenttool.RunAsTaskFunc(ctx, func(tctx context.Context) (agenttool.Result, error) {
		r.teeTo(agenttool.TaskWriter(tctx))
		stop := r.showLastLine(tctx)
		defer stop()
		select {
		case <-r.done:
		case <-tctx.Done():
			r.mu.Lock()
			r.stopped = true
			if r.endReason == "" {
				r.endReason = "cancelled"
			}
			r.mu.Unlock()
			r.p.Close()
			select {
			case <-r.done:
			case <-time.After(stopWait):
			}
			return agenttool.Result{}, tctx.Err()
		}
		return r.endResult(r.lateResult()), nil
	}, func(t agenttool.Task) agenttool.Result {
		return agenttool.Text(r.report(true) + "\n" + tasktools.Started(fmt.Sprintf("Background process [%d]", r.id), t.ID()))
	})
}

// taskLineEvery is how often a task's message is brought up to date with
// the last line of its process's output while the process runs;
// taskLineMax is the most bytes of that line a message carries.
const (
	taskLineEvery = 500 * time.Millisecond
	taskLineMax   = 200
)

// showLastLine keeps the message of the task ctx runs under at the last
// line of the process's output. It is looked at every taskLineEvery while
// the process runs, and once more when the returned stop is called, which
// the task does as it ends. The message is set only when the line changed,
// so a quiet process sets nothing.
func (r *proc) showLastLine(ctx context.Context) (stop func()) {
	var shown string
	show := func() {
		if line := r.lastOutputLine(); line != "" && line != shown {
			shown = line
			agenttool.SetTaskMessage(ctx, line)
		}
	}
	halt, halted := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(halted)
		tick := time.NewTicker(taskLineEvery)
		defer tick.Stop()
		for {
			select {
			case <-tick.C:
				show()
			case <-halt:
				return
			}
		}
	}()
	return func() {
		close(halt)
		<-halted
		show()
	}
}

// lastOutputLine is the last non-empty line of the output the process has
// printed (the kept bytes), as taskLine shows it; "" when none of the kept
// output is a non-empty line.
func (r *proc) lastOutputLine() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	end := len(r.out)
	for end > 0 {
		start := bytes.LastIndexByte(r.out[:end], '\n') + 1
		line := r.out[start:end]
		if r.redact && !r.finished && end == len(r.out) {
			line = line[:openFrom(line)]
		}
		line = r.clean(line, start == 0 && r.dropped())
		if line = bytes.TrimSpace(line); len(line) > 0 {
			return taskLine(string(line))
		}
		end = start - 1
	}
	return ""
}

// taskLine is a line as a task's message shows it: control characters as
// spaces, and cut to taskLineMax bytes at a character boundary.
func taskLine(line string) string {
	line = strings.TrimSpace(strings.Map(func(c rune) rune {
		if unicode.IsControl(c) {
			return ' '
		}
		return c
	}, line))
	if len(line) > taskLineMax {
		cut := taskLineMax
		for cut > 0 && !utf8.RuneStart(line[cut]) {
			cut--
		}
		line = strings.TrimRight(line[:cut], " ")
	}
	return line
}

// failed says the process ended and its end was a failure: a non-zero
// exit status, a signal (a negative status), or a wait error (a timeout
// among them). A process the model or the session stopped did not fail,
// and one still running has not.
func (r *proc) failed() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.finished && !r.stopped && (r.waitErr != nil || r.status != 0)
}

// endResult is text as a result that reports the process's end: the same
// text, flagged isError when the process failed.
func (r *proc) endResult(text string) agenttool.Result {
	res := agenttool.Text(text)
	res.IsError = r.failed()
	return res
}

// lateResult is the process's end as its task's result: its state line
// and the tail of the output the model has not read, as an exit notice
// carries it.
func (r *proc) lateResult() string {
	n := r.exitNotice()
	var b strings.Builder
	fmt.Fprintf(&b, "[%d] exited %d after %s: %s", n.ID, n.Status, n.Duration.Round(time.Second), oneLineCommand(n.Command))
	if n.Err != nil {
		fmt.Fprintf(&b, " (%v)", n.Err)
	}
	switch {
	case n.Cut > 0:
		fmt.Fprintf(&b, "\n[%d bytes of unread output left out; the last %d follow]\n", n.Cut, len(n.Tail))
	case n.Tail != "":
		b.WriteByte('\n')
	default:
		b.WriteString("\n[no unread output]")
	}
	b.WriteString(n.Tail)
	return strings.TrimRight(b.String(), "\n")
}

// release ends one call's hold on the process's end, and says whether
// it had ended by then, when the call's result, not a notice, must
// report it.
func (r *proc) release() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.holds--
	return r.finished
}

// wait waits for the process to end, at most secs seconds (waitDefault
// when zero), and reports it as output does. An end it sees is its to
// report, so no notice follows; when the time passes first it says the
// process still runs, and, where told says a message will tell of the end
// (its task's result, or a notice), that it will.
func (r *proc) wait(ctx context.Context, secs int, told bool) (string, error) {
	switch {
	case secs == 0:
		secs = waitDefault
	case secs < 0 || secs > waitMost:
		return "", fmt.Errorf("timeout_seconds %d: want 1 to %d", secs, waitMost)
	}
	r.mu.Lock()
	ended := r.finished
	if !ended {
		r.holds++
	}
	r.mu.Unlock()
	if ended {
		// It ended before this call: its end was the start's, a stop's or
		// a notice's to tell, so this reports what is left unread.
		<-r.done
		return r.report(true), nil
	}
	t := time.NewTimer(time.Duration(secs) * time.Second)
	defer t.Stop()
	select {
	case <-r.done:
	case <-t.C:
	case <-ctx.Done():
	}
	if r.release() {
		<-r.done
		return r.report(true), nil
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if !told {
		return r.report(true) + fmt.Sprintf("\n[still running after %ds]", secs), nil
	}
	return r.report(true) + fmt.Sprintf("\n[still running after %ds; its end comes to you as a message, or wait again]", secs), nil
}

// end writes the process's ended record, once, with reason.
func (r *proc) end(reason string) {
	r.endOnce.Do(func() {
		if r.rec != nil {
			_ = agenttool.BackgroundEnd(r.rec, "process", strconv.Itoa(r.id), reason)
		}
	})
}

// exitReason says how a process ended on its own, for its ended record.
func exitReason(status int, err error) string {
	switch {
	case err != nil:
		return "ended: " + err.Error()
	case status < 0:
		return "killed by signal"
	}
	return "exited " + strconv.Itoa(status)
}

func (p *processes) get(id int) (*proc, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	r, ok := p.byID[id]
	if !ok {
		return nil, fmt.Errorf("no process %d", id)
	}
	return r, nil
}

func (p *processes) list() string {
	p.mu.Lock()
	ids := make([]int, 0, len(p.byID))
	for id := range p.byID {
		ids = append(ids, id)
	}
	p.mu.Unlock()
	if len(ids) == 0 {
		return "no processes"
	}
	slices.Sort(ids)
	var b strings.Builder
	for _, id := range ids {
		r, _ := p.get(id)
		fmt.Fprintf(&b, "%s\n", r.line())
	}
	return strings.TrimRight(b.String(), "\n")
}

func (r *proc) exited() bool {
	select {
	case <-r.done:
		return true
	default:
		return false
	}
}

// line is the process's one-line state.
func (r *proc) line() string {
	state := "running for " + time.Since(r.started).Round(time.Second).String()
	if r.exited() {
		r.mu.Lock()
		state = "exited " + strconv.Itoa(r.status)
		r.mu.Unlock()
	}
	return fmt.Sprintf("[%d] %s: %s", r.id, state, oneLineCommand(r.command))
}

// report is the process's state and the output printed since the last
// report, its last processShow bytes when there is more.
func (r *proc) report(advance bool) string {
	head := r.line()
	r.mu.Lock()
	defer r.mu.Unlock()
	fresh := r.total - r.read
	if fresh > int64(len(r.out)) {
		fresh = int64(len(r.out))
	}
	text := r.out[int64(len(r.out))-fresh:]
	upTo := r.total
	if r.redact && !r.finished {
		// The next report has the rest of a URL that is not all here yet.
		at := openFrom(text)
		upTo -= int64(len(text) - at)
		text = text[:at]
	}
	text = r.clean(text, r.dropped() && fresh == int64(len(r.out)))
	cut := 0
	if len(text) > processShow {
		cut = len(text) - processShow
		text = text[cut:]
	}
	if advance {
		r.read = upTo
	}
	var b strings.Builder
	b.WriteString(head)
	switch {
	case cut > 0:
		fmt.Fprintf(&b, "\n[%d bytes of new output left out; the last %d follow]\n", cut, len(text))
	case len(text) > 0:
		b.WriteByte('\n')
	default:
		b.WriteString("\n[no new output]")
	}
	b.Write(text)
	return strings.TrimRight(b.String(), "\n")
}

func oneLineCommand(c string) string {
	c = strings.Join(strings.Fields(c), " ")
	if len(c) > 120 {
		c = c[:120] + "…"
	}
	return c
}

// close stops every process the tool holds, all at once, so that it takes as
// long as the slowest to end, and refuses later starts. Its error names each
// process that the workspace did not end within closeWait, which may run on.
func (p *processes) close() error {
	p.mu.Lock()
	p.closed = true
	all := make([]*proc, 0, len(p.byID))
	for _, r := range p.byID {
		all = append(all, r)
	}
	p.mu.Unlock()
	var wg sync.WaitGroup
	left := make([]error, len(all))
	for i, r := range all {
		// A start still under way sets r.p under r.mu; one not started yet
		// is ended by p.cancel below.
		r.mu.Lock()
		running := r.p
		if running == nil {
			r.mu.Unlock()
			continue
		}
		r.stopped = true
		if r.endReason == "" {
			r.endReason = "session closed"
		}
		r.mu.Unlock()
		wg.Go(func() {
			closed := make(chan struct{})
			go func() {
				defer close(closed)
				running.Close()
			}()
			select {
			case <-closed:
			case <-time.After(closeWait):
				r.end("session closed; it may still run")
				left[i] = fmt.Errorf("background process [%d] was not ended and may still run: %s", r.id, oneLineCommand(r.command))
				return
			}
			// Its output drained and its status read, so a list after the
			// close says it ended; a wire that never says so is let go, its
			// record ended here.
			select {
			case <-r.done:
			case <-time.After(stopWait):
				r.end("session closed")
			}
		})
	}
	wg.Wait()
	p.cancel()
	p.noticing.Wait()
	return errors.Join(left...)
}

// exitNotice is the process's end as the host is told of it: its
// unread output's tail, marked read.
func (r *proc) exitNotice() ExitNotice {
	r.mu.Lock()
	defer r.mu.Unlock()
	fresh := min(r.total-r.read, int64(len(r.out)))
	text := r.out[int64(len(r.out))-fresh:]
	cut := r.total - r.read - int64(len(text))
	// Before the cut, which may fall inside a URL's credentials.
	text = r.clean(text, r.dropped() && fresh == int64(len(r.out)))
	if len(text) > NoticeTail {
		cut += int64(len(text) - NoticeTail)
		text = text[len(text)-NoticeTail:]
	}
	for len(text) > 0 && !utf8.RuneStart(text[0]) {
		text = text[1:]
	}
	r.read = r.total
	return ExitNotice{ID: r.id, Command: r.command, Status: r.status, Err: r.waitErr,
		Duration: r.ended.Sub(r.started), Tail: string(text), Cut: cut, Call: r.call}
}

// resume is the background tool's TaskResumer (agenttool RFC 0002,
// Replay and resume). A process whose harness ended cannot be re-attached,
// since its output went with the process that read it, so the task is
// lost: what its started record's ref names is ended
// (workspace.EndRef), and the error says what was done.
func (p *processes) resume(ctx context.Context, started agenttool.Background) (agenttool.Task, error) {
	const restarted = "the session restarted"
	if len(started.Ref) == 0 {
		return nil, fmt.Errorf("%w: %s", agenttool.ErrTaskLost, restarted)
	}
	ws := p.f.Workspace()
	if ws == nil {
		return nil, fmt.Errorf("%w: %s; no workspace to end its process in", agenttool.ErrTaskLost, restarted)
	}
	what, err := workspace.EndRef(ctx, ws, started.Ref)
	if err != nil {
		return nil, fmt.Errorf("%w: %s; its process was not ended: %v", agenttool.ErrTaskLost, restarted, err)
	}
	return nil, fmt.Errorf("%w: %s; %s", agenttool.ErrTaskLost, restarted, what)
}
