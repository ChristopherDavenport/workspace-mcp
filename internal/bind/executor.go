// Package bind binds a workspace's tool sets to agenttool tools, wherever
// the tools are. An Executor runs a session's tools: what runs a call,
// says what a call would touch, and says whether one may run again. The
// session decides on a call and the executor carries it out, so the two
// may sit on different machines. Local is the executor over the sets' own
// tools in this process, with no wire; a server serves it, and connect
// reaches it through InProcess.
//
// Bind turns an executor's tools into agenttool tools for the kit, each
// an adapter whose every call goes through the executor, and keeps the
// facts each model response's decisions read (Set.PinBatch).
package bind

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/ChristopherDavenport/agenttool"
	workspace "github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/openresponses"

	"github.com/ChristopherDavenport/workspace-mcp/handshake"
	"github.com/ChristopherDavenport/workspace-mcp/tools"
	"github.com/ChristopherDavenport/workspace-mcp/toolset"
)

// Executor runs a session's tools wherever they are. agenttool.Executor,
// the batch scheduler, is another thing.
type Executor interface {
	// Tools are the tools the executor runs, in the sets' order.
	Tools(ctx context.Context) ([]Tool, error)
	// Facts is the tool's facts claim for the call (agenttool.Factual):
	// the zero Facts for a tool that makes none.
	Facts(ctx context.Context, c Call) (agenttool.Facts, error)
	// Replay is whether the call may run again (agenttool.ReplayOf).
	Replay(ctx context.Context, c Call) agenttool.Replay
	// Call runs the call. The elicitor and agentturn.Invoke travel in
	// ctx, as they do to any tool.
	Call(ctx context.Context, c Call) (agenttool.Result, error)
	// Descriptor is the workspace the tools act in.
	Descriptor() workspace.Descriptor
	// Close releases what the tools hold, once.
	Close() error
}

// Batcher is an Executor that reads the facts claims of several calls
// in one request, as a model response's calls arrive together. A Set
// reads each response's calls through it when the executor is one
// (Set.PinBatch), and reads them one by one through Facts when it is
// not, as InProcess, which has no round trip to save, is not.
type Batcher interface {
	// BatchFacts is each call's facts claim, as Facts gives it: facts[i]
	// and errs[i] are the claim and the claim's error for calls[i]. err
	// is the request's: when it is set nothing was read, and every call
	// of the batch is blocked.
	BatchFacts(ctx context.Context, calls []Call) (facts []agenttool.Facts, errs []error, err error)
}

// Tool is one tool an executor runs, as the session sees it: what the
// model is offered and what the policy and the batch scheduler read.
type Tool struct {
	// Set is the ID of the tool set the tool came from (toolset.Set.ID).
	Set string
	// Definition is the function tool on a request, agenttool.Definition
	// of the tool.
	Definition  *openresponses.FunctionTool
	Annotations agenttool.Annotations
	// ReadOnly is the set's ReadOnly naming the tool.
	ReadOnly   bool
	Sequential bool
	// Barrier is agenttool.IsBarrier of the tool: each call runs alone
	// in its place in the batch, the calls on either side overlapping.
	Barrier  bool
	Resource string
	// Factual is whether the tool makes the facts claim
	// (agenttool.IsFactual).
	Factual bool
	// Replayable is whether the tool answers whether a call may run
	// again (agenttool.Replayable); one that does not reads as
	// agenttool.ReplayUnknown.
	Replayable bool
	// Resumes is whether the tool finds its tasks again from their
	// started records (agenttool.IsTaskResumer), so a resumed session
	// reaches the tool's resumer through the plane. Only an executor
	// that is a TaskResumer serves it: InProcess is one, and Remote,
	// over a stdio connection, reads the task over tasks/get, which finds
	// it only while the executor's session that started it lasts.
	Resumes bool
}

// TaskResumer is an executor that finds its tools' tasks again on
// resume (agenttool.TaskResumer, for the tool it names): what Set's
// adapter gives a tool whose Resumes is set. A tool it does not have,
// or a task it cannot find, is agenttool.ErrTaskLost.
//
// Experimental: agenttool RFC 0002 (tasks and events) is a draft.
type TaskResumer interface {
	ResumeTask(ctx context.Context, tool string, started agenttool.Background) (agenttool.Task, error)
}

// Name is the tool's name.
func (t Tool) Name() string { return t.Definition.Name }

// Call is one call of the tool named Tool.
type Call struct {
	Tool string
	agenttool.Call
}

// InProcess is the executor of the tools of sets, built over env: each
// Builder makes its set once, and the tools are called in this process.
// The sets share one Files, so their writes share one lock: env's, or
// one made over env's Workspace when env has none. A nil tool is refused,
// and what was built is closed when anything is.
func InProcess(env toolset.Env, sets ...toolset.Builder) (Executor, error) {
	return InProcessAsking(nil, env, sets...)
}

// InProcessAsking is InProcess for a session that asks for the harness sets with the IDs
// asked (handshake.Asked.Sets): the others are not served by the executor.
func InProcessAsking(asked []string, env toolset.Env, sets ...toolset.Builder) (Executor, error) {
	x, err := Build(env, sets...)
	if err != nil {
		return nil, err
	}
	x.Ask(asked...)
	return x, nil
}

// ToolOf is t, a tool of the set setID, as the session sees it: what
// InProcess reads off its own tools and Remote off the tools an
// executor lists, alike.
func ToolOf(setID string, t agenttool.Tool, readOnly bool) Tool {
	_, replayable := t.(agenttool.Replayable)
	return Tool{
		Set:         setID,
		Definition:  agenttool.Definition(t),
		Annotations: agenttool.AnnotationsOf(t),
		ReadOnly:    readOnly,
		Sequential:  agenttool.IsSequential(t),
		Barrier:     agenttool.IsBarrier(t),
		Resource:    agenttool.ResourceOf(t),
		Factual:     agenttool.IsFactual(t),
		Replayable:  replayable,
		Resumes:     agenttool.IsTaskResumer(t),
	}
}

// Build is InProcess as its own type: the executor a server serves, which
// also says the sets and the tools it was built with, for the offering it
// makes of them. Its errors are InProcess's. Build refuses a set with no
// ID or no version, two sets with one ID, and two tools of one name,
// across sets or within one; a refused set's tools are closed, and what
// was built before it is closed with the error.
func Build(env toolset.Env, builders ...toolset.Builder) (*Local, error) {
	if env.Files == nil && env.Workspace != nil {
		env.Files = tools.NewFiles(env.Workspace)
	}
	x := &Local{ws: env.Workspace, byName: map[string]agenttool.Tool{}, owner: map[string]string{}, harness: map[string]bool{}, beside: map[string][]besideOf{}, asked: map[string]bool{}}
	for _, b := range builders {
		set, err := b(env)
		if err == nil {
			err = x.add(set)
		}
		if err != nil {
			x.Close()
			return nil, err
		}
	}
	x.besides()
	return x, nil
}

// besides gives each tool what the other sets have for it (toolset.Set.Beside):
// the tool served is an adapter over x, whose Call does it.
func (x *Local) besides() {
	for name, all := range x.beside {
		x.beside[name] = slices.DeleteFunc(all, func(b besideOf) bool { return b.Around == nil || b.set == x.owner[name] })
	}
	for i, t := range x.tools {
		if len(x.beside[t.Name()]) > 0 {
			x.inner[i] = (&Set{x: x}).adapter(t)
		}
	}
}

// besideOf is a set's Beside, with the set's ID.
type besideOf struct {
	toolset.Beside
	set string
}

// add adds set's tools to x, in the set's order, or refuses the whole set
// and closes its tools: a set Build refuses is not one of x's.
func (x *Local) add(set toolset.Set) error {
	if err := x.check(set); err != nil {
		var held []agenttool.Tool
		for _, t := range set.Tools {
			if t != nil {
				held = append(held, t)
			}
		}
		cerr := agenttool.Set(held).Close()
		if set.Close != nil {
			cerr = errors.Join(cerr, set.Close())
		}
		return errors.Join(err, cerr)
	}
	if set.Close != nil {
		x.closes = append(x.closes, set.Close)
	}
	x.sets = append(x.sets, handshake.SetID{ID: set.ID, Version: set.Version, Harness: set.Harness})
	if set.Harness {
		x.harness[set.ID] = true
	}
	for _, b := range set.Beside {
		x.beside[b.Tool] = append(x.beside[b.Tool], besideOf{b, set.ID})
	}
	for _, t := range set.Tools {
		x.built = append(x.built, t)
		x.inner = append(x.inner, t)
		x.tools = append(x.tools, ToolOf(set.ID, t, slices.Contains(set.ReadOnly, t.Name())))
		x.byName[t.Name()] = t
		x.owner[t.Name()] = set.ID
	}
	return nil
}

// check is the error of adding set to x, if any.
func (x *Local) check(set toolset.Set) error {
	switch {
	case set.ID == "":
		return errors.New("a tool set with no ID")
	case set.Version == "":
		return fmt.Errorf("set %s: no version", set.ID)
	}
	for _, s := range x.sets {
		if s.ID == set.ID {
			return fmt.Errorf("two tool sets with the ID %s", set.ID)
		}
	}
	seen := map[string]bool{}
	for _, t := range set.Tools {
		if t == nil {
			return fmt.Errorf("set %s: a nil tool", set.ID)
		}
		name := t.Name()
		switch {
		case x.owner[name] != "":
			return fmt.Errorf("two tools named %q, of the sets %s and %s", name, x.owner[name], set.ID)
		case seen[name]:
			return fmt.Errorf("two tools named %q, both of the set %s", name, set.ID)
		}
		seen[name] = true
	}
	return nil
}

// Local is the in-process executor Build makes. It is an Executor, and
// its accessors give what was built, in the sets' order, for a server
// that offers the tools as they were built.
type Local struct {
	ws     workspace.Workspace
	sets   []handshake.SetID // the sets built, in order, whether or not each built a tool
	tools  []Tool
	inner  []agenttool.Tool
	built  []agenttool.Tool      // the sets' own, which inner is but for what beside changes
	beside map[string][]besideOf // what sets give a tool of another, by its name
	byName map[string]agenttool.Tool
	owner  map[string]string // the set ID of each tool's name
	// harness are the IDs of the sets marked for the harness, and asked those of them the
	// session asked for (Ask): the rest are built and closed but never served, listed or
	// offered. The key of the gate is a tool's set and name, as the sets built them.
	harness map[string]bool
	asked   map[string]bool
	closes  []func() error // the sets' own closes, in the order the sets were added

	once     sync.Once
	closeErr error
}

func (x *Local) Tools(context.Context) ([]Tool, error) { return x.Records(), nil }

// ErrHidden is the refusal of a call to a tool of a harness set the session did not ask
// for. Its words name no set.
var ErrHidden = errors.New("this tool is not available to this session")

// Ask says which harness sets the session asked for, by ID, replacing what it asked
// before. Until it is called none is asked. The sets and tools Local gives (Sets, Records,
// Inner, Tools) leave out a harness set that was not asked, and a call, claim or task of
// one of its tools is refused with ErrHidden.
func (x *Local) Ask(ids ...string) {
	clear(x.asked)
	for _, id := range ids {
		x.asked[id] = true
	}
}

// visible says the set with the ID is served: not a harness set, or one that was asked for.
func (x *Local) visible(setID string) bool { return !x.harness[setID] || x.asked[setID] }

// Hidden says name is a tool of a harness set the session did not ask for: it exists, and
// is not served to the session.
func (x *Local) Hidden(name string) bool {
	set, ok := x.owner[name]
	return ok && !x.visible(set)
}

// Serves says the set with the ID is one the session is served.
func (x *Local) Serves(id string) bool {
	return slices.ContainsFunc(x.sets, func(s handshake.SetID) bool { return s.ID == id && x.visible(s.ID) })
}

func (x *Local) tool(name string) (agenttool.Tool, error) {
	t, ok := x.byName[name]
	if !ok {
		return nil, fmt.Errorf("no tool named %q", name)
	}
	if x.Hidden(name) {
		return nil, ErrHidden
	}
	return t, nil
}

func (x *Local) Facts(ctx context.Context, c Call) (agenttool.Facts, error) {
	t, err := x.tool(c.Tool)
	if err != nil {
		return agenttool.Facts{}, err
	}
	f, _, err := agenttool.FactsOf(ctx, t, c.Args)
	return f, err
}

func (x *Local) Replay(ctx context.Context, c Call) agenttool.Replay {
	t, err := x.tool(c.Tool)
	if err != nil {
		return agenttool.ReplayUnknown
	}
	return agenttool.ReplayOf(ctx, t, c.Args)
}

// ResumeTask implements TaskResumer.
func (x *Local) ResumeTask(ctx context.Context, tool string, started agenttool.Background) (agenttool.Task, error) {
	t, err := x.tool(tool)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", agenttool.ErrTaskLost, err)
	}
	return agenttool.ResumeTaskOf(ctx, t, started)
}

func (x *Local) Call(ctx context.Context, c Call) (agenttool.Result, error) {
	t, err := x.tool(c.Tool)
	if err != nil {
		return agenttool.Result{}, err
	}
	var after []func(context.Context) string
	for _, b := range x.beside[c.Tool] {
		if fn := b.Around(ctx, c.Args); fn != nil {
			after = append(after, fn)
		}
	}
	res, err := t.Execute(ctx, c.Call)
	if err != nil || res.IsError || res.Task != nil || len(res.Output.Parts) > 0 {
		return res, err
	}
	for _, fn := range after {
		if s := fn(ctx); s != "" {
			res.Output.Text += "\n" + s
		}
	}
	return res, nil
}

func (x *Local) Descriptor() workspace.Descriptor {
	if x.ws == nil {
		return workspace.Descriptor{}
	}
	return x.ws.Descriptor()
}

// Sets are the sets built, in order, whether or not each built a tool.
func (x *Local) Sets() []handshake.SetID {
	return slices.DeleteFunc(slices.Clone(x.sets), func(s handshake.SetID) bool { return !x.visible(s.ID) })
}

// Records are the tools as the session sees them, in the sets' order:
// what Tools gives, as the offering names them.
func (x *Local) Records() []Tool {
	return slices.DeleteFunc(slices.Clone(x.tools), func(t Tool) bool { return !x.visible(t.Set) })
}

// Inner are the sets' tools themselves, in the order Records gives them:
// what a server serves, rather than the adapters a client binds.
func (x *Local) Inner() []agenttool.Tool {
	var out []agenttool.Tool
	for i, t := range x.inner {
		if x.visible(x.tools[i].Set) {
			out = append(out, t)
		}
	}
	return out
}

// Close closes the tools that hold something, once.
func (x *Local) Close() error {
	x.once.Do(func() {
		x.closeErr = agenttool.Set(x.built).Close()
		// The sets' own closes, last added first.
		for _, c := range slices.Backward(x.closes) {
			x.closeErr = errors.Join(x.closeErr, c())
		}
	})
	return x.closeErr
}
