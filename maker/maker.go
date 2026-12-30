// Package maker is the maker offering: a workspace.Maker's methods as MCP
// tools, served outside the place. The harness calls make, return, abandon
// and sweep itself at fixed points, and only fetch is offered to a model;
// the offering serves all seven so that a client reaches every method the
// same way. connect.Maker is the client, and it calls the tools by the
// names this package exports.
//
// The harness must not let the model pick the place. It removes "id" from
// the fetch schema it gives the model, sets it to the session's own place,
// and judges the subject a fetch claims, place:<id>, under its policy. Every
// place tool checks its id first: non-empty, at most 128 bytes, only letters,
// digits, '.', '_' and '-', and not "." or "..". A call whose id fails claims
// no subjects, and its run refuses it before the maker sees it.
//
// A fetch's dir is clean: "" and "." are the location itself, and any other
// must hold no control character or newline, be local to the location, and be
// filepath.Clean of itself. A dir that fails is refused before the maker sees
// it, as a bad id is.
//
// The offering does not serialise calls on one place: fetch declares no call
// resource, so an executor may run two calls on one place at once. A Maker
// must serialise its own calls on one place, as checkout's DockerMaker does,
// or the harness must not issue them together.
//
// A maker server serves the workspace its Env gives it: its files, and its
// processes when offer.ServeOptions.Processes is set. The offering limits
// neither, so a harness that serves it under a forced command (dax box host)
// gives it an empty directory and no processes.
//
// Under a task store, fetch and return run as tasks. A call that fails ends
// its task completed, with isError: the task's result is the error's text,
// and its record carries the partial result beside it, as a failed inline
// call does. Without a task store, the error is the call's error, as the
// Maker returns it, with the same record.
package maker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"unicode"

	"github.com/ChristopherDavenport/agenttool"
	workspace "github.com/ChristopherDavenport/agentworkspace"

	"github.com/ChristopherDavenport/workspace-mcp/handshake"
	"github.com/ChristopherDavenport/workspace-mcp/toolset"
)

// SetID and SetVersion identify the set. A change to what it holds, or to
// how its tools behave, changes SetVersion.
const (
	SetID      = "workspace-mcp/maker"
	SetVersion = "2"
)

// FetchSetID and FetchSetVersion identify the fetch set: fetch alone, the one tool of
// the offering a model is offered. The rest (SetID) is the harness's, served only to a
// session that asked for it by ID.
const (
	FetchSetID      = "workspace-mcp/maker-fetch"
	FetchSetVersion = "1"
)

// The tools' names, which a client calls them by.
const (
	ToolMake     = "make"
	ToolFetch    = "fetch"
	ToolReturn   = "return"
	ToolAbandon  = "abandon"
	ToolDiscards = "discards"
	ToolStatus   = "status"
	ToolSweep    = "sweep"
)

// RecordNS is the namespace of the record an error result carries: its
// partial result, when the method returned one beside the error, and
// whether the error is workspace.ErrModeUnsupported. Only an error with
// one of those carries it. A client that connects with agenttool's mcpclient
// asks for it, mcpclient.WithRecords(maker.RecordNS), or has no record;
// connect.Connect and connect.Dial ask when ConnectOptions.Sets names a set.
const RecordNS = handshake.MakerRecordNS

// Set is the maker offering's harness set over m: make, return, abandon,
// discards, status and sweep, in that order. discards and status only look. It is
// marked for the harness: a server serves it only to a session that asked for SetID.
// A session's Builder is called once per session, and the set holds no
// state of its own, so the same m serves every session.
func Set(m workspace.Maker) toolset.Builder {
	return func(toolset.Env) (toolset.Set, error) {
		if m == nil {
			return toolset.Set{}, errors.New("the maker offering needs a workspace.Maker")
		}
		return toolset.Set{
			ID:      SetID,
			Version: SetVersion,
			Tools: []agenttool.Tool{
				makeTool(m), returnTool(m), abandonTool(m),
				discardsTool(m), statusTool(m), sweepTool(m),
			},
			ReadOnly: []string{ToolDiscards, ToolStatus},
			Harness:  true,
		}, nil
	}
}

// FetchSet is the maker offering's fetch, the tool a model is offered, in a set of
// its own that is not marked for the harness. Serve it beside Set.
func FetchSet(m workspace.Maker) toolset.Builder {
	return func(toolset.Env) (toolset.Set, error) {
		if m == nil {
			return toolset.Set{}, errors.New("the maker offering needs a workspace.Maker")
		}
		return toolset.Set{
			ID:      FetchSetID,
			Version: FetchSetVersion,
			Tools:   []agenttool.Tool{fetchTool(m)},
		}, nil
	}
}

func makeTool(m workspace.Maker) agenttool.Tool {
	return tool(ToolMake,
		"Make a place over a location on this computer, which the agent works in. By default (mode clone) it is an isolated place holding clones of the repositories, and its work comes back as git objects; mode rw gives the agent the person's own tree to write in place, which is not isolated. The request names the location, the directory the agent starts in and the ecosystems to set up, and returns the place's id, what it holds and whether it is persistent.",
		func(ctx context.Context, a MakeArgs) (agenttool.Result, error) {
			req := a.request()
			if err := req.Check(); err != nil {
				return failed(err, nil)
			}
			made, err := m.Make(ctx, req)
			return done(made, err)
		},
		func(a MakeArgs) agenttool.Facts {
			return agenttool.Facts{Calls: []agenttool.FactCall{subject("location:" + a.Location)}}
		})
}

func fetchTool(m workspace.Maker) agenttool.Tool {
	return tool(ToolFetch,
		"Bring an ecosystem's dependencies into the place through the maker's own configuration. The request names only the ecosystem, the directory and the packages to add; the maker decides what runs and where it reaches.",
		func(ctx context.Context, a FetchArgs) (agenttool.Result, error) {
			if err := needID(a.ID); err != nil {
				return failed(err, nil)
			}
			if err := CheckDir(a.Dir); err != nil {
				return failed(err, nil)
			}
			req := a.request()
			if err := req.Check(); err != nil {
				return failed(err, nil)
			}
			return agenttool.RunAsTaskFunc(ctx, func(tctx context.Context) (agenttool.Result, error) {
				r, err := m.Fetch(tctx, a.ID, req)
				return done(r, err)
			}, runningAs("fetch"))
		},
		fetchFacts)
}

func returnTool(m workspace.Maker) agenttool.Tool {
	return tool(ToolReturn,
		"Carry the place's work back as git objects: the repositories it landed or refused, what was dropped, and what needs a review. It can be called again; a partial result comes back beside an error.",
		func(ctx context.Context, a PlaceArgs) (agenttool.Result, error) {
			if err := needID(a.ID); err != nil {
				return failed(err, nil)
			}
			return agenttool.RunAsTaskFunc(ctx, func(tctx context.Context) (agenttool.Result, error) {
				r, err := m.Return(tctx, a.ID)
				return done(r, err)
			}, runningAs("return"))
		},
		placeFacts)
}

func abandonTool(m workspace.Maker) agenttool.Tool {
	return tool(ToolAbandon,
		"End the place. What a return keeps for a terminal repository is kept, and the result says where; a partial result comes back beside an error.",
		func(ctx context.Context, a PlaceArgs) (agenttool.Result, error) {
			if err := needID(a.ID); err != nil {
				return failed(err, nil)
			}
			r, err := m.Abandon(ctx, a.ID)
			return done(r, err)
		},
		placeFacts)
}

func discardsTool(m workspace.Maker) agenttool.Tool {
	return tool(ToolDiscards,
		"List the files the place changed outside its repositories, which a return drops.",
		func(ctx context.Context, a PlaceArgs) (agenttool.Result, error) {
			if err := needID(a.ID); err != nil {
				return failed(err, nil)
			}
			d, err := m.Discards(ctx, a.ID)
			return done(d, err)
		},
		placeFacts)
}

func statusTool(m workspace.Maker) agenttool.Tool {
	return tool(ToolStatus,
		"Report the place's repositories: each one's commit, branch, changed paths and commits past its start.",
		func(ctx context.Context, a PlaceArgs) (agenttool.Result, error) {
			if err := needID(a.ID); err != nil {
				return failed(err, nil)
			}
			s, err := m.Status(ctx, a.ID)
			return done(s, err)
		},
		placeFacts)
}

func sweepTool(m workspace.Maker) agenttool.Tool {
	return tool(ToolSweep,
		"Find the places left behind and recover or remove them, and report what was done with each.",
		func(ctx context.Context, _ SweepArgs) (agenttool.Result, error) {
			s, err := m.Sweep(ctx)
			if err != nil {
				return failed(err, partialOf(s))
			}
			if s == nil {
				s = []workspace.Swept{}
			}
			return done(s, nil)
		}, nil)
}

// MakeArgs are make's arguments: workspace.MakeRequest's fields, with the
// network as NetworkArgs.
type MakeArgs struct {
	Location   string                 `json:"location" desc:"The absolute, clean path the place is made over: one repository, or a folder holding several"`
	Workdir    string                 `json:"workdir,omitempty" desc:"The directory the agent starts in, relative to the location; empty is the location itself"`
	Mode       workspace.MakeMode     `json:"mode,omitempty" desc:"clone (the default): the place holds clones of the repositories, isolated from them. rw: the person's own repositories, written in place; the place is not isolated, and a maker that does not support rw refuses it"`
	Image      string                 `json:"image,omitempty" desc:"The container image the place runs"`
	Runtime    workspace.Runtime      `json:"runtime,omitempty" desc:"The isolation runtime: runc, runsc or kata; empty for the maker's default"`
	Limits     workspace.MakeLimits   `json:"limits,omitempty" desc:"The resource limits the place asks for: cpus, memory_bytes and pids; zero is not set"`
	Ecosystems []string               `json:"ecosystems,omitempty" desc:"The ecosystems to set up, from the maker's config, each once"`
	Labels     map[string]string      `json:"labels,omitempty" desc:"Labels the place's container carries"`
	From       []workspace.ResumeFrom `json:"from,omitempty" desc:"Earlier work to resume: each a path relative to the location and a branch in that repository"`
	Network    *NetworkArgs           `json:"network,omitempty" desc:"The place's network. Empty is none, which has no route out; the maker refuses a mode it does not allow"`
	Persistent bool                   `json:"persistent,omitempty" desc:"Keep the place across sessions: a sweep leaves it running while its container runs, and a later call finds it again by its location. A place over the same location is refused until this one is returned or abandoned"`
	Group      *GroupArgs             `json:"group,omitempty" desc:"Put the place in a group, on a network it shares with the group's other places. Empty is none; the maker refuses it when it does not allow groups"`
	Stamp      string                 `json:"stamp,omitempty" desc:"Set by the harness; leave it out"`
}

// GroupArgs are a place's group as make's arguments name it (workspace.PlaceGroup's fields).
type GroupArgs struct {
	Name   string `json:"name" desc:"The group: a lowercase letter, then lowercase letters, digits and hyphens, at most 20"`
	Member string `json:"member" desc:"The place's own name in it, by which the others reach it, as <member>.internal"`
}

// NetworkArgs are a place's network as make's arguments name it: the mode
// and, for allow, the hosts (workspace.PlaceNetwork's fields).
type NetworkArgs struct {
	Mode  string   `json:"mode" desc:"none: no route out. allow: the hosts listed, through the maker's egress proxy, and nothing else"`
	Hosts []string `json:"hosts,omitempty" desc:"For mode allow: the hosts the place reaches, each a host name, *.domain for every name below it, or * alone, with an optional :port; a name with no port takes 80 and 443"`
}

func (a MakeArgs) request() workspace.MakeRequest {
	req := workspace.MakeRequest{Location: a.Location, Workdir: a.Workdir, Mode: a.Mode, Image: a.Image,
		Runtime: a.Runtime, Limits: a.Limits, Ecosystems: a.Ecosystems, Labels: a.Labels, From: a.From,
		Persistent: a.Persistent}
	if a.Network != nil {
		req.Network = &workspace.PlaceNetwork{Mode: a.Network.Mode, Hosts: a.Network.Hosts}
	}
	if a.Group != nil {
		req.Group = &workspace.PlaceGroup{Name: a.Group.Name, Member: a.Group.Member}
	}
	return req
}

// FetchArgs are fetch's arguments: the place's id and FetchRequest's fields.
// The id is the harness's, not the model's: the harness removes "id" from
// the schema the model is given and sets it to the session's own place (see
// the package doc). A call's id is checked as every place tool's is (needID),
// and its dir must be clean (CheckDir): "x/../secret", "./secret", "secret/"
// and a dir with a newline are refused.
type FetchArgs struct {
	ID        string   `json:"id" desc:"The place's id, as make gave it"`
	Ecosystem string   `json:"ecosystem" desc:"The ecosystem, from the maker's config"`
	Dir       string   `json:"dir,omitempty" desc:"The directory the dependencies are added in, relative to the location; empty is the location itself"`
	Add       []string `json:"add,omitempty" desc:"The packages to add, as the ecosystem names them"`
	Stamp     string   `json:"stamp,omitempty" desc:"Set by the harness; leave it out"`
}

func (a FetchArgs) request() workspace.FetchRequest {
	return workspace.FetchRequest{Ecosystem: a.Ecosystem, Dir: a.Dir, Add: a.Add}
}

// PlaceArgs are the arguments of return, abandon, discards and status:
// the place's id alone.
type PlaceArgs struct {
	ID    string `json:"id" desc:"The place's id, as make gave it"`
	Stamp string `json:"stamp,omitempty" desc:"Set by the harness; leave it out"`
}

// SweepArgs are sweep's arguments: none, but the stamp field every tool
// declares.
type SweepArgs struct {
	Stamp string `json:"stamp,omitempty" desc:"Set by the harness; leave it out"`
}

// failure is the record an error result carries: the partial result the
// method returned beside the error, if any, and whether the error is
// workspace.ErrModeUnsupported. It is Recordable, so the record crosses an
// MCP connection under the record key, and connect reads it back.
type failure struct {
	ModeUnsupported bool            `json:"mode_unsupported,omitempty"`
	Partial         json.RawMessage `json:"partial,omitempty"`
}

// RecordNS names the record's namespace (agenttool.Recordable).
func (failure) RecordNS() string { return RecordNS }

// tool is a tool of the set: its arguments A decoded from the call (with
// the field names exact, as the standard tools check them), its schema
// reflected from A, and its facts claim, when it makes one, over the
// arguments.
func tool[A any](name, desc string, run func(context.Context, A) (agenttool.Result, error), facts func(A) agenttool.Facts) agenttool.Tool {
	schema, err := agenttool.SchemaFor[A]()
	if err != nil {
		panic(fmt.Sprintf("maker: schema of %s: %v", name, err))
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

// decode reads raw arguments into A, refusing a key that is one of fields
// in another case (exactKeys).
func decode[A any](raw json.RawMessage, fields []string) (A, error) {
	var a A
	if err := exactKeys(raw, fields...); err != nil {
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
// the decoder would take the last of two such keys. It is tools' exactKeys,
// which this package cannot import.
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

// done is the result of a method that returned v and err: v as JSON, the
// text content. Beside an error, v travels as the record's partial result
// when it is not zero, so every method's partial value crosses the same way.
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

// failed is an error result: its text is the error, and its record carries
// the partial result and the mode flag when there is either.
func failed(err error, partial json.RawMessage) (agenttool.Result, error) {
	res := agenttool.Text(err.Error())
	f := failure{Partial: partial, ModeUnsupported: errors.Is(err, workspace.ErrModeUnsupported)}
	if f.Partial != nil || f.ModeUnsupported {
		res.Details = f
	}
	return res, err
}

// runningAs is the immediate result of a task: the call's work runs on
// as the task, whose result comes when it ends.
func runningAs(tool string) func(agenttool.Task) agenttool.Result {
	return func(t agenttool.Task) agenttool.Result {
		return agenttool.Text(fmt.Sprintf("%s is running as task %s. Its result comes to you by itself as a message when it ends; go on with other work.", tool, t.ID()))
	}
}

// maxIDLen is the longest place id a call may name.
const maxIDLen = 128

// needID refuses a place id that is not one make gave: non-empty, at most
// maxIDLen bytes, made only of letters, digits, '.', '_' and '-', and not
// "." or "..". Every place tool checks its id with it, before its facts
// claim and before its run.
func needID(id string) error {
	switch {
	case id == "":
		return errors.New("id is required: the place's id, as make gave it")
	case len(id) > maxIDLen:
		return fmt.Errorf("id is %d bytes; a place's id is at most %d", len(id), maxIDLen)
	case id == "." || id == "..":
		return fmt.Errorf("id %q is not a place's id", id)
	}
	for i := range len(id) {
		c := id[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '-') {
			return fmt.Errorf("id %q holds a byte a place's id does not: only letters, digits, '.', '_' and '-'", id)
		}
	}
	return nil
}

// placeFacts claims a place's call as the place it names: place:<id>.
// A call whose id fails needID names nothing the policy can decide on.
func placeFacts(a PlaceArgs) agenttool.Facts {
	if needID(a.ID) != nil {
		return noSubjects()
	}
	return agenttool.Facts{Calls: []agenttool.FactCall{subject("place:" + a.ID)}}
}

// CheckDir refuses a fetch's dir that is not clean. "" and "." are the
// location itself. Any other must hold no control character and no newline,
// must be local to the location, and must be filepath.Clean of itself, so
// "x/../secret", "./secret" and "secret/" are refused.
func CheckDir(dir string) error {
	if dir == "" || dir == "." {
		return nil
	}
	if strings.IndexFunc(dir, unicode.IsControl) >= 0 {
		return fmt.Errorf("dir %q holds a control character or a newline", dir)
	}
	if !filepath.IsLocal(dir) {
		return fmt.Errorf("dir %q is not local to the location", dir)
	}
	if clean := filepath.Clean(dir); clean != dir {
		return fmt.Errorf("dir %q is not clean; write it as %q", dir, clean)
	}
	return nil
}

// fetchFacts claims a fetch as the place it names, place:<id>, and the
// ecosystem, the directory and each package it adds. A call whose id fails
// needID, or whose dir fails CheckDir, names nothing the policy can decide
// on.
func fetchFacts(a FetchArgs) agenttool.Facts {
	if needID(a.ID) != nil || CheckDir(a.Dir) != nil {
		return noSubjects()
	}
	dir := a.Dir
	if dir == "" {
		dir = "."
	}
	calls := []agenttool.FactCall{subject("place:" + a.ID), subject("ecosystem:" + a.Ecosystem), subject("dir:" + dir)}
	for _, p := range a.Add {
		calls = append(calls, subject("package:"+p))
	}
	return agenttool.Facts{Calls: calls}
}

// noSubjects is a claim that names nothing: empty and non-nil, so a reader
// does not take it for the call itself (agenttool.Facts).
func noSubjects() agenttool.Facts {
	return agenttool.Facts{Calls: []agenttool.FactCall{}}
}

// subject is one subject a call touches, as the policy reads it: the
// claiming tool's own arguments, with the subject in its "subject" key.
func subject(s string) agenttool.FactCall {
	a, _ := json.Marshal(map[string]string{"subject": s})
	return agenttool.FactCall{Args: a, Text: s}
}
