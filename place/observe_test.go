package place

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	workspace "github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/ecosystem"
)

// fakeWS is a workspace whose Exec gives what run says. Every command it is
// asked is kept in cmds.
type fakeWS struct {
	run  func(ctx context.Context, cmd workspace.Command) (*workspace.Output, error)
	cmds []workspace.Command
	root string
	env  []string
}

// wsAt is a fake workspace rooted at /ws/project whose PATH holds two
// directories outside it, so a probe runs.
func wsAt(run func(ctx context.Context, cmd workspace.Command) (*workspace.Output, error)) *fakeWS {
	return &fakeWS{run: run, root: "/ws/project", env: []string{"PATH=/opt/tools/bin:/usr/bin"}}
}

func (f *fakeWS) Root() string                         { return f.root }
func (f *fakeWS) FS() fs.FS                            { return nil }
func (f *fakeWS) Env() []string                        { return f.env }
func (f *fakeWS) Descriptor() workspace.Descriptor     { return workspace.Descriptor{} }
func (f *fakeWS) Close() error                         { return nil }
func (f *fakeWS) Remove(context.Context, string) error { return nil }
func (f *fakeWS) WriteFile(context.Context, string, []byte, fs.FileMode) error {
	return nil
}
func (f *fakeWS) Exec(ctx context.Context, cmd workspace.Command) (*workspace.Output, error) {
	f.cmds = append(f.cmds, cmd)
	return f.run(ctx, cmd)
}

// shipped are the shipped ecosystems with the names given, in that order.
func shipped(t *testing.T, names ...string) []ecosystem.Ecosystem {
	t.Helper()
	all, err := ecosystem.Defaults()
	if err != nil {
		t.Fatal(err)
	}
	var out []ecosystem.Ecosystem
	for _, n := range names {
		i := slices.IndexFunc(all, func(e ecosystem.Ecosystem) bool { return e.Name() == n })
		if i < 0 {
			t.Fatalf("no shipped ecosystem %q", n)
		}
		out = append(out, all[i])
	}
	return out
}

// shortProbes makes the probe and the whole observation time out quickly, for
// the tests that wait for a timeout.
func shortProbes(t *testing.T) {
	t.Helper()
	p, o := probeTimeout, observeTimeout
	probeTimeout, observeTimeout = 20*time.Millisecond, 200*time.Millisecond
	t.Cleanup(func() { probeTimeout, observeTimeout = p, o })
}

// answer is an Exec result for one version command: its output and exit status.
func answer(stdout string, code int) (*workspace.Output, error) {
	return &workspace.Output{Stdout: []byte(stdout), ExitCode: code}, nil
}

func TestObserveReadsTheVersionsOnThePlacesPath(t *testing.T) {
	const probe = `cd / && exec "$@"`
	tests := []struct {
		name  string
		names []string
		run   func(ctx context.Context, cmd workspace.Command) (*workspace.Output, error)
		want  []workspace.Toolchain
	}{
		{
			name:  "a version prints the first line of its output",
			names: []string{"go"},
			run: func(context.Context, workspace.Command) (*workspace.Output, error) {
				return answer("go1.26.12\nignored\n", 0)
			},
			want: []workspace.Toolchain{{Source: workspace.SourceObserved, Name: "go", Version: "go1.26.12"}},
		},
		{
			name:  "a command that exits non-zero leaves its toolchain out",
			names: []string{"go"},
			run: func(context.Context, workspace.Command) (*workspace.Output, error) {
				return answer("go1.26.12\n", 1)
			},
		},
		{
			name:  "a missing tool leaves its toolchain out with no error",
			names: []string{"npm"},
			run: func(context.Context, workspace.Command) (*workspace.Output, error) {
				return nil, fs.ErrNotExist
			},
		},
		{
			name:  "a command the workspace timed out leaves its toolchain out",
			names: []string{"npm"},
			run: func(context.Context, workspace.Command) (*workspace.Output, error) {
				return &workspace.Output{ExitCode: -1, TimedOut: true}, nil
			},
		},
		{
			name:  "a command with no output leaves its toolchain out",
			names: []string{"npm"},
			run: func(context.Context, workspace.Command) (*workspace.Output, error) {
				return answer("\n", 0)
			},
		},
		{
			name:  "a command that runs past its probe's timeout leaves its toolchain out",
			names: []string{"go", "npm"},
			run: func(ctx context.Context, cmd workspace.Command) (*workspace.Output, error) {
				if cmd.Args[len(cmd.Args)-1] == "--version" {
					return answer("v22.1.0\n", 0)
				}
				<-ctx.Done()
				return nil, ctx.Err()
			},
			// npm's version command runs node, so the toolchain is node.
			want: []workspace.Toolchain{{Source: workspace.SourceObserved, Name: "node", Version: "v22.1.0"}},
		},
		{
			name:  "a version that is cleaned and capped is one line",
			names: []string{"uv"},
			run: func(context.Context, workspace.Command) (*workspace.Output, error) {
				return answer("uv 0.5.1\r\n", 0)
			},
			want: []workspace.Toolchain{{Source: workspace.SourceObserved, Name: "uv", Version: "0.5.1"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			shortProbes(t)
			ws := wsAt(tt.run)
			got := Observe(context.Background(), ws, shipped(t, tt.names...))
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("Observe = %+v, want %+v", got, tt.want)
			}
			for _, cmd := range ws.cmds {
				if len(cmd.Args) < 4 || cmd.Args[0] != "/bin/sh" || cmd.Args[1] != "-c" || cmd.Args[2] != probe || cmd.Args[3] != "sh" {
					t.Errorf("command %q does not run as /bin/sh -c %q sh <argv>", cmd.Args, probe)
				}
				if cmd.Timeout != probeTimeout {
					t.Errorf("command timeout = %v, want %v", cmd.Timeout, probeTimeout)
				}
			}
		})
	}
}

func TestObserveRunsEachVersionCommandAfterTheShell(t *testing.T) {
	ws := wsAt(func(context.Context, workspace.Command) (*workspace.Output, error) {
		return answer("v1\n", 0)
	})
	Observe(context.Background(), ws, shipped(t, "go", "npm"))
	want := [][]string{
		{"/bin/sh", "-c", `cd / && exec "$@"`, "sh", "go", "env", "GOVERSION"},
		{"/bin/sh", "-c", `cd / && exec "$@"`, "sh", "node", "--version"},
	}
	if len(ws.cmds) != len(want) {
		t.Fatalf("%d commands, want %d", len(ws.cmds), len(want))
	}
	for i, cmd := range ws.cmds {
		if !reflect.DeepEqual(cmd.Args, want[i]) {
			t.Errorf("command %d = %q, want %q", i, cmd.Args, want[i])
		}
	}
}

func TestObserveRunsNothingOnceItsContextEnded(t *testing.T) {
	shortProbes(t)
	ws := wsAt(func(ctx context.Context, cmd workspace.Command) (*workspace.Output, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if got := Observe(ctx, ws, shipped(t, "go", "npm")); len(got) != 0 {
		t.Errorf("Observe after its context ended = %+v, want none", got)
	}
	if len(ws.cmds) != 0 {
		t.Errorf("%d commands ran after the context ended, want none", len(ws.cmds))
	}
}

func TestObserveOfNoEcosystemIsNone(t *testing.T) {
	ws := wsAt(func(context.Context, workspace.Command) (*workspace.Output, error) {
		return nil, errors.New("not run")
	})
	if got := Observe(context.Background(), ws, nil); got != nil || len(ws.cmds) != 0 {
		t.Errorf("Observe(nil) = %+v after %d commands, want none", got, len(ws.cmds))
	}
}

func TestDeclaredNamesTheEcosystemsTheProjectIs(t *testing.T) {
	tests := []struct {
		name  string
		files map[string]string // regular files at the root
		dirs  []string          // directories at the root, which do not count
		want  []workspace.Ecosystem
	}{
		{
			name:  "a go.mod is a declared go ecosystem, detected by it",
			files: map[string]string{"go.mod": "module x\n"},
			want:  []workspace.Ecosystem{{Name: "go", Source: workspace.SourceDeclared, Detected: "go.mod"}},
		},
		{
			name:  "a package.json is a declared npm ecosystem",
			files: map[string]string{"package.json": "{}"},
			want:  []workspace.Ecosystem{{Name: "npm", Source: workspace.SourceDeclared, Detected: "package.json"}},
		},
		{
			name:  "a directory named like a manifest is not a project's",
			dirs:  []string{"go.mod"},
			files: map[string]string{"package.json": "{}"},
			want:  []workspace.Ecosystem{{Name: "npm", Source: workspace.SourceDeclared, Detected: "package.json"}},
		},
		{
			name: "an empty project declares nothing",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			for name, body := range tt.files {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			for _, d := range tt.dirs {
				if err := os.Mkdir(filepath.Join(dir, d), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			root, err := os.OpenRoot(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			all, err := ecosystem.Defaults()
			if err != nil {
				t.Fatal(err)
			}
			got := Declared(root, all)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("Declared = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestDeclaredOfNoRootIsNone(t *testing.T) {
	all, err := ecosystem.Defaults()
	if err != nil {
		t.Fatal(err)
	}
	if got := Declared(nil, all); got != nil {
		t.Errorf("Declared(nil) = %+v, want none", got)
	}
}
