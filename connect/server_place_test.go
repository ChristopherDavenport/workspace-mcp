package connect

import (
	"context"
	"reflect"
	"testing"

	workspace "github.com/ChristopherDavenport/agentworkspace"

	"github.com/ChristopherDavenport/workspace-mcp/offer"
)

// TestServerPlaceReadsAServersStatement pins Remote.ServerPlace: a server that
// was given a server's statement serves it back, apart from the place's, and
// one it was given none for has none (nil, no error).
func TestServerPlaceReadsAServersStatement(t *testing.T) {
	unit := workspace.Place{
		Network: &workspace.Network{Source: workspace.SourceMade, Mode: workspace.NetworkNone},
		Secrets: &workspace.Secrets{Source: workspace.SourceMade, Names: []string{"TOKEN"}},
	}
	other := workspace.Place{Limits: &workspace.Limits{Source: workspace.SourceMade, PIDs: 8}}
	r := placeRemote(t, offer.ServeOptions{ServerStatements: map[string]workspace.Place{"api": unit, "web": other}})
	ctx := context.Background()
	for name, want := range map[string]*workspace.Place{"api": &unit, "web": &other, "none": nil} {
		got, err := r.ServerPlace(ctx, name)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: ServerPlace = %+v, want %+v", name, got, want)
		}
	}
	// A server's statement is not the place's.
	if p, err := r.Place(ctx); err != nil || p != nil {
		t.Errorf("Place = %+v, %v; want none", p, err)
	}
	if _, err := r.ServerPlace(ctx, "Not/a name"); err == nil {
		t.Error("a name no server may have was read")
	}
}
