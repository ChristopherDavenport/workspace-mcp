package offer

import (
	"strings"
	"testing"

	workspace "github.com/ChristopherDavenport/agentworkspace"
)

// TestAServerStatementIsCheckedWhenTheServerIsBuilt pins NewServer's checks of
// ServeOptions.ServerStatements: a name that is no server's, and a statement
// that fails Validate, are refused.
func TestAServerStatementIsCheckedWhenTheServerIsBuilt(t *testing.T) {
	ok := workspace.Place{Network: &workspace.Network{Source: workspace.SourceMade, Mode: workspace.NetworkNone}}
	bad := workspace.Place{Network: &workspace.Network{Source: workspace.SourceMade, Mode: "sideways"}}
	tests := []struct {
		name string
		in   map[string]workspace.Place
		want string
	}{
		{"name", map[string]workspace.Place{"A/b": ok}, "not a server's name"},
		{"statement", map[string]workspace.Place{"api": bad}, `server "api" is refused`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, err := placeServer(t, t.TempDir(), ServeOptions{ServerStatements: tt.in})
			if err == nil {
				srv.Close()
				t.Fatal("the server was built")
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error %v, want %q", err, tt.want)
			}
		})
	}
}
