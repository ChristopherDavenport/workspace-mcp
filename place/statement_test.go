package place

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/ChristopherDavenport/agentecosystem"
	workspace "github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/ecosystem"
)

func TestCheckMadeNamesWhatIsNotMade(t *testing.T) {
	made, observed, declared := workspace.SourceMade, workspace.SourceObserved, workspace.SourceDeclared
	tests := []struct {
		name string
		p    workspace.Place
		want string // a substring of the error; "" for none
	}{
		{"a made part passes", workspace.Place{
			Isolation:  &workspace.Isolation{Source: made, Runtime: workspace.RuntimeRunc},
			Network:    &workspace.Network{Source: made, Mode: workspace.NetworkNone},
			Files:      &workspace.Files{Source: made},
			Secrets:    &workspace.Secrets{Source: made},
			Limits:     &workspace.Limits{Source: made},
			Ecosystems: []workspace.Ecosystem{{Name: "go", Source: made}},
			Notes:      []workspace.Note{{Source: made, Text: "Run the tests."}},
		}, ""},
		{"an observed isolation", workspace.Place{Isolation: &workspace.Isolation{Source: observed, Runtime: workspace.RuntimeRunc}}, `isolation: source "observed" is not made`},
		{"a declared network", workspace.Place{Network: &workspace.Network{Source: declared, Mode: workspace.NetworkNone}}, `network: source "declared" is not made`},
		{"an observed files", workspace.Place{Files: &workspace.Files{Source: observed}}, `files: source "observed" is not made`},
		{"a declared secrets", workspace.Place{Secrets: &workspace.Secrets{Source: declared}}, `secrets: source "declared" is not made`},
		{"observed limits", workspace.Place{Limits: &workspace.Limits{Source: observed}}, `limits: source "observed" is not made`},
		{"a declared ecosystem names it", workspace.Place{Ecosystems: []workspace.Ecosystem{{Name: "npm", Source: declared}}}, `ecosystem "npm": source "declared" is not made`},
		{"a declared note", workspace.Place{Notes: []workspace.Note{{Source: declared, Text: "Ask first."}}}, `note: source "declared" is not made`},
		{"any toolchain at all", workspace.Place{Toolchains: []workspace.Toolchain{{Source: observed, Name: "go", Version: "go1.26.12"}}}, "a made part has no toolchains: they are observed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := CheckMade(tt.p)
			switch {
			case tt.want == "" && err != nil:
				t.Errorf("CheckMade = %v, want nil", err)
			case tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)):
				t.Errorf("CheckMade = %v, want an error containing %q", err, tt.want)
			}
		})
	}
}

func TestStatementRefusesAMadePartThatIsNotMade(t *testing.T) {
	tests := []struct {
		name string
		made workspace.Place
	}{
		{"an invalid part", workspace.Place{Network: &workspace.Network{Source: workspace.SourceObserved, Mode: workspace.NetworkNone}}},
		{"an observed ecosystem", workspace.Place{Ecosystems: []workspace.Ecosystem{{Name: "go", Source: workspace.SourceObserved}}}},
		{"a toolchain", workspace.Place{Toolchains: []workspace.Toolchain{{Source: workspace.SourceObserved, Name: "go", Version: "go1.26.12"}}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ws := wsAt(func(context.Context, workspace.Command) (*workspace.Output, error) { return answer("", 0) })
			for _, observe := range []bool{false, true} {
				if _, err := Statement(context.Background(), ws, &tt.made, observe, shipped(t, "go")); err == nil {
					t.Errorf("Statement(observe %v) accepted %+v, want an error", observe, tt.made)
				}
			}
		})
	}
}

func TestStatementWithoutObservationIsTheMadePart(t *testing.T) {
	made := workspace.Place{Notes: []workspace.Note{{Source: workspace.SourceMade, Text: "Run the tests."}}}
	tests := []struct {
		name string
		made *workspace.Place
		want workspace.Place
	}{
		{"no made part is an empty statement", nil, workspace.Place{}},
		{"a made part is itself", &made, made},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ws := wsAt(func(context.Context, workspace.Command) (*workspace.Output, error) { return answer("", 0) })
			got, err := Statement(context.Background(), ws, tt.made, false, nil)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("Statement = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestStatementObservesTheToolchainsOnThePath(t *testing.T) {
	ws := wsAt(func(context.Context, workspace.Command) (*workspace.Output, error) {
		return answer("go1.26.12\n", 0)
	})
	got, err := Statement(context.Background(), ws, nil, true, shipped(t, "go"))
	if err != nil {
		t.Fatal(err)
	}
	want := workspace.Place{Toolchains: []workspace.Toolchain{{Source: workspace.SourceObserved, Name: "go", Version: "go1.26.12"}}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Statement = %+v, want %+v", got, want)
	}
}

func TestStatementDeclaresTheEcosystemsOfALocalDirectory(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	// No PATH is given, so the observation finds no toolchain and the
	// statement's members are the declared ones and the made note.
	ws, err := workspace.NewLocal(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	made := &workspace.Place{Notes: []workspace.Note{{Source: workspace.SourceMade, Text: "Run the tests."}}}
	got, err := Statement(context.Background(), ws, made, true, shipped(t, "npm"))
	if err != nil {
		t.Fatal(err)
	}
	want := workspace.Place{
		Ecosystems: []workspace.Ecosystem{{Name: "npm", Source: workspace.SourceDeclared, Detected: "package.json"}},
		Notes:      []workspace.Note{{Source: workspace.SourceMade, Text: "Run the tests."}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Statement = %+v, want %+v", got, want)
	}
}

// TestObserveNamesAToolchainForItsProgram pins the name a toolchain takes: the
// base name of its command's first word, not the ecosystem's.
func TestObserveNamesAToolchainForItsProgram(t *testing.T) {
	eco, err := agentecosystem.FromConfig("nodejs", agentecosystem.Config{Detect: []string{"package.json"}, Version: []string{"/usr/local/bin/node", "--version"}})
	if err != nil {
		t.Fatal(err)
	}
	ws := wsAt(func(context.Context, workspace.Command) (*workspace.Output, error) {
		return answer("node v22.1.0\n", 0)
	})
	got := Observe(context.Background(), ws, []ecosystem.Ecosystem{eco})
	want := []workspace.Toolchain{{Source: workspace.SourceObserved, Name: "node", Version: "v22.1.0"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Observe = %+v, want %+v", got, want)
	}
}

// TestVersionOfTakesOffTheProgramsName pins the version a first output line
// names: each leading copy of the program's name and its space is taken off.
func TestVersionOfTakesOffTheProgramsName(t *testing.T) {
	tests := []struct {
		name string
		prog string // the program's name
		line string // the first output line
		want string
	}{
		{"a repeated name is taken off twice", "uv", "uv uv 0.11.32", "0.11.32"},
		{"a name before the version is taken off", "npm", "npm 10.9.0", "10.9.0"},
		{"another program's name stays", "cargo", "cargo rustc 1.95.0", "rustc 1.95.0"},
		{"a version with no name is kept", "go", "go1.26.12", "go1.26.12"},
		{"a name alone is kept", "uv", "uv", "uv"},
		{"a name that only starts like the program's is kept", "npm", "npmx 1", "npmx 1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := versionOf(tt.prog, tt.line); got != tt.want {
				t.Errorf("versionOf(%q, %q) = %q, want %q", tt.prog, tt.line, got, tt.want)
			}
		})
	}
}
