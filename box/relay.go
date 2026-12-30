package box

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"sync"

	"github.com/ChristopherDavenport/agenttool"
	workspace "github.com/ChristopherDavenport/agentworkspace"

	"github.com/ChristopherDavenport/workspace-mcp/check"
	"github.com/ChristopherDavenport/workspace-mcp/handshake"
	"github.com/ChristopherDavenport/workspace-mcp/internal/bind"
	"github.com/ChristopherDavenport/workspace-mcp/internal/taskwrap"
	"github.com/ChristopherDavenport/workspace-mcp/tools"
	"github.com/ChristopherDavenport/workspace-mcp/toolset"
)

// errNoPlace is the error of every call and claim before a place is
// attached.
var errNoPlace = errors.New("no place: call make first")

// relay is the tool records of a place offering's sets: what the place's
// offering serves, as the offering names them, before the place exists.
type relay struct {
	sets []handshake.SetID // the sets, in order, whether or not each has a tool
	// tools are the tools, in the sets' order, as a client that takes MCP Tasks is
	// offered them, and noTasks as one that takes none is: the background tool
	// differs (tools.WithoutTasks). A session is served one of the two (tooling).
	tools, noTasks []bind.Tool
	// refused are the names of the place program's tools that are the box's own tool names
	// (ownTools): they are not relayed, whatever session is served and whichever harness
	// sets it asked for, and the statement says so. They stay in sets and tools, which are
	// what the place's program serves and sameListing compares.
	refused []string
}

// ownTools are the names of every tool the box serves itself, harness sets included and
// whether or not a session is served the set or a configuration has it at all: a relayed
// tool of one of these names is refused at relay, so that it can neither shadow nor be taken
// for a tool of the box's.
var ownTools = []string{
	toolMake, toolReturn, toolAbandon, toolStatus, toolDiscards, toolSweep,
	toolDerive, toolReopen, toolBring, toolLand, toolDrop, toolDerived, toolFetch,
	check.ToolCheck, check.ToolCheckStatus, check.ToolCheckOutput,
	toolServices, toolServiceLogs, toolServiceRestart,
}

// newRelay builds builders over a throwaway workspace in a temporary
// directory, and keeps the records of what they build. The records are
// what a place's offering serves when it serves the same builders. They are
// built twice, in the environment of an MCP client that takes tasks and of one
// that takes none (NoTasks), as the offering builds them (Served), at maxRead,
// the read limit the place's offering serves at (a tool's description names it).
func newRelay(builders []toolset.Builder, maxRead int64) (*relay, error) {
	dir, err := os.MkdirTemp("", "box-relay-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	ws, err := workspace.NewLocal(dir, tools.DefaultEnv(nil))
	if err != nil {
		return nil, err
	}
	defer ws.Close()
	// No harness set of the place's program is asked for, so none is relayed: the box serves
	// only its own harness sets, and what the program calls one never reaches a session.
	listing := func(noTasks bool) ([]handshake.SetID, []bind.Tool, error) {
		x, err := bind.Build(toolset.Env{Workspace: ws, Served: true, NoTasks: noTasks, MaxReadBytes: maxRead}, builders...)
		if err != nil {
			return nil, nil, err
		}
		defer x.Close()
		return x.Sets(), x.Records(), nil
	}
	r := &relay{}
	if r.sets, r.tools, err = listing(false); err != nil {
		return nil, err
	}
	sets, noTasks, err := listing(true)
	if err != nil {
		return nil, err
	}
	// The box serves one Builder for each set, before it knows its client.
	if !slices.Equal(sets, r.sets) {
		return nil, fmt.Errorf("the sets for a client that takes no tasks are %v, not the %v for one that does", sets, r.sets)
	}
	r.noTasks = noTasks
	for _, t := range slices.Concat(r.tools, r.noTasks) {
		if slices.Contains(ownTools, t.Name()) && !slices.Contains(r.refused, t.Name()) {
			r.refused = append(r.refused, t.Name())
		}
	}
	return r, nil
}

// tooling is the listing of a client that takes no tasks, or of one that does.
func (r *relay) tooling(noTasks bool) []bind.Tool {
	if noTasks {
		return r.noTasks
	}
	return r.tools
}

// lazy is the executor of a session's relayed tools. Its tools are the
// relay's records, known before the place exists; its calls, claims and
// tasks go to the place's executor once attach gives it, and fail with
// errNoPlace before that and after detach.
type lazy struct {
	rel *relay

	mu       sync.Mutex
	noTasks  bool          // the session's client takes no tasks: which of the relay's listings it is served
	x        bind.Executor // the place's executor; nil while none is attached
	attached bool          // a place was attached once: a session makes one place

	// guard refuses a call before it is relayed: it returns the refusal's error,
	// or nil. Set once, before the session serves.
	guard func(ctx context.Context, tool string, args []byte) error
	// unavailable says a tool cannot be served from the place (its program does not
	// serve it), at claim time as at call time: an error, or nil.
	unavailable func(tool string) error
}

var (
	_ bind.Executor    = (*lazy)(nil)
	_ bind.Batcher     = (*lazy)(nil)
	_ bind.TaskResumer = (*lazy)(nil)
)

// lazy is a new executor over the relay's tools.
func (r *relay) lazy() *lazy { return &lazy{rel: r} }

// serve says which of the relay's listings the session is served, as its tools
// are built (relay.builders). An offering builds them once when it is made, to
// try them, and again for its session, before that can call one: the last holds.
func (l *lazy) serve(noTasks bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.noTasks = noTasks
}

// takesNoTasks says the session is served the listing of a client that takes none.
func (l *lazy) takesNoTasks() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.noTasks
}

// attach gives l the place's executor. A second attach is an error, even
// after detach: a session makes one place.
func (l *lazy) attach(x bind.Executor) error {
	if x == nil {
		return errors.New("box: no place's executor to attach")
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.attached {
		return errors.New("box: a place is already attached to this session")
	}
	l.x, l.attached = x, true
	return nil
}

// detach takes the place's executor away: every call and claim fails with
// errNoPlace again. It does not close the executor; the session owns it.
func (l *lazy) detach() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.x = nil
}

// place is the attached executor, or errNoPlace.
func (l *lazy) place() (bind.Executor, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.x == nil {
		return nil, errNoPlace
	}
	return l.x, nil
}

// Tools are the relay's records as the session is served them, whether or not a
// place is attached.
func (l *lazy) Tools(context.Context) ([]bind.Tool, error) {
	return slices.Clone(l.rel.tooling(l.takesNoTasks())), nil
}

// Facts is the place's claim for the call, or errNoPlace.
func (l *lazy) Facts(ctx context.Context, c bind.Call) (agenttool.Facts, error) {
	if l.unavailable != nil {
		if err := l.unavailable(c.Tool); err != nil {
			return agenttool.Facts{}, err
		}
	}
	x, err := l.place()
	if err != nil {
		return agenttool.Facts{}, err
	}
	return x.Facts(ctx, c)
}

// Replay is the place's replay claim for the call, or ReplayUnknown.
func (l *lazy) Replay(ctx context.Context, c bind.Call) agenttool.Replay {
	x, err := l.place()
	if err != nil {
		return agenttool.ReplayUnknown
	}
	return x.Replay(ctx, c)
}

// Call runs the call in the place, or fails with errNoPlace.
func (l *lazy) Call(ctx context.Context, c bind.Call) (agenttool.Result, error) {
	// A refusal is told before the lack of a place: a session whose place is over has
	// none, and says why.
	if l.guard != nil {
		if err := l.guard(ctx, c.Tool, c.Args); err != nil {
			return failed(err, nil)
		}
	}
	x, err := l.place()
	if err != nil {
		return agenttool.Result{}, err
	}
	res, err := x.Call(ctx, c)
	if res.Task != nil {
		res.Task = relayed(res.Task)
	}
	return res, err
}

// maxTaskID is the longest id a relayed task keeps; agenttool's are 32 bytes.
const maxTaskID = 128

// plainID says id is one the box serves a relayed task under. The id is the word
// of the place's program, which the model can reach, and a client shows a task's
// id and puts it in its own text for the model as the server's: so it may hold no
// line break, control character or space to write more there than an id, nor be
// long, nor need escaping in the URI its output is read at.
func plainID(id string) bool {
	if id == "" || len(id) > maxTaskID {
		return false
	}
	for _, c := range []byte(id) {
		switch {
		case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9', c == '-', c == '_':
		default:
			return false
		}
	}
	return true
}

// relayedTask is a task of the place as the box serves it: under its id when
// that is a plain one, and otherwise without one, for the box's server to give it
// a fresh one (mcpserver.TasksOptions.FindTask). It has no ref: the place's
// processes end with the place, and a ref is the word of the place's program too,
// which a harness would hand to whatever background tool it resumes with, on the
// person's own machine perhaps.
type relayedTask struct{ agenttool.Task }

func (r relayedTask) ID() string {
	if id := r.Task.ID(); plainID(id) {
		return id
	}
	return ""
}
func (r relayedTask) About() string      { return agenttool.AboutOf(r.Task) }
func (relayedTask) Ref() json.RawMessage { return nil }
func (relayedTask) Wrapper() any         { return nil }

// relayed is t as a relayedTask, with the optional interfaces t has.
func relayed(t agenttool.Task) agenttool.Task {
	answers, _ := t.(agenttool.TaskAnswerer)
	output, _ := t.(agenttool.TaskOutput)
	notifies, _ := t.(agenttool.TaskNotifier)
	return taskwrap.With(relayedTask{t}, answers, output, notifies)
}

// BatchFacts reads the place's claims of the calls in one request when the
// place is a Batcher, and one by one otherwise. Without a place, the
// request's error blocks every call.
func (l *lazy) BatchFacts(ctx context.Context, calls []bind.Call) ([]agenttool.Facts, []error, error) {
	x, err := l.place()
	if err != nil {
		return nil, nil, err
	}
	if bx, ok := x.(bind.Batcher); ok {
		return bx.BatchFacts(ctx, calls)
	}
	facts, errs := make([]agenttool.Facts, len(calls)), make([]error, len(calls))
	for i, c := range calls {
		facts[i], errs[i] = x.Facts(ctx, c)
	}
	return facts, errs, nil
}

// ResumeTask finds the tool's task again in the place. Without a place, or
// with a place that does not find tasks again, the task is lost.
func (l *lazy) ResumeTask(ctx context.Context, tool string, started agenttool.Background) (agenttool.Task, error) {
	return l.resumeHere(ctx, tool, started)
}

// resumeHere finds the task again in this executor's own place.
func (l *lazy) resumeHere(ctx context.Context, tool string, started agenttool.Background) (agenttool.Task, error) {
	x, err := l.place()
	if err != nil {
		return nil, fmt.Errorf("%w: %w", agenttool.ErrTaskLost, err)
	}
	r, ok := x.(bind.TaskResumer)
	if !ok {
		return nil, fmt.Errorf("%w: the place does not find its tasks again", agenttool.ErrTaskLost)
	}
	return r.ResumeTask(ctx, tool, started)
}

// Descriptor is the place's workspace, or the zero descriptor before a place
// is attached.
func (l *lazy) Descriptor() workspace.Descriptor {
	x, err := l.place()
	if err != nil {
		return workspace.Descriptor{}
	}
	return x.Descriptor()
}

// Close closes nothing: the session owns the attached executor.
func (l *lazy) Close() error { return nil }

// builders is one Builder per relayed set, in the relay's order. Each
// returns its set's tools as agenttool adapters over l, so a call of one
// runs through l, and its identity, read-only names and tool order are the
// relay's, in the listing for the client the Env is of (NoTasks), which l
// serves from then on.
func (r *relay) builders(l *lazy) []toolset.Builder {
	out := make([]toolset.Builder, 0, len(r.sets))
	for _, s := range r.sets {
		out = append(out, func(e toolset.Env) (toolset.Set, error) {
			l.serve(e.NoTasks)
			bound, err := bind.Bind(context.Background(), l)
			if err != nil {
				return toolset.Set{}, err
			}
			set := toolset.Set{ID: s.ID, Version: s.Version, Harness: s.Harness}
			for _, b := range bound.Tools() {
				// A tool named as one of the box's own is not relayed.
				if b.Set != s.ID || slices.Contains(r.refused, b.Name()) {
					continue
				}
				set.Tools = append(set.Tools, b.Adapter)
				if b.ReadOnly {
					set.ReadOnly = append(set.ReadOnly, b.Name())
				}
			}
			return set, nil
		})
	}
	return out
}
