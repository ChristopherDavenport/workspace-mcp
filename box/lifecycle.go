package box

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/ChristopherDavenport/agenttool"
	workspace "github.com/ChristopherDavenport/agentworkspace"

	"github.com/ChristopherDavenport/workspace-mcp/maker"
	"github.com/ChristopherDavenport/workspace-mcp/toolset"
)

// The sets' identities. PlaceSetID and PlaceSetVersion identify the lifecycle
// set: make, return, abandon, status and discards. A harness that calls
// them itself (at a session's start and end) hides this set from its model.
// FetchSetID and FetchSetVersion identify the fetch set: fetch, for an agent
// whose place has no network.
//
// PlacesSetID is a set for the harness (handshake.SetID.Harness): the server serves,
// lists and offers it only to a session that asked for it by ID (handshake.Asked.Sets;
// connect.ConnectOptions.Sets). It holds derive, reopen, bring, land, drop, derived and
// sweep: each takes a place's id or acts beyond the session, which no model is to do.
const (
	PlaceSetID       = "workspace-mcp/place"
	PlaceSetVersion  = "4"
	FetchSetID       = "workspace-mcp/fetch"
	FetchSetVersion  = "1"
	PlacesSetID      = "workspace-mcp/places"
	PlacesSetVersion = "1"
)

// The lifecycle set's tools' names, which a client calls them by, and sweep's. None of
// the lifecycle set takes a place id: the session's place is the place.
const (
	toolMake     = "make"
	toolReturn   = "return"
	toolAbandon  = "abandon"
	toolStatus   = "status"
	toolDiscards = "discards"
	toolSweep    = "sweep"
)

// groupArgs are the arguments that put a place in a group, of make and of derive. They are
// given together or not at all.
type groupArgs struct {
	group, member string
}

// request is the group the arguments name, nil for none, or why it is refused.
func (g groupArgs) request(allow Allow) (*workspace.PlaceGroup, error) {
	switch {
	case g.group == "" && g.member == "":
		return nil, nil
	case g.group == "" || g.member == "":
		return nil, errors.New("group and member are given together: the group's name, and this place's own name in it")
	case !allow.Groups:
		return nil, errors.New("group is not allowed: this server's Options.Allow.Groups is off")
	}
	r := &workspace.PlaceGroup{Name: g.group, Member: g.member}
	return r, r.Check()
}

// facts are what a call that asks for a group claims of it: a rule may name one.
func (g groupArgs) facts() []agenttool.FactCall {
	if g.group == "" {
		return nil
	}
	return []agenttool.FactCall{subject("group:" + g.group)}
}

// makeArgs are make's arguments: the mode, persistence and group a call chooses.
type makeArgs struct {
	Mode       workspace.MakeMode `json:"mode,omitempty" desc:"clone (the default): the place holds clones of the repositories, isolated from them. rw: the person's own repositories, written in place; the place is not isolated, and the server must allow it"`
	Persistent bool               `json:"persistent,omitempty" desc:"Keep the place across sessions: a later make over the same location finds it again. The server must allow it"`
	Group      string             `json:"group,omitempty" desc:"Put the place in this group: it and the other places of the group, each made by a session of this server, reach each other by name on any port, and nothing else that way. A lowercase letter, then lowercase letters, digits and hyphens, at most 20. The server must allow it; mode clone only"`
	Member     string             `json:"member,omitempty" desc:"With group: this place's own name in it, by which the others reach it, as <member>.internal"`
	Stamp      string             `json:"stamp,omitempty" desc:"Set by the harness; leave it out"`
}

// noArgs are the arguments of the tools that take none but the stamp.
type noArgs struct {
	Stamp string `json:"stamp,omitempty" desc:"Set by the harness; leave it out"`
}

// lifecycle is the session's lifecycle set, built once for the session's
// offering.
func (s *session) lifecycle() toolset.Builder {
	return func(toolset.Env) (toolset.Set, error) {
		return toolset.Set{
			ID:      PlaceSetID,
			Version: PlaceSetVersion,
			Tools: []agenttool.Tool{
				s.makeTool(), s.returnTool(), s.abandonTool(),
				s.statusTool(), s.discardsTool(),
			},
			ReadOnly: []string{toolStatus, toolDiscards},
		}, nil
	}
}

func (s *session) makeTool() agenttool.Tool {
	return tool(toolMake,
		"Make the session's place, the place the agent works in, over the location this server serves. By default (mode clone) it is an isolated place holding clones of the repositories, and its work comes back as git objects; mode rw writes the person's own tree in place. It answers the place's id, what it holds, found (true when make took the location's running persistent place rather than making one) and the place statement. A session makes one place: a second make is refused.",
		func(ctx context.Context, a makeArgs) (agenttool.Result, error) {
			return s.makePlace(ctx, a)
		},
		func(a makeArgs) agenttool.Facts { return s.makeFacts(a) })
}

// makeFacts claims the location the server makes over, and the mode and
// persistence the call asks for beyond the default.
func (s *session) makeFacts(a makeArgs) agenttool.Facts {
	calls := []agenttool.FactCall{subject("location:" + s.srv.o.Request.Location)}
	if a.Mode == workspace.ModeRW {
		calls = append(calls, subject("mode:rw"))
	}
	if a.Persistent {
		calls = append(calls, subject("persistent:true"))
	}
	calls = append(calls, groupArgs{a.Group, a.Member}.facts()...)
	return agenttool.Facts{Calls: calls}
}

func (s *session) returnTool() agenttool.Tool {
	return tool(toolReturn,
		"Carry the place's work back as git objects: the repositories it landed or refused, what was dropped, and what needs a review. The place's offering is closed first. Once begun it is not cut short by a cancel: it ends when the maker does, or at the server's return timeout. It can be called again; a partial result comes back beside an error.",
		func(ctx context.Context, _ noArgs) (agenttool.Result, error) {
			if _, err := s.livePlace(); err != nil {
				return failed(err, nil)
			}
			return s.asTask(ctx, func(tctx context.Context) (agenttool.Result, error) {
				return s.endWith(tctx, toolReturn, s.srv.o.Maker.Return)
			}, runningAs(toolReturn))
		},
		s.claim)
}

func (s *session) abandonTool() agenttool.Tool {
	return tool(toolAbandon,
		"End the place: drop its work. What a return keeps for a terminal repository is kept, and the result says where. Once begun it is not cut short by a cancel: it ends when the maker does, or at the server's return timeout. A partial result comes back beside an error.",
		func(ctx context.Context, _ noArgs) (agenttool.Result, error) {
			if _, err := s.livePlace(); err != nil {
				return failed(err, nil)
			}
			return s.endWith(ctx, toolAbandon, s.srv.o.Maker.Abandon)
		},
		s.claim)
}

func (s *session) statusTool() agenttool.Tool {
	return tool(toolStatus,
		"Report the place's repositories: each one's commit, branch, changed paths and commits past its start.",
		func(ctx context.Context, _ noArgs) (agenttool.Result, error) {
			m, err := s.madePlace()
			if err != nil {
				return failed(err, nil)
			}
			return done(s.srv.o.Maker.Status(ctx, m.ID))
		},
		s.claim)
}

func (s *session) discardsTool() agenttool.Tool {
	return tool(toolDiscards,
		"List the files the place changed outside its repositories, which a return drops.",
		func(ctx context.Context, _ noArgs) (agenttool.Result, error) {
			m, err := s.madePlace()
			if err != nil {
				return failed(err, nil)
			}
			return done(s.srv.o.Maker.Discards(ctx, m.ID))
		},
		s.claim)
}

func (s *session) sweepTool() agenttool.Tool {
	return tool(toolSweep,
		"Find the places left behind and recover or remove them, and report what was done with each. It works before a make.",
		func(ctx context.Context, _ noArgs) (agenttool.Result, error) {
			sw, err := s.srv.o.Maker.Sweep(ctx)
			if err != nil {
				return failed(err, partialOf(sw))
			}
			if sw == nil {
				sw = []workspace.Swept{}
			}
			for _, w := range sw {
				// A place the sweep found over is not found again: its record goes.
				if w.Action == "returned" || w.Action == "abandoned" || w.Action == "unmade" {
					s.srv.forgetChecks(w.ID)
				}
			}
			s.srv.pruneKept()
			return done(sw, nil)
		},
		nil)
}

// claim is the place a call acts on, place:<id>, once the place is made; and
// nothing before it, which the run refuses.
func (s *session) claim(noArgs) agenttool.Facts {
	m, err := s.madePlace()
	if err != nil {
		return noSubjects()
	}
	return agenttool.Facts{Calls: []agenttool.FactCall{subject("place:" + m.ID)}}
}

// tool is a tool of the set: its arguments A decoded from the call (with the
// field names exact, as the standard tools check them), its schema reflected
// from A, and its facts claim, when it makes one, over the arguments. It is
// maker's tool.
func tool[A any](name, desc string, run func(context.Context, A) (agenttool.Result, error), facts func(A) agenttool.Facts) agenttool.Tool {
	schema, err := agenttool.SchemaFor[A]()
	if err != nil {
		panic(fmt.Sprintf("box: schema of %s: %v", name, err))
	}
	fields := jsonFields(reflect.TypeFor[A]())
	var opts []agenttool.Option
	if facts != nil {
		opts = append(opts, agenttool.WithFacts(func(_ context.Context, raw json.RawMessage) (agenttool.Facts, error) {
			a, err := decode[A](raw, fields)
			if err != nil {
				return agenttool.Facts{}, err
			}
			return facts(a), nil
		}))
	}
	return agenttool.NewFunc(name, desc, schema, func(ctx context.Context, c agenttool.Call) (agenttool.Result, error) {
		a, err := decode[A](c.Args, fields)
		if err != nil {
			return agenttool.Result{}, err
		}
		return run(ctx, a)
	}, opts...)
}

// decode reads raw arguments into A, refusing a key that is one of fields in
// another case (exactKeys) and a key no field names (unnamedKeys). It is
// maker's decode, with the second refusal added: an argument the tool does
// not take, such as an id the harness gives the place itself, is refused, not
// dropped.
func decode[A any](raw json.RawMessage, fields []string) (A, error) {
	var a A
	if err := exactKeys(raw, fields...); err != nil {
		return a, err
	}
	if err := unnamedKeys(raw, fields); err != nil {
		return a, err
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		raw = json.RawMessage("{}")
	}
	if err := json.Unmarshal(raw, &a); err != nil {
		return a, fmt.Errorf("invalid arguments: %w", err)
	}
	return a, nil
}

// exactKeys refuses arguments with a key that equals one of fields without
// regard to case but is not it: a claim reads a field by its exact key, and
// the decoder would take the last of two such keys. It is maker's exactKeys.
func exactKeys(raw json.RawMessage, fields ...string) error {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil
	}
	for k := range m {
		for _, f := range fields {
			if k != f && strings.EqualFold(k, f) {
				return fmt.Errorf("argument %q is %q in another case; write it once, as %q", k, f, f)
			}
		}
	}
	return nil
}

// unnamedKeys refuses arguments with a key that none of fields names, the
// first such key in order. The decoder would drop it, and a call's id is the
// session's own place, never the model's, so a call that names one is refused.
func unnamedKeys(raw json.RawMessage, fields []string) error {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil
	}
	for _, k := range slices.Sorted(maps.Keys(m)) {
		if !slices.Contains(fields, k) {
			return fmt.Errorf("argument %q is not one this tool takes", k)
		}
	}
	return nil
}

// jsonFields are the keys encoding/json decodes into t's fields.
func jsonFields(t reflect.Type) []string {
	var out []string
	for i := range t.NumField() {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		switch name {
		case "-":
			continue
		case "":
			name = f.Name
		}
		out = append(out, name)
	}
	return out
}

// done is the result of a method that returned v and err: v as JSON, the text
// content. Beside an error, v travels as the record's partial result when it
// is not zero. It is maker's done.
func done(v any, err error) (agenttool.Result, error) {
	if err != nil {
		return failed(err, partialOf(v))
	}
	b, err := json.Marshal(v)
	if err != nil {
		return agenttool.Result{}, err
	}
	return agenttool.Text(string(b)), nil
}

// partialOf is a method's value as the partial result its error's record
// carries: its JSON when it is not zero, and nil when it is or does not
// marshal.
func partialOf(v any) json.RawMessage {
	if reflect.ValueOf(v).IsZero() {
		return nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	return b
}

// failure is the record an error result carries: the partial result the
// method returned beside the error, if any, and whether the error is
// workspace.ErrModeUnsupported. Its namespace is maker's, so a client reads a
// box's failures as it reads the maker's.
type failure struct {
	ModeUnsupported bool            `json:"mode_unsupported,omitempty"`
	Partial         json.RawMessage `json:"partial,omitempty"`
	// Reason is the stable code of a refusal of the places tools (Reason...), "" for
	// any other error.
	Reason string `json:"reason,omitempty"`
}

// RecordNS names the record's namespace (agenttool.Recordable).
func (failure) RecordNS() string { return maker.RecordNS }

// failed is an error result: its text is the error, and its record carries the
// partial result and the mode flag when there is either.
func failed(err error, partial json.RawMessage) (agenttool.Result, error) {
	res := agenttool.Text(err.Error())
	f := failure{Partial: partial, ModeUnsupported: errors.Is(err, workspace.ErrModeUnsupported), Reason: reasonOf(err)}
	if f.Partial != nil || f.ModeUnsupported || f.Reason != "" {
		res.Details = f
	}
	return res, err
}

// runningAs is the immediate result of a task: the call's work runs on as the
// task, whose result comes when it ends.
func runningAs(tool string) func(agenttool.Task) agenttool.Result {
	return func(t agenttool.Task) agenttool.Result {
		return agenttool.Text(fmt.Sprintf("%s is running as task %s. Its result comes to you by itself as a message when it ends; go on with other work.", tool, t.ID()))
	}
}

// noSubjects is a claim that names nothing: empty and non-nil, so a reader does
// not take it for the call itself (agenttool.Facts).
func noSubjects() agenttool.Facts {
	return agenttool.Facts{Calls: []agenttool.FactCall{}}
}

// subject is one subject a call touches, as the policy reads it: the claiming
// tool's own arguments, with the subject in its "subject" key.
func subject(s string) agenttool.FactCall {
	a, _ := json.Marshal(map[string]string{"subject": s})
	return agenttool.FactCall{Args: a, Text: s}
}
