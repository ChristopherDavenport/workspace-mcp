package offer

// The place statement a server serves (agentworkspace's RFC 0001 §13). It is
// computed once, when the server is built, from the made part the harness
// hands in and, when asked, the declared and observed members of the place:
// the ecosystems the directory declares, and the toolchains on the place's
// path. The statement is served as the resource workspace:///place, and its
// text, place.Render, as the server's instructions, so a client shows the
// same words to every model.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	workspace "github.com/ChristopherDavenport/agentworkspace"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/place"
)

// placeStatement is the statement a server serves. Its text is the
// instructions, and its data the resource's text; both are empty when the
// statement says nothing, and then the server serves neither.
type placeStatement struct {
	text string // place.Render of the statement
	data []byte // the statement as JSON
}

// statementOf is the statement o asks a server to serve over ws, which
// place.Statement makes from o.Place, checked first, and, when o.Observe is set,
// the place's own members, observed with ctx (a server's Done ends it). A
// made part that is refused is an error, so a server never starts on one.
func statementOf(ctx context.Context, o ServeOptions, ws workspace.Workspace) (placeStatement, error) {
	st, err := place.Statement(ctx, ws, o.Place, o.Observe, o.Ecosystems)
	if err != nil {
		return placeStatement{}, fmt.Errorf("executor: the place statement is refused: %w", err)
	}
	text := place.Render(st)
	if text == "" {
		return placeStatement{}, nil
	}
	data, err := json.Marshal(st)
	if err != nil {
		return placeStatement{}, fmt.Errorf("executor: the place statement: %w", err)
	}
	return placeStatement{text: text, data: data}, nil
}

// add serves the statement's resource on srv, when it has one.
func (p placeStatement) add(srv *sdk.Server) {
	if p.data == nil {
		return
	}
	srv.AddResource(placeResource(), func(_ context.Context, req *sdk.ReadResourceRequest) (*sdk.ReadResourceResult, error) {
		return placeResult(req, p.data), nil
	})
}

// addFunc serves the resource on srv, read through read at each read, for a
// place made after the server starts (ServeOptions.Statement). A read that
// read refuses fails with its error; a nil place is not made yet; and a place
// that does not Validate is refused. The check is Validate alone: the place a
// caller gives may carry observed members, which CheckMade would refuse.
func addFunc(srv *sdk.Server, read func(ctx context.Context) (*workspace.Place, error)) {
	srv.AddResource(placeResource(), func(ctx context.Context, req *sdk.ReadResourceRequest) (*sdk.ReadResourceResult, error) {
		p, err := read(ctx)
		if err != nil {
			return nil, err
		}
		if p == nil {
			return nil, errors.New("the place is not made yet")
		}
		if err := p.Validate(); err != nil {
			return nil, fmt.Errorf("the place statement is refused: %w", err)
		}
		data, err := json.Marshal(p)
		if err != nil {
			return nil, fmt.Errorf("the place statement: %w", err)
		}
		return placeResult(req, data), nil
	})
}

// placeResource is the resource workspace:///place is served as.
func placeResource() *sdk.Resource {
	return &sdk.Resource{
		URI:         workspace.PlaceURI,
		Name:        "place",
		Title:       "The place the tools act in",
		Description: "The place statement: where the workspace's tools act, each member with its source.",
		MIMEType:    "application/json",
	}
}

// placeResult is the read of the place resource at req's URI, its text data.
func placeResult(req *sdk.ReadResourceRequest, data []byte) *sdk.ReadResourceResult {
	return &sdk.ReadResourceResult{Contents: []*sdk.ResourceContents{{
		URI: req.Params.URI, MIMEType: "application/json", Text: string(data),
	}}}
}
