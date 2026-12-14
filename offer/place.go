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
	"os"

	workspace "github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/ecosystem"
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

// statementOf is the statement o asks a server to serve over ws. o.Place is
// checked first: a made part that fails Validate is refused, so a server
// never starts on one. Each of its members keeps its own source, through
// workspace.MergePlace, so only the made part carries a made member, and the
// declared and observed ones go beside it.
func statementOf(o ServeOptions, ws workspace.Workspace) (placeStatement, error) {
	var made workspace.Place
	if o.Place != nil {
		if err := o.Place.Validate(); err != nil {
			return placeStatement{}, fmt.Errorf("executor: the place statement is refused: %w", err)
		}
		made = *o.Place
	}
	var other workspace.Place
	if o.Observe {
		eco := o.Ecosystems
		if eco == nil {
			var err error
			if eco, err = ecosystem.Defaults(); err != nil {
				return placeStatement{}, err
			}
		}
		other.Ecosystems = declaredOf(ws, eco)
		other.Toolchains = place.Observe(context.Background(), ws, eco)
	}
	st := workspace.MergePlace(made, other)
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

// declaredOf is the ecosystems of eco the workspace's project declares. Only
// a local workspace has a directory this process can read, so any other gives
// none: a remote workspace's manifests are not seen here.
func declaredOf(ws workspace.Workspace, eco []ecosystem.Ecosystem) []workspace.Ecosystem {
	l, ok := ws.(*workspace.Local)
	if !ok {
		return nil
	}
	root, err := os.OpenRoot(l.Root())
	if err != nil {
		return nil
	}
	defer root.Close()
	return place.Declared(root, eco)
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
