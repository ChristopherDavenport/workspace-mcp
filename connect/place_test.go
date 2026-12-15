package connect

import (
	"context"
	"reflect"
	"testing"

	workspace "github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/ecosystem"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/offer"
	"github.com/ChristopherDavenport/workspace-mcp/tools"
	"github.com/ChristopherDavenport/workspace-mcp/toolset"
)

// placeRemote is a client connected in memory to a server offer builds with o
// over a fresh directory.
func placeRemote(t *testing.T, o offer.ServeOptions) *Remote {
	t.Helper()
	ctx := context.Background()
	ws, err := workspace.NewLocal(t.TempDir(), tools.DefaultEnv(nil))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ws.Close() })
	o.Name, o.Version = "workspace-mcp", "test"
	srv, err := offer.NewServer(o, toolset.Env{Workspace: ws, Files: tools.NewFiles(ws)}, toolset.Standard())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	st, ct := sdk.NewInMemoryTransports()
	ss, err := srv.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ss.Close() })
	r, err := Connect(ctx, ct, ConnectOptions{Name: "workspace-mcp", Version: "test"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	return r
}

// TestPlaceReadsTheStatementTheServerServes pins Remote.Place: a server that
// was given a made part serves it back, and a server with no statement, or one
// that observes nothing, has none (nil, no error).
func TestPlaceReadsTheStatementTheServerServes(t *testing.T) {
	made := &workspace.Place{
		Network: &workspace.Network{Source: workspace.SourceMade, Mode: workspace.NetworkNone},
		Limits:  &workspace.Limits{Source: workspace.SourceMade, PIDs: 64},
	}
	tests := []struct {
		name string
		o    offer.ServeOptions
		want *workspace.Place
	}{
		{name: "a made part is read back", o: offer.ServeOptions{Place: made}, want: made},
		{name: "a server with no statement has none", o: offer.ServeOptions{}, want: nil},
		{
			// An empty project declares and observes nothing, so there is
			// no statement to serve.
			name: "observing an empty project has none",
			o:    offer.ServeOptions{Observe: true, Ecosystems: []ecosystem.Ecosystem{}},
			want: nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := placeRemote(t, tt.o)
			got, err := r.Place(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("Place = %+v, want %+v", got, tt.want)
			}
		})
	}
}
