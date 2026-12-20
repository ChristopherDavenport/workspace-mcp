package box

import (
	"context"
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
	"github.com/ChristopherDavenport/workspace-mcp/tools"
	"github.com/ChristopherDavenport/workspace-mcp/toolset"
)

// errNoPlace is the error of every call and claim before a place is
// attached.
var errNoPlace = errors.New("no place: call make first")

// relay is the tool records of a place offering's sets: what the place's
// offering serves, as the offering names them, before the place exists.
type relay struct {
	sets  []handshake.SetID // the sets, in order, whether or not each has a tool
	tools []bind.Tool       // the tools, in the sets' order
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
	toolMake, toolReturn, toolAbandon, toolStatus, toolDiscards, toolDrop, toolSweep,
	toolDerive, toolReissue, toolBring, toolDerived, toolFetch,
	check.ToolCheck, check.ToolCheckStatus, check.ToolCheckOutput,
	toolServices, toolServiceLogs, toolServiceRestart,
}

// newRelay builds builders over a throwaway workspace in a temporary
// directory, and keeps the records of what they build. The records are
// what a place's offering serves when it serves the same builders. The
// environment is the one an MCP client that takes tasks gets from the
// offering (Served, not NoTasks), at maxRead, the read limit the place's
// offering serves at (a tool's description names it).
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
	x, err := bind.Build(toolset.Env{Workspace: ws, Served: true, MaxReadBytes: maxRead}, builders...)
	if err != nil {
		return nil, err
	}
	defer x.Close()
	x.AskAll()
	r := &relay{sets: x.Sets(), tools: x.Records()}
	for _, t := range r.tools {
		if slices.Contains(ownTools, t.Name()) {
			r.refused = append(r.refused, t.Name())
		}
	}
	return r, nil
}

// lazy is the executor of a session's relayed tools. Its tools are the
// relay's records, known before the place exists; its calls, claims and
// tasks go to the place's executor once attach gives it, and fail with
// errNoPlace before that and after detach.
type lazy struct {
	tools []bind.Tool

	mu       sync.Mutex
	x        bind.Executor // the place's executor; nil while none is attached
	attached bool          // a place was attached once: a session makes one place

	// guard refuses a call before it is relayed: it returns the refusal's error,
	// or nil. Set once, before the session serves.
	guard func(ctx context.Context, tool string, args []byte) error
	// unavailable says a tool cannot be served from the place (its program does not
	// serve it), at claim time as at call time: an error, or nil.
	unavailable func(tool string) error
	// router is the parent session whose calls may name a derived place (place_argument);
	// nil when the option is off and in an embedded session.
	router *session
}

var (
	_ bind.Executor    = (*lazy)(nil)
	_ bind.Batcher     = (*lazy)(nil)
	_ bind.TaskResumer = (*lazy)(nil)
)

// lazy is a new executor over the relay's tools.
func (r *relay) lazy() *lazy { return r.lazyWith(false) }

// lazyWith is a new executor over the relay's tools; with placeArg each tool's schema, in
// a copy, also takes the optional place argument. The relay's own records stay as they were.
func (r *relay) lazyWith(placeArg bool) *lazy {
	l := &lazy{tools: slices.Clone(r.tools)}
	if placeArg {
		for i := range l.tools {
			l.tools[i] = withPlaceProperty(l.tools[i])
		}
	}
	return l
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

// Tools are the relay's records, whether or not a place is attached.
func (l *lazy) Tools(context.Context) ([]bind.Tool, error) {
	return slices.Clone(l.tools), nil
}

// Facts is the place's claim for the call, or errNoPlace.
func (l *lazy) Facts(ctx context.Context, c bind.Call) (agenttool.Facts, error) {
	if tl, h, c2, routed, done, err := l.route(ctx, c); routed {
		defer done()
		if err != nil {
			return agenttool.Facts{}, err
		}
		f, err := tl.Facts(ctx, c2)
		if err != nil {
			return f, l.router.cleanErr(err)
		}
		f = withPlaceSubject(f, h, c2.Args)
		if f.Rewrite != nil {
			// The rewritten arguments are what the call is made with: they name the place.
			f.Rewrite = withPlaceKey(f.Rewrite, h)
		}
		return f, nil
	}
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
	if tl, _, c2, routed, done, err := l.route(ctx, c); routed {
		defer done()
		if err != nil {
			return agenttool.ReplayUnknown
		}
		return tl.Replay(ctx, c2)
	}
	x, err := l.place()
	if err != nil {
		return agenttool.ReplayUnknown
	}
	return x.Replay(ctx, c)
}

// Call runs the call in the place, or fails with errNoPlace.
func (l *lazy) Call(ctx context.Context, c bind.Call) (agenttool.Result, error) {
	if tl, _, c2, routed, done, err := l.route(ctx, c); routed {
		defer done()
		if err != nil {
			return failed(err, nil)
		}
		// The routed session's guard and place, not this one's; what it says of the child's
		// place id is said with the parent's handle.
		return l.router.cleanEnd(tl.Call(ctx, c2))
	}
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
	return x.Call(ctx, c)
}

// BatchFacts reads the place's claims of the calls in one request when the
// place is a Batcher, and one by one otherwise. Without a place, the
// request's error blocks every call.
func (l *lazy) BatchFacts(ctx context.Context, calls []bind.Call) ([]agenttool.Facts, []error, error) {
	if l.router != nil && slices.ContainsFunc(calls, mentionsPlace) {
		// One by one: a routed call's claim is its place's, and the others' are this one's.
		facts, errs := make([]agenttool.Facts, len(calls)), make([]error, len(calls))
		for i, c := range calls {
			facts[i], errs[i] = l.Facts(ctx, c)
		}
		return facts, errs, nil
	}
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
	if l.router != nil {
		return l.resumeAcross(ctx, tool, started)
	}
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
// relay's.
func (r *relay) builders(l *lazy) []toolset.Builder {
	bound, err := bind.Bind(context.Background(), l)
	byset := map[string][]agenttool.Tool{}
	if err == nil {
		for _, b := range bound.Tools() {
			byset[b.Set] = append(byset[b.Set], b.Adapter)
		}
	}
	out := make([]toolset.Builder, 0, len(r.sets))
	for _, s := range r.sets {
		var readOnly []string
		for _, t := range r.tools {
			if t.Set == s.ID && t.ReadOnly {
				readOnly = append(readOnly, t.Name())
			}
		}
		out = append(out, func(toolset.Env) (toolset.Set, error) {
			if err != nil {
				return toolset.Set{}, err
			}
			// A tool named as one of the box's own is not relayed.
			tools := slices.DeleteFunc(slices.Clone(byset[s.ID]), func(t agenttool.Tool) bool {
				return slices.Contains(r.refused, t.Name())
			})
			return toolset.Set{
				ID:       s.ID,
				Version:  s.Version,
				Tools:    tools,
				ReadOnly: slices.DeleteFunc(slices.Clone(readOnly), func(n string) bool { return slices.Contains(r.refused, n) }),
				Harness:  s.Harness,
			}, nil
		})
	}
	return out
}

// harnessIDs are the IDs of the sets marked for the harness.
func harnessIDs(sets []handshake.SetID) []string {
	var out []string
	for _, s := range sets {
		if s.Harness {
			out = append(out, s.ID)
		}
	}
	return out
}
