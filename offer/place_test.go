package offer

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agentecosystem"
	workspace "github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/ecosystem"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/place"
	"github.com/ChristopherDavenport/workspace-mcp/tools"
	"github.com/ChristopherDavenport/workspace-mcp/toolset"
)

// madePlace is a statement a maker vouches for, with a member of each kind the
// maker may state.
func madePlace() *workspace.Place {
	return &workspace.Place{
		Network: &workspace.Network{Source: workspace.SourceMade, Mode: workspace.NetworkNone},
		Limits:  &workspace.Limits{Source: workspace.SourceMade, PIDs: 256},
	}
}

// placeClient is a client connected in memory to srv, with the session it
// reads the place from.
func placeClient(t *testing.T, srv *Server) *sdk.ClientSession {
	t.Helper()
	ctx := context.Background()
	st, ct := sdk.NewInMemoryTransports()
	ss, err := srv.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ss.Close() })
	cs, err := sdk.NewClient(&sdk.Implementation{Name: "test", Version: "test"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

// placeServer is a server over a local workspace in dir, with o.
func placeServer(t *testing.T, dir string, o ServeOptions) (*Server, error) {
	t.Helper()
	ws, err := workspace.NewLocal(dir, tools.DefaultEnv(nil))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ws.Close() })
	o.Name, o.Version = "workspace-mcp", "test"
	srv, err := NewServer(o, toolset.Env{Workspace: ws, Files: tools.NewFiles(ws)}, toolset.Standard())
	if err == nil {
		t.Cleanup(func() { srv.Close() })
	}
	return srv, err
}

// hasPlace says the client's listing carries the place resource.
func hasPlace(t *testing.T, cs *sdk.ClientSession) bool {
	t.Helper()
	res, err := cs.ListResources(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	return slices.ContainsFunc(res.Resources, func(r *sdk.Resource) bool { return r.URI == workspace.PlaceURI })
}

func TestAServerWithAMadePlaceServesItAsAResourceAndInstructions(t *testing.T) {
	made := madePlace()
	srv, err := placeServer(t, t.TempDir(), ServeOptions{Place: made})
	if err != nil {
		t.Fatal(err)
	}
	cs := placeClient(t, srv)
	if got, want := cs.InitializeResult().Instructions, place.Render(*made); got != want {
		t.Errorf("instructions = %q, want %q", got, want)
	}
	if !hasPlace(t, cs) {
		t.Fatalf("the listing has no %s resource", workspace.PlaceURI)
	}
	res, err := cs.ReadResource(context.Background(), &sdk.ReadResourceParams{URI: workspace.PlaceURI})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Contents) != 1 || res.Contents[0].MIMEType != "application/json" {
		t.Fatalf("contents = %+v, want one application/json item", res.Contents)
	}
	var got workspace.Place
	if err := json.Unmarshal([]byte(res.Contents[0].Text), &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, *made) {
		t.Errorf("served statement = %+v, want %+v", got, *made)
	}
}

func TestAServerWithNoPlaceServesNoResourceAndNoInstructions(t *testing.T) {
	tests := []struct {
		name string
		o    ServeOptions
	}{
		{"no place and no observation", ServeOptions{}},
		{"an empty made place", ServeOptions{Place: &workspace.Place{}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, err := placeServer(t, t.TempDir(), tt.o)
			if err != nil {
				t.Fatal(err)
			}
			cs := placeClient(t, srv)
			if got := cs.InitializeResult().Instructions; got != "" {
				t.Errorf("instructions = %q, want none", got)
			}
			if hasPlace(t, cs) {
				t.Errorf("the listing has %s, want none", workspace.PlaceURI)
			}
			if _, err := cs.ReadResource(context.Background(), &sdk.ReadResourceParams{URI: workspace.PlaceURI}); err == nil {
				t.Errorf("reading %s gave no error, want one", workspace.PlaceURI)
			}
		})
	}
}

func TestAServerRefusesAMadePlaceThatIsInvalid(t *testing.T) {
	tests := []struct {
		name  string
		place workspace.Place
	}{
		{"a network from observation", workspace.Place{Network: &workspace.Network{Source: workspace.SourceObserved, Mode: workspace.NetworkNone}}},
		{"a network that names no hosts and allows", workspace.Place{Network: &workspace.Network{Source: workspace.SourceMade, Mode: workspace.NetworkAllow}}},
		{"a negative limit", workspace.Place{Limits: &workspace.Limits{Source: workspace.SourceMade, PIDs: -1}}},
		{"an observed ecosystem in the made part", workspace.Place{Ecosystems: []workspace.Ecosystem{{Name: "go", Source: workspace.SourceObserved}}}},
		{"a declared note in the made part", workspace.Place{Notes: []workspace.Note{{Source: workspace.SourceDeclared, Text: "Ask first."}}}},
		{"a toolchain in the made part", workspace.Place{Toolchains: []workspace.Toolchain{{Source: workspace.SourceObserved, Name: "go", Version: "go1.26.12"}}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := placeServer(t, t.TempDir(), ServeOptions{Place: &tt.place}); err == nil {
				t.Errorf("NewServer accepted %+v, want an error", tt.place)
			}
		})
	}
}

// TestObservingAddsTheDeclaredAndObservedMembers serves a project whose
// manifest names an ecosystem with a version command that prints a version.
// The command runs through the workspace, so the probe is the real one.
func TestObservingAddsTheDeclaredAndObservedMembers(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "tool.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	eco, err := agentecosystem.FromConfig("tool", agentecosystem.Config{Detect: []string{"tool.json"}, Version: []string{"sh", "-c", "echo tool-1.0"}})
	if err != nil {
		t.Fatal(err)
	}
	srv, err := placeServer(t, dir, ServeOptions{Observe: true, Ecosystems: []ecosystem.Ecosystem{eco}})
	if err != nil {
		t.Fatal(err)
	}
	cs := placeClient(t, srv)
	want := strings.Join([]string{
		"The place you work in:",
		"Ecosystem tool [declared]: detected by tool.json.",
		"Toolchains [observed]: sh tool-1.0.",
	}, "\n")
	if got := cs.InitializeResult().Instructions; got != want {
		t.Errorf("instructions = %q, want %q", got, want)
	}
	if !hasPlace(t, cs) {
		t.Errorf("the listing has no %s resource, want one", workspace.PlaceURI)
	}
}

// TestTheObservationEndsWithTheServersDone: a version command that runs for a
// minute is cut short when the server's Done has closed, so the server is built
// at once. Without the cut the command runs to the probe's own timeout, five
// seconds, which the bound below is under.
func TestTheObservationEndsWithTheServersDone(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "tool.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	eco, err := agentecosystem.FromConfig("tool", agentecosystem.Config{Detect: []string{"tool.json"}, Version: []string{"sleep", "60"}})
	if err != nil {
		t.Fatal(err)
	}
	ws, err := workspace.NewLocal(dir, tools.DefaultEnv(nil))
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	done := make(chan struct{})
	close(done)
	start := time.Now()
	srv, err := NewServer(ServeOptions{Name: "workspace-mcp", Version: "test", Done: done, Observe: true, Ecosystems: []ecosystem.Ecosystem{eco}},
		toolset.Env{Workspace: ws, Files: tools.NewFiles(ws)}, toolset.Standard())
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("NewServer took %v with its Done closed, want the observation cut short", d)
	}
}
