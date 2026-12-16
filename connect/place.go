package connect

// The place statement an offering serves (agentworkspace's RFC 0001 §13): the
// resource workspace:///place, which offer serves with the server's
// instructions. A client reads it here, and renders it or merges it with
// what it knows of the place (package place renders it, and workspace's
// MergePlace merges it).

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	workspace "github.com/ChristopherDavenport/agentworkspace"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/handshake"
)

// Place is the place statement the executor serves, as the executor gave it:
// the made part its maker handed in and the members it observed or declared.
// It returns (nil, nil) when the server lists no place resource, as an
// offering with no statement does. Members the statement's type does not
// know are ignored, as RFC 0001 §13 has a reader do. Place does not validate
// the statement or drop anything from it, so a reader must not rely on it raw:
// a reader merges its own made part over it with workspace.MergePlace(mine, *p),
// which keeps only what may be kept, and renders the result with place.Render,
// which bounds it.
func (r *Remote) Place(ctx context.Context) (*workspace.Place, error) {
	p, err := r.readPlace(ctx, workspace.PlaceURI)
	if err != nil {
		return nil, fmt.Errorf("connect: reading the place statement: %w", err)
	}
	return p, nil
}

// ServerPlace is the place statement of the MCP server called name, which runs
// apart from the executor's tools (a box's unit): the resource
// handshake.ServerPlaceURI(name), bounded and read as Place reads the place's.
// It returns (nil, nil) when the server lists no such resource, and an error
// for a name no server may have. The statement is only as good as the trust in
// the server: a client believes it on an in-process connection, or of a program
// it started itself. Like Place, it does not validate the statement or drop
// anything from it.
func (r *Remote) ServerPlace(ctx context.Context, name string) (*workspace.Place, error) {
	if !workspace.ValidServerName(name) {
		return nil, fmt.Errorf("connect: %q is not a server's name", name)
	}
	p, err := r.readPlace(ctx, handshake.ServerPlaceURI(name))
	if err != nil {
		return nil, fmt.Errorf("connect: reading the place statement of server %q: %w", name, err)
	}
	return p, nil
}

// readPlace reads the place statement at uri, or (nil, nil) when the server
// lists no such resource.
func (r *Remote) readPlace(ctx context.Context, uri string) (*workspace.Place, error) {
	var p *workspace.Place
	err := r.readFiles(ctx, func(cs *sdk.ClientSession) error {
		listed, err := listsResource(ctx, cs, uri)
		if err != nil || !listed {
			return err
		}
		res, err := cs.ReadResource(ctx, &sdk.ReadResourceParams{URI: uri})
		if err != nil {
			return err
		}
		if len(res.Contents) == 0 {
			return fmt.Errorf("the place statement has no contents")
		}
		if n := len(res.Contents[0].Text); n > maxPlaceBytes {
			return fmt.Errorf("the place statement is %d bytes, more than the %d read", n, maxPlaceBytes)
		}
		var got workspace.Place
		if err := json.Unmarshal([]byte(res.Contents[0].Text), &got); err != nil {
			return fmt.Errorf("the place statement: %w", err)
		}
		p = &got
		return nil
	})
	if err != nil {
		return nil, err
	}
	return p, nil
}

// maxPlaceBytes bounds the statement a server may send: a place statement is
// a few kilobytes, and the server is not trusted to keep it so.
const maxPlaceBytes = 256 << 10

// maxResourcePages bounds the pages of a resource listing read: a server that
// hands out cursors without end is not read without end.
const maxResourcePages = 64

// listsResource reports whether the server lists the resource with uri, reading
// the pages of its listing until it finds it or the pages end, and no more than
// maxResourcePages of them.
func listsResource(ctx context.Context, cs *sdk.ClientSession, uri string) (bool, error) {
	params := &sdk.ListResourcesParams{}
	for range maxResourcePages {
		res, err := cs.ListResources(ctx, params)
		if err != nil {
			return false, err
		}
		if slices.ContainsFunc(res.Resources, func(x *sdk.Resource) bool { return x.URI == uri }) {
			return true, nil
		}
		if res.NextCursor == "" {
			return false, nil
		}
		params = &sdk.ListResourcesParams{Cursor: res.NextCursor}
	}
	return false, fmt.Errorf("the server's resource listing runs past %d pages", maxResourcePages)
}
