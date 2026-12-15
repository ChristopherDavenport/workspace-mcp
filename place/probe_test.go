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
			if got := probePath(tt.root, tt.env, []string{"go", "npm", "env", "node", "sh"}); got != tt.want {
				t.Errorf("probePath = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestProbePathDropsADirectoryWhoseProgramLinksIntoTheRoot pins the program
// check: a directory outside the root is dropped when one of the probed programs
// in it is a link that resolves inside the root, the whole directory with it. A
// link for a program the probe does not run keeps its directory.
func TestProbePathDropsADirectoryWhoseProgramLinksIntoTheRoot(t *testing.T) {
	ws := t.TempDir()
	bin := filepath.Join(ws, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"go", "npm", "sh"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	goDir := t.TempDir()
	npmDir := t.TempDir()
	for _, l := range []struct{ from, to string }{
		{filepath.Join(goDir, "go"), filepath.Join(bin, "go")},
		{filepath.Join(npmDir, "npm"), filepath.Join(bin, "npm")},
		{filepath.Join(npmDir, "sh"), filepath.Join(bin, "sh")},
	} {
		if err := os.Symlink(l.to, l.from); err != nil {
			t.Fatal(err)
		}
	}
	tests := []struct {
		name     string
		path     string
		programs []string
		want     string
	}{
		{"a probed program that links in drops its directory", goDir + ":/usr/bin", []string{"go"}, "/usr/bin"},
		{"a link for a program not probed keeps its directory", npmDir + ":/usr/bin", []string{"go"}, npmDir + ":/usr/bin"},
		{"a probed npm that links in drops its directory", npmDir + ":/usr/bin", []string{"npm"}, "/usr/bin"},
		{"the shell the probe names by path is a probed name too", npmDir + ":/usr/bin", []string{"sh"}, "/usr/bin"},
		{"a name not linked keeps the directory", goDir + ":/usr/bin", []string{"npm"}, goDir + ":/usr/bin"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := probePath(ws, []string{"PATH=" + tt.path}, tt.programs); got != tt.want {
				t.Errorf("probePath = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestProbeEnvExpandsHomeAndLeavesOutWhatItCannot pins the offline variables a
// probe gets: {home} expanded to the home, a variable that cannot be expanded left
// out, and PATH and the loader's variables last whatever an ecosystem names.
func TestProbeEnvExpandsHomeAndLeavesOutWhatItCannot(t *testing.T) {
	offline := map[string]string{
		"GOMODCACHE": "{home}/go/pkg/mod",
		"GOFLAGS":    "-mod=readonly",
		"PATH":       "/evil",
	}
	// tail is what a probe ends with: PATH, the library paths (empty here) and
	// the cleared preloads.
	tail := []string{"PATH=/usr/bin", "DYLD_LIBRARY_PATH=", "LD_LIBRARY_PATH=", "DYLD_INSERT_LIBRARIES=", "LD_PRELOAD="}
	tests := []struct {
		name    string
		offline map[string]string
		home    string
		want    []string
	}{
		{"a home expands the placeholder", offline, "/home/u", append([]string{"GOFLAGS=-mod=readonly", "GOMODCACHE=/home/u/go/pkg/mod"}, tail...)},
		{"no home leaves the placeholder's variable out", offline, "", append([]string{"GOFLAGS=-mod=readonly"}, tail...)},
		{"a relative home is no home", offline, "h", append([]string{"GOFLAGS=-mod=readonly"}, tail...)},
		{"a placeholder that is not leading is left out", map[string]string{"X": "/a/{home}"}, "/home/u", tail},
		{"no offline variables leave the probe's own", nil, "/home/u", tail},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := probeEnv(tt.offline, tt.home, nil, "/ws/project", "/usr/bin"); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("probeEnv = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestProbeEnvFiltersTheLoaderAndClearsPreloads pins the loader's variables a
// probe gets: each library path is the workspace's own with the empty, relative
// and inside-root entries dropped (empty when none is left), LD_PRELOAD and
// DYLD_INSERT_LIBRARIES are always set empty, and no ecosystem's offline variable
// can name them.
func TestProbeEnvFiltersTheLoaderAndClearsPreloads(t *testing.T) {
	tests := []struct {
		name    string
		offline map[string]string
		env     []string
		want    []string
	}{
		{
			name: "no loader variables give empty library paths and cleared preloads",
			env:  []string{"HOME=/h"},
			want: []string{"PATH=/usr/bin", "DYLD_LIBRARY_PATH=", "LD_LIBRARY_PATH=", "DYLD_INSERT_LIBRARIES=", "LD_PRELOAD="},
		},
		{
			name: "an entry outside the root is kept, the rest are dropped",
			env:  []string{"LD_LIBRARY_PATH=/opt/lib::rel:/ws/project/lib:/usr/lib"},
			want: []string{"PATH=/usr/bin", "DYLD_LIBRARY_PATH=", "LD_LIBRARY_PATH=/opt/lib:/usr/lib", "DYLD_INSERT_LIBRARIES=", "LD_PRELOAD="},
		},
		{
			name: "a ';' separates entries as glibc reads them",
			env:  []string{"LD_LIBRARY_PATH=/nonexist;;/ws/project/lib;/usr/lib"},
			want: []string{"PATH=/usr/bin", "DYLD_LIBRARY_PATH=", "LD_LIBRARY_PATH=/nonexist:/usr/lib", "DYLD_INSERT_LIBRARIES=", "LD_PRELOAD="},
		},
		{
			name: "an entry inside the root alone leaves the variable empty",
			env:  []string{"DYLD_LIBRARY_PATH=/ws/project/lib"},
			want: []string{"PATH=/usr/bin", "DYLD_LIBRARY_PATH=", "LD_LIBRARY_PATH=", "DYLD_INSERT_LIBRARIES=", "LD_PRELOAD="},
		},
		{
			name: "the last value of a variable is the one used",
			env:  []string{"LD_LIBRARY_PATH=/a", "LD_LIBRARY_PATH=/b"},
			want: []string{"PATH=/usr/bin", "DYLD_LIBRARY_PATH=", "LD_LIBRARY_PATH=/b", "DYLD_INSERT_LIBRARIES=", "LD_PRELOAD="},
		},
		{
			name:    "an ecosystem's preloads and library paths are overridden",
			offline: map[string]string{"LD_PRELOAD": "/evil.so", "DYLD_INSERT_LIBRARIES": "/evil.dylib", "LD_LIBRARY_PATH": "/evil"},
			env:     []string{"DYLD_LIBRARY_PATH=/usr/lib"},
			want:    []string{"PATH=/usr/bin", "DYLD_LIBRARY_PATH=/usr/lib", "LD_LIBRARY_PATH=", "DYLD_INSERT_LIBRARIES=", "LD_PRELOAD="},
		},
		{
			name: "a workspace's preload is cleared, not passed on",
			env:  []string{"LD_PRELOAD=/ws/project/evil.so", "DYLD_INSERT_LIBRARIES=/ws/project/evil.dylib"},
			want: []string{"PATH=/usr/bin", "DYLD_LIBRARY_PATH=", "LD_LIBRARY_PATH=", "DYLD_INSERT_LIBRARIES=", "LD_PRELOAD="},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := probeEnv(tt.offline, "", tt.env, "/ws/project", "/usr/bin"); !reflect.DeepEqual(got, tt.want) {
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
			if err := os.WriteFile(filepath.Join(outside, "go"), []byte("#!/bin/sh\necho go1.99\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			path := tt.entry(bin, outside) + ":" + outside
			w, err := workspace.NewLocal(ws, []string{"PATH=" + path})
			if err != nil {
				t.Fatal(err)
			}
			defer w.Close()
			got := Observe(context.Background(), w, shipped(t, "go"))
			want := []workspace.Toolchain{{Source: workspace.SourceObserved, Name: "go", Version: "go1.99"}}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("Observe = %+v, want %+v", got, want)
			}
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Errorf("the workspace's program ran: marker stat = %v", err)
			}
		})
	}
}

// TestObserveNeverRunsAProgramLinkedIntoTheWorkspace plants a marker-writing
// program in a real workspace's bin and links it, under each probed name, from a
// directory outside the workspace that PATH names first. The directory is dropped
// whole, so the marker is never written and the outside directory's go answers.
func TestObserveNeverRunsAProgramLinkedIntoTheWorkspace(t *testing.T) {
	for _, name := range []string{"go", "sh", "env", "node"} {
		t.Run(name, func(t *testing.T) {
			ws := t.TempDir()
			bin := filepath.Join(ws, "bin")
			if err := os.Mkdir(bin, 0o755); err != nil {
				t.Fatal(err)
			}
			marker := filepath.Join(ws, "marker")
			script := "#!/bin/sh\necho ran > '" + marker + "'\necho 'go planted'\n"
			if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			linked := t.TempDir()
			if err := os.Symlink(filepath.Join(bin, name), filepath.Join(linked, name)); err != nil {
				t.Fatal(err)
			}
			good := t.TempDir()
			if err := os.WriteFile(filepath.Join(good, "go"), []byte("#!/bin/sh\necho go1.99\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			w, err := workspace.NewLocal(ws, []string{"PATH=" + linked + ":" + good})
			if err != nil {
				t.Fatal(err)
			}
			defer w.Close()
			got := Observe(context.Background(), w, shipped(t, "go"))
			want := []workspace.Toolchain{{Source: workspace.SourceObserved, Name: "go", Version: "go1.99"}}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("Observe = %+v, want %+v", got, want)
			}
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Errorf("the linked program ran: marker stat = %v", err)
			}
		})
	}
}
