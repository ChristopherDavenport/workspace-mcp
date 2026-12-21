package connect

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/ChristopherDavenport/agenttool"
	workspace "github.com/ChristopherDavenport/agentworkspace"

	"github.com/ChristopherDavenport/workspace-mcp/handshake"
	"github.com/ChristopherDavenport/workspace-mcp/tools"
)

// The maker offering's tool names, set and record, as package maker exports
// them. connect does not import maker; a test of maker's round trip through
// this client holds the two equal.
const (
	makerMake     = "make"
	makerFetch    = "fetch"
	makerReturn   = "return"
	makerAbandon  = "abandon"
	makerDiscards = "discards"
	makerStatus   = "status"
	makerSweep    = "sweep"
	makerRecordNS = "workspace-mcp.maker"
	makerSetID    = "workspace-mcp/maker"
	makerVersion  = "2"
)

// MakerSetID is the ID of the maker offering's set, a harness set: an executor serves
// its tools (everything but fetch) only to a session that asked for it by ID, as
// ConnectOptions.Sets or InProcessAsking do. A client of Maker asks for it.
const MakerSetID = makerSetID

// setter is an executor that reports the sets it offers (Local and Remote
// do). An executor without it is not checked.
type setter interface {
	Sets() []handshake.SetID
}

// checkMakerSet refuses an executor whose sets offer the maker set at a
// version this client does not know, or do not offer it at all.
func checkMakerSet(x Executor) error {
	s, ok := x.(setter)
	if !ok {
		return nil
	}
	for _, set := range s.Sets() {
		if set.ID == makerSetID {
			if set.Version != makerVersion {
				return fmt.Errorf("connect: the maker offering is version %s, this client knows %s", set.Version, makerVersion)
			}
			return nil
		}
	}
	return errors.New("connect: the executor offers no maker set (it is a harness set: ask for it by its ID, " + makerSetID + ")")
}

// makerFailure is the record an error from the maker offering carries
// (maker's failure): the partial result beside the error, and whether the
// error is workspace.ErrModeUnsupported.
type makerFailure struct {
	ModeUnsupported bool            `json:"mode_unsupported,omitempty"`
	Partial         json.RawMessage `json:"partial,omitempty"`
	Reason          string          `json:"reason,omitempty"`
}

// Maker is the client of the maker offering x serves: a workspace.Maker
// whose methods call the offering's tools by name through x. A result is
// the tool's text, which is the JSON of the method's value. An error from
// the tool comes back as the error with the result's text; a value the tool
// returned beside it (every method's, when it is not zero) is decoded into
// the value the method returns too; and an error the offering marked as
// workspace.ErrModeUnsupported answers errors.Is with it.
//
// The harness's calls are its own, so a call made here runs inline, not as
// a task: an executor that answers one as a task is an error.
//
// The maker set is the harness's: the executor serves it only to a session that asked
// for it by ID (MakerSetID), in ConnectOptions.Sets or InProcessAsking. fetch, the one tool
// a model is offered, is in a set of its own that needs no ask.
//
// Before a call, an executor that reports its sets (Sets, as Local and
// Remote do) must offer the maker set at the version this client knows, 1:
// one at another version, or none, is refused with an error and the call
// is not made. An executor that reports no sets is not checked.
//
// A context that ends a call ends the maker's method: over MCP the client
// sends the server a cancel, and the server's context ends with it. What a
// cancelled or lost call loses, though, is this:
//
//   - A cancelled or lost call over MCP loses its partial result, even when
//     the maker already kept work (a Return that landed some repositories).
//     In process, a cancelled call still gets the partial beside ctx.Err().
//     A cancelled fetch or return TASK loses it everywhere, since the task
//     ends cancelled with no result.
//   - The call can return before the server's Maker has stopped.
//   - A cancelled Make may leave a place that only Sweep finds.
//
// So a harness calls Return and Abandon with a context that is not its turn's
// cancellable one (context.WithoutCancel, with a timeout of its own), and it
// calls Sweep at start, to find what an earlier cancelled Make left.
func Maker(x Executor) workspace.Maker { return maker{x: x} }

type maker struct{ x Executor }

var _ workspace.Maker = maker{}

func (m maker) Make(ctx context.Context, req workspace.MakeRequest) (workspace.Made, error) {
	var out workspace.Made
	err := m.call(ctx, makerMake, req, &out)
	return out, err
}

func (m maker) Fetch(ctx context.Context, id string, req workspace.FetchRequest) (workspace.FetchResult, error) {
	var out workspace.FetchResult
	err := m.call(ctx, makerFetch, struct {
		ID string `json:"id"`
		workspace.FetchRequest
	}{id, req}, &out)
	return out, err
}

func (m maker) Return(ctx context.Context, id string) (workspace.Returned, error) {
	var out workspace.Returned
	err := m.call(ctx, makerReturn, placeID{id}, &out)
	return out, err
}

func (m maker) Discards(ctx context.Context, id string) (workspace.DiscardList, error) {
	var out workspace.DiscardList
	err := m.call(ctx, makerDiscards, placeID{id}, &out)
	return out, err
}

func (m maker) Status(ctx context.Context, id string) (workspace.PlaceStatus, error) {
	var out workspace.PlaceStatus
	err := m.call(ctx, makerStatus, placeID{id}, &out)
	return out, err
}

func (m maker) Abandon(ctx context.Context, id string) (workspace.Returned, error) {
	var out workspace.Returned
	err := m.call(ctx, makerAbandon, placeID{id}, &out)
	return out, err
}

func (m maker) Sweep(ctx context.Context) ([]workspace.Swept, error) {
	var out []workspace.Swept
	err := m.call(ctx, makerSweep, struct{}{}, &out)
	return out, err
}

// placeID is the arguments of the tools that take a place's id alone.
type placeID struct {
	ID string `json:"id"`
}

// call runs tool with args and decodes its answer into out, a pointer. On
// an error it decodes the partial value the record carries, if any, and
// returns the error; the mode flag wraps the error with
// workspace.ErrModeUnsupported.
func (m maker) call(ctx context.Context, tool string, args, out any) error {
	if err := checkMakerSet(m.x); err != nil {
		return err
	}
	raw, err := json.Marshal(args)
	if err != nil {
		return err
	}
	ctx = agenttool.ContextWithTasks(ctx, nil)
	res, err := m.x.Call(ctx, Call{Tool: tool, Call: agenttool.Call{Args: raw}})
	f, hasFailure := failureOf(res.Details)
	if err != nil {
		if hasFailure && len(f.Partial) > 0 {
			// The partial is the method's value beside its error; a value
			// that does not decode leaves out, and the error stands.
			_ = json.Unmarshal(f.Partial, out)
		}
		if hasFailure && f.ModeUnsupported {
			return modeError{err}
		}
		return err
	}
	if res.Task != nil {
		return fmt.Errorf("executor: %s ran as a task, which the maker client does not wait for", tool)
	}
	text := tools.Text(res)
	if err := json.Unmarshal([]byte(text), out); err != nil {
		return fmt.Errorf("executor: %s answered %q, which is not its result: %w", tool, text, err)
	}
	return nil
}

// failureOf reads the maker's failure record out of details, which is the
// record itself in process and the RemoteRecord an MCP client makes of it.
func failureOf(details any) (makerFailure, bool) {
	rec, err := agenttool.RecordOf(details)
	if err != nil || rec == nil || rec.NS != makerRecordNS {
		return makerFailure{}, false
	}
	var f makerFailure
	if err := json.Unmarshal(rec.Data, &f); err != nil {
		return makerFailure{}, false
	}
	return f, true
}

// modeError is the error of a mode the maker does not support: its text is
// the tool's, and errors.Is matches workspace.ErrModeUnsupported as well.
type modeError struct{ err error }

func (e modeError) Error() string   { return e.err.Error() }
func (e modeError) Unwrap() []error { return []error{workspace.ErrModeUnsupported, e.err} }
