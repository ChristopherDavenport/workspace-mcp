package place

import (
	"strings"
	"testing"

	workspace "github.com/ChristopherDavenport/agentworkspace"
)

func TestRenderAnInternalNetworkWithoutServices(t *testing.T) {
	p := workspace.Place{
		Network: &workspace.Network{Source: workspace.SourceMade, Mode: workspace.NetworkInternal},
		Notes:   []workspace.Note{{Source: workspace.SourceMade, Text: `the place is "web" in the group "site"`}},
	}
	got := Render(p)
	if strings.Contains(got, "services below") || !strings.Contains(got, "only what the notes name") || !strings.Contains(got, `in the group "site"`) {
		t.Errorf("Render =\n%s", got)
	}
}

func TestRenderTheInternalNetworkAndTheServices(t *testing.T) {
	p := workspace.Place{
		Network: &workspace.Network{Source: workspace.SourceMade, Mode: workspace.NetworkInternal},
		Services: []workspace.PlaceService{
			{Name: "db", Expose: []int{5432, 5433}, State: workspace.ServiceStateReady},
			{Name: "cache\x1b[2J", State: workspace.ServiceStateStarting},
		},
	}
	want := "The place you work in:\n" +
		"Network [made]: internal network: the services below, what the notes name and nothing else; no route out.\n" +
		"Services [made]: db (port 5432, 5433, ready); cache (2J (starting). Each is reached by its name from the place, and nowhere else; `services` shows where they are now."
	if got := Render(p); got != want {
		t.Errorf("Render =\n%s\nwant\n%s", got, want)
	}
}
