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
	srv.AddResource(&sdk.Resource{
		URI:         workspace.PlaceURI,
		Name:        "place",
		Title:       "The place the tools act in",
		Description: "The place statement: where the workspace's tools act, each member with its source.",
		MIMEType:    "application/json",
	}, func(_ context.Context, req *sdk.ReadResourceRequest) (*sdk.ReadResourceResult, error) {
		return &sdk.ReadResourceResult{Contents: []*sdk.ResourceContents{{
			URI: req.Params.URI, MIMEType: "application/json", Text: string(p.data),
		}}}, nil
	})
}
