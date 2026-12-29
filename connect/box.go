package connect

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/ChristopherDavenport/agenttool"
	"github.com/ChristopherDavenport/agenttool/mcpclient"
	workspace "github.com/ChristopherDavenport/agentworkspace"

	"github.com/ChristopherDavenport/workspace-mcp/handshake"
	"github.com/ChristopherDavenport/workspace-mcp/tools"
)

// Caller is what a server's tools are called through: a Remote, or a client of
// an MCP connection (CallerOf).
type Caller interface {
	Call(ctx context.Context, c Call) (agenttool.Result, error)
}

// CallerOf is a Caller over r, for a program that keeps its connections as
// mcpclient's. r is connected with mcpclient.WithRecords(handshake.MakerRecordNS):
// without it a failed call has its text and no more, no partial result and no
// Reason.
func CallerOf(r *mcpclient.Remote) Caller { return clientTools{r} }

type clientTools struct{ r *mcpclient.Remote }

func (c clientTools) Call(ctx context.Context, call Call) (agenttool.Result, error) {
	name, list := c.r.Name(call.Tool), c.r.Tools()
	i := slices.IndexFunc(list, func(t agenttool.Tool) bool { return t.Name() == name })
	if i < 0 {
		return agenttool.Result{}, fmt.Errorf("the server has no tool %s", call.Tool)
	}
	return list[i].Execute(ctx, call.Call)
}

// BoxEndTimeout bounds each call of a Box that ends a place or moves its work.
// It is the box server's own bound.
const BoxEndTimeout = 10 * time.Minute

// Box is the client of a box server's own tools (package box), for the harness:
// what it calls at a session's start and end, outside the model. A connection
// has one place, got by Make, Derive or Reopen, and ended by Return or Abandon.
//
// The place ends with its connection, however that ends: the box returns the work
// itself, leaves a persistent place running and lets a derived or reopened one
// rest. Over a Remote that dials again, the call in flight as the connection was
// cut fails, saying so, and those after it are of a new session, which has no
// place: a Return fails, and a Make makes another place, EMPTY of what was done in
// the first.
//
// Make, Return and Abandon are tools of the box's place set. The others are of
// its places set, which is served to a connection that asked for it by ID
// (box.PlacesSetID, in ConnectOptions.Sets).
//
// Each call runs inline: a server that answers one with a task is an error. An
// error has the server's text, workspace.ErrModeUnsupported for a mode it does
// not allow, and its Reason when it gave one. What a call did before it failed
// comes back beside the error. Return, Abandon, Bring, Land and Drop are not
// cut by the caller's cancel, since half of one is worse than a wait: each ends
// when the box does, or at BoxEndTimeout. Sweep, Make, Derive, Reopen and Derived
// have no bound but the caller's context.
type Box struct{ c Caller }

// NewBox is the client of the box server that c calls.
func NewBox(c Caller) *Box { return &Box{c: c} }

// BoxMake is what a Make asks for; the zero value is a clone that ends with its
// session. The box refuses what its server does not allow.
type BoxMake struct {
	Mode       workspace.MakeMode `json:"mode,omitempty"`
	Persistent bool               `json:"persistent,omitempty"`
	// Group is the group the place joins and Member its name there, given together
	// (workspace.PlaceGroup); neither is none, of a Derive too.
	Group  string `json:"group,omitempty"`
	Member string `json:"member,omitempty"`
}

// BoxDerive is what a Derive asks for: a copy of the place From, which another
// connection of the server holds.
type BoxDerive struct {
	From   string `json:"from"`
	Group  string `json:"group,omitempty"`
	Member string `json:"member,omitempty"`
}

// BoxPlace is the place a connection got. Its statement (Place) is the whole one
// the box gives.
type BoxPlace struct {
	workspace.Made
	// Found says that the place was there before: a persistent one found
	// running, or one derived or reopened.
	Found bool
}

// BoxReturned is what an end brought back. Its Summary is the words for it.
type BoxReturned struct {
	workspace.Returned
	// Checks says of each of the box's checks whether it covers the work a
	// Return carried.
	Checks []BoxCheck `json:"checks,omitempty"`
}

// BoxCheck is a check's last run, as a Return answers it.
type BoxCheck struct {
	Check   string `json:"check"`
	LastRun int    `json:"last_run"`
	// State is how the last run ended, "none" when there was none.
	State string `json:"state"`
	// TreeIsRun is "true" when the work returned is what the run was of, "false"
	// when it changed after it, and otherwise not known.
	TreeIsRun string `json:"returned_tree_is_run"`
	// Uncovered are the heads the return carried that the check does not cover.
	Uncovered []BoxHead `json:"unnamed"`
	// Manifests are the files, such as go.mod, that had changed since the start
	// when the check ran, so that a pass may rest on the change.
	Manifests []string `json:"manifests_changed"`
}

// BoxHead is the refs of one repository of a place.
type BoxHead struct {
	Path string   `json:"path"`
	Refs []string `json:"refs"`
}

// Sweep settles the places left behind, and says what was done with each. A
// session that makes places calls it before its first Make.
func (b *Box) Sweep(ctx context.Context) ([]workspace.Swept, error) {
	var out []workspace.Swept
	err := callOwn(ctx, b.c, "sweep", struct{}{}, &out, &out)
	return out, err
}

// Make makes the connection's place, or takes the location's persistent one. The
// place a failed make left behind, if any, comes back beside the error.
func (b *Box) Make(ctx context.Context, o BoxMake) (BoxPlace, error) { return b.get(ctx, "make", o) }

// Derive makes the connection's place from a snapshot of another connection's.
func (b *Box) Derive(ctx context.Context, o BoxDerive) (BoxPlace, error) {
	return b.get(ctx, "derive", o)
}

// Reopen makes the place id, which nobody holds, the connection's.
func (b *Box) Reopen(ctx context.Context, id string) (BoxPlace, error) {
	return b.get(ctx, "reopen", boxPlaceID{id})
}

func (b *Box) get(ctx context.Context, tool string, args any) (BoxPlace, error) {
	var ans struct {
		Made  workspace.Made   `json:"made"`
		Place *workspace.Place `json:"place"`
		Found bool             `json:"found"`
	}
	err := callOwn(ctx, b.c, tool, args, &ans, &ans.Made)
	if ans.Place != nil {
		ans.Made.Place = *ans.Place
	}
	return BoxPlace{Made: ans.Made, Found: ans.Found}, err
}

// Return carries the place's work back to where it was made from and ends the
// place. A derived or reopened place's work is held instead, for Bring or Land.
func (b *Box) Return(ctx context.Context) (BoxReturned, error) {
	return endBox[BoxReturned](ctx, b, "return", struct{}{})
}

// Abandon ends the place and drops its work. The result says what was kept.
func (b *Box) Abandon(ctx context.Context) (BoxReturned, error) {
	return endBox[BoxReturned](ctx, b, "abandon", struct{}{})
}

// Bring writes the held work of the returned place from into the connection's
// place, on branches under the name as, and ends from.
func (b *Box) Bring(ctx context.Context, from, as string) (workspace.Brought, error) {
	return endBox[workspace.Brought](ctx, b, "bring", struct {
		From string `json:"from"`
		As   string `json:"as"`
	}{from, as})
}

// Land lands the held work of the returned place id, which nobody holds, where
// the first place was made from, and ends it.
func (b *Box) Land(ctx context.Context, id string) (BoxReturned, error) {
	return endBox[BoxReturned](ctx, b, "land", boxPlaceID{id})
}

// Drop ends the place id, which nobody holds, with its work.
func (b *Box) Drop(ctx context.Context, id string) (workspace.Dropped, error) {
	return endBox[workspace.Dropped](ctx, b, "drop", boxPlaceID{id})
}

// Derived lists the places derived from the place id.
func (b *Box) Derived(ctx context.Context, id string) ([]workspace.DerivedChild, error) {
	var out struct {
		Derived []workspace.DerivedChild `json:"derived"`
	}
	err := callOwn(ctx, b.c, "derived", struct {
		Of string `json:"of"`
	}{id}, &out, &out)
	return out.Derived, err
}

type boxPlaceID struct {
	Place string `json:"place"`
}

// endBox is a call that ends a place or moves its work.
func endBox[T any](ctx context.Context, b *Box, tool string, args any) (out T, err error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), BoxEndTimeout)
	defer cancel()
	err = callOwn(ctx, b.c, tool, args, &out, &out)
	return out, err
}

// callOwn calls the tool as the harness's own call, inline, and decodes its
// answer into out. On an error, the partial result its record carries, if any,
// is decoded into partial.
func callOwn(ctx context.Context, c Caller, tool string, args, out, partial any) error {
	raw, err := json.Marshal(args)
	if err != nil {
		return err
	}
	res, err := c.Call(agenttool.ContextWithTasks(ctx, nil), Call{Tool: tool, Call: agenttool.Call{Args: raw}})
	if err != nil {
		f, _ := failureOf(res.Details)
		if len(f.Partial) > 0 {
			// A partial that does not decode leaves the value out; the error stands.
			_ = json.Unmarshal(f.Partial, partial)
		}
		err = withReason(res.Details, err)
		if f.ModeUnsupported {
			return modeError{err}
		}
		return err
	}
	if res.Task != nil {
		return fmt.Errorf("executor: %s ran as a task, which this client does not wait for", tool)
	}
	text := tools.Text(res)
	if err := json.Unmarshal([]byte(text), out); err != nil {
		return fmt.Errorf("executor: %s answered %q, which is not its result: %w", tool, text, err)
	}
	return nil
}

// failure is the record an error of the maker offering or of a box carries: the
// partial result beside the error, whether the error is
// workspace.ErrModeUnsupported, and the reason code of a refusal.
type failure struct {
	ModeUnsupported bool            `json:"mode_unsupported,omitempty"`
	Partial         json.RawMessage `json:"partial,omitempty"`
	Reason          string          `json:"reason,omitempty"`
}

// failureOf reads the failure record out of details, which is the record itself
// in process and the RemoteRecord an MCP client makes of it.
func failureOf(details any) (failure, bool) {
	rec, err := agenttool.RecordOf(details)
	if err != nil || rec == nil || rec.NS != handshake.MakerRecordNS {
		return failure{}, false
	}
	var f failure
	if err := json.Unmarshal(rec.Data, &f); err != nil {
		return failure{}, false
	}
	return f, true
}

// modeError is the error of a mode the maker does not support: its text is
// the tool's, and errors.Is matches workspace.ErrModeUnsupported as well.
type modeError struct{ err error }

func (e modeError) Error() string   { return e.err.Error() }
func (e modeError) Unwrap() []error { return []error{workspace.ErrModeUnsupported, e.err} }
