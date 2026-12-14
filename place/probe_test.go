package place

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	workspace "github.com/ChristopherDavenport/agentworkspace"
)

// TestProbePathDropsWhatIsInsideTheWorkspace pins which of a workspace's PATH
// entries a probe keeps: the relative and the empty ones, and those inside the
// root as their path reads or as their links resolve, are dropped.
func TestProbePathDropsWhatIsInsideTheWorkspace(t *testing.T) {
	ws := t.TempDir()
	outside := t.TempDir()
	for _, d := range []string{filepath.Join(ws, "bin"), filepath.Join(outside, "tools")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// into looks outside the workspace and leads into its bin; toolsLink leads
	// outside, so it is kept as written; alias is the workspace given through a link.
	into := filepath.Join(outside, "into")
	toolsLink := filepath.Join(outside, "tools-link")
	alias := filepath.Join(outside, "alias")
	for _, l := range []struct{ from, to string }{
		{into, filepath.Join(ws, "bin")},
		{toolsLink, filepath.Join(outside, "tools")},
		{alias, ws},
	} {
		if err := os.Symlink(l.to, l.from); err != nil {
			t.Fatal(err)
		}
	}
	tests := []struct {
		name string
		root string
		env  []string
		want string
	}{
		{"outside entries are kept in order", ws, []string{"PATH=/opt/tools/bin:/usr/bin"}, "/opt/tools/bin:/usr/bin"},
		{"an entry inside the root is dropped", ws, []string{"PATH=" + ws + "/bin:/usr/bin"}, "/usr/bin"},
		{"the root itself is dropped", ws, []string{"PATH=" + ws + ":/usr/bin"}, "/usr/bin"},
		{"a relative or empty entry is dropped", ws, []string{"PATH=bin::.:/usr/bin"}, "/usr/bin"},
		{"an unclean path into the root is dropped", ws, []string{"PATH=" + ws + "/../" + filepath.Base(ws) + "/bin:/usr/bin"}, "/usr/bin"},
		{"a link out of the root that leads into it is dropped", ws, []string{"PATH=" + into + ":" + filepath.Join(outside, "tools")}, filepath.Join(outside, "tools")},
		{"a link out that leads out is kept as written", ws, []string{"PATH=" + toolsLink + ":/usr/bin"}, toolsLink + ":/usr/bin"},
		{"the root given through a link still drops its entries", alias, []string{"PATH=" + ws + "/bin:/usr/bin"}, "/usr/bin"},
		{"a sibling whose name starts like the root is kept", ws, []string{"PATH=" + ws + "2/bin"}, ws + "2/bin"},
		{"only entries inside the root leave none", ws, []string{"PATH=" + ws + "/bin"}, ""},
		{"the last PATH is the one used", ws, []string{"PATH=/usr/bin", "PATH=" + ws + "/bin"}, ""},
		{"no PATH leaves none", ws, []string{"HOME=/h"}, ""},
		{"no root leaves none", "", []string{"PATH=/usr/bin"}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := probePath(tt.root, tt.env); got != tt.want {
				t.Errorf("probePath = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestProbeEnvExpandsHomeAndLeavesOutWhatItCannot pins the offline variables a
// probe gets: {home} expanded to the home, a variable that cannot be expanded left
// out, and PATH last whatever an ecosystem names.
func TestProbeEnvExpandsHomeAndLeavesOutWhatItCannot(t *testing.T) {
	offline := map[string]string{
		"GOMODCACHE": "{home}/go/pkg/mod",
		"GOFLAGS":    "-mod=readonly",
		"PATH":       "/evil",
	}
	tests := []struct {
		name    string
		offline map[string]string
		home    string
		want    []string
	}{
		{"a home expands the placeholder", offline, "/home/u", []string{"GOFLAGS=-mod=readonly", "GOMODCACHE=/home/u/go/pkg/mod", "PATH=/usr/bin"}},
		{"no home leaves the placeholder's variable out", offline, "", []string{"GOFLAGS=-mod=readonly", "PATH=/usr/bin"}},
		{"a relative home is no home", offline, "h", []string{"GOFLAGS=-mod=readonly", "PATH=/usr/bin"}},
		{"a placeholder that is not leading is left out", map[string]string{"X": "/a/{home}"}, "/home/u", []string{"PATH=/usr/bin"}},
		{"no offline variables leave PATH alone", nil, "/home/u", []string{"PATH=/usr/bin"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := probeEnv(tt.offline, tt.home, "/usr/bin"); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("probeEnv = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestObserveRunsNothingWithoutAProbePath pins that a workspace with no PATH, no
// root, or only entries inside its root gets no probe at all.
func TestObserveRunsNothingWithoutAProbePath(t *testing.T) {
	tests := []struct {
		name string
		root string
		env  []string
	}{
		{"no PATH", "/ws/project", []string{"HOME=/h"}},
		{"no root", "", []string{"PATH=/usr/bin"}},
		{"a PATH inside the root", "/ws/project", []string{"PATH=/ws/project/bin"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ws := wsAt(func(context.Context, workspace.Command) (*workspace.Output, error) {
				return answer("go1.99\n", 0)
			})
			ws.root, ws.env = tt.root, tt.env
			if got := Observe(context.Background(), ws, shipped(t, "go")); got != nil || len(ws.cmds) != 0 {
				t.Errorf("Observe = %+v after %d commands, want none", got, len(ws.cmds))
			}
		})
	}
}

// TestObserveNeverRunsAProgramOfTheWorkspace plants a go and a sh in a real
// workspace's bin, which a PATH names ahead of an outside directory, and checks
// that the probe runs neither: the version is the outside go's, and no marker is
// written. The second case names the planted bin through an outside link.
func TestObserveNeverRunsAProgramOfTheWorkspace(t *testing.T) {
	tests := []struct {
		name string
		// entry is the PATH entry that leads to the workspace's bin, given the
		// workspace's and the outside directory's paths.
		entry func(bin, outside string) string
	}{
		{"a PATH entry inside the workspace", func(bin, _ string) string { return bin }},
		{"a PATH entry that links into the workspace", func(bin, _ string) string {
			link := filepath.Join(t.TempDir(), "link")
			if err := os.Symlink(bin, link); err != nil {
				t.Fatal(err)
			}
			return link
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ws := t.TempDir()
			bin := filepath.Join(ws, "bin")
			if err := os.Mkdir(bin, 0o755); err != nil {
				t.Fatal(err)
			}
			marker := filepath.Join(ws, "marker")
			for _, name := range []string{"go", "sh"} {
				script := "#!/bin/sh\necho ran > '" + marker + "'\necho 'go version planted'\n"
				if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			outside := t.TempDir()
			if err := os.WriteFile(filepath.Join(outside, "go"), []byte("#!/bin/sh\necho 'go version go1.99 linux/amd64'\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			path := tt.entry(bin, outside) + ":" + outside
			w, err := workspace.NewLocal(ws, []string{"PATH=" + path})
			if err != nil {
				t.Fatal(err)
			}
			defer w.Close()
			got := Observe(context.Background(), w, shipped(t, "go"))
			want := []workspace.Toolchain{{Source: workspace.SourceObserved, Name: "go", Version: "go version go1.99 linux/amd64"}}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("Observe = %+v, want %+v", got, want)
			}
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Errorf("the workspace's program ran: marker stat = %v", err)
			}
		})
	}
}
