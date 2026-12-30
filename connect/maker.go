package connect

import (
	"context"
	"errors"
	"fmt"

	workspace "github.com/ChristopherDavenport/agentworkspace"

	"github.com/ChristopherDavenport/workspace-mcp/handshake"
)

// The maker offering's tool names and set, as package maker exports them.
// connect does not import maker; a test of maker's round trip through this
// client holds the two equal.
const (
	makerMake     = "make"
	makerFetch    = "fetch"
	makerReturn   = "return"
	makerAbandon  = "abandon"
	makerDiscards = "discards"
	makerStatus   = "status"
	makerSweep    = "sweep"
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

// Maker is the client of a maker offering (package maker), for a program that
// starts the places' offerings itself. It is not the client of a box, whose make
// takes other arguments and answers more: that is Box.
//
// It is the client of the maker offering x serves: a workspace.Maker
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

// call is callOwn, of an executor that offers the maker set. A partial value is
// the method's too.
func (m maker) call(ctx context.Context, tool string, args, out any) error {
	if err := checkMakerSet(m.x); err != nil {
		return err
	}
	return callOwn(ctx, m.x, tool, args, out, out)
}
