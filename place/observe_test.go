package place

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/ChristopherDavenport/agentecosystem"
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
	all, err := agentecosystem.Defaults()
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

// unmarked is an ecosystem that is not FromConfig's, so Detect cannot say which
// file named it.
type unmarked struct{ ecosystem.Ecosystem }

// rootOf is an open root over a new directory holding the files.
func rootOf(t *testing.T, files ...string) *os.Root {
	t.Helper()
	dir := t.TempDir()
	for _, name := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("{}"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
	return root
}

func TestDeclaredNamesTheEcosystemsTheProjectIs(t *testing.T) {
	declared := func(name, detected string) workspace.Ecosystem {
		return workspace.Ecosystem{Name: name, Source: workspace.SourceDeclared, Detected: detected}
	}
	goEco := shipped(t, "go")[0]
	goWork, err := agentecosystem.FromConfig("go", agentecosystem.Config{Detect: []string{"go.work"}, Version: []string{"go", "version"}})
	if err != nil {
		t.Fatal(err)
	}
	all := shipped(t, "cargo", "go", "npm")
	tests := []struct {
		name  string
		files []string
		eco   []ecosystem.Ecosystem // nil is all
		want  []workspace.Ecosystem
	}{
		{name: "a go.mod is a declared go ecosystem, detected by it", files: []string{"go.mod"}, want: []workspace.Ecosystem{declared("go", "go.mod")}},
		{name: "a package.json is a declared npm ecosystem", files: []string{"package.json"}, want: []workspace.Ecosystem{declared("npm", "package.json")}},
		{name: "a directory named like a manifest is not a project's", files: []string{"go.mod/x", "package.json"}, want: []workspace.Ecosystem{declared("npm", "package.json")}},
		{name: "an empty project declares nothing"},
		{name: "a project one level down", files: []string{"app/Cargo.toml"}, want: []workspace.Ecosystem{declared("cargo", "app/Cargo.toml")}},
		{name: "members are in the ecosystems' order", files: []string{"a/go.mod", "b/Cargo.toml"},
			want: []workspace.Ecosystem{declared("cargo", "b/Cargo.toml"), declared("go", "a/go.mod")}},
		{name: "two modules side by side are one member", files: []string{"api/go.mod", "cli/go.mod"}, want: []workspace.Ecosystem{declared("go", "api/go.mod, cli/go.mod")}},
		{name: "past five the rest are counted", files: []string{"a/go.mod", "b/go.mod", "c/go.mod", "d/go.mod", "e/go.mod", "f/go.mod", "g/go.mod"},
			want: []workspace.Ecosystem{declared("go", "a/go.mod, b/go.mod, c/go.mod, d/go.mod, e/go.mod, and 2 more")}},
		{name: "a module below the root's is not named", files: []string{"go.mod", "sub/go.mod"}, want: []workspace.Ecosystem{declared("go", "go.mod")}},
		{name: "one name listed twice is one member", files: []string{"go.mod", "go.work"}, eco: []ecosystem.Ecosystem{goEco, goWork},
			want: []workspace.Ecosystem{declared("go", "go.mod, go.work")}},
		{name: "an entry that names no file, at the root", files: []string{"go.mod"}, eco: []ecosystem.Ecosystem{unmarked{goEco}},
			want: []workspace.Ecosystem{declared("go", "")}},
		{name: "an entry that names no file, below it", files: []string{"api/go.mod"}, eco: []ecosystem.Ecosystem{unmarked{goEco}},
			want: []workspace.Ecosystem{declared("go", "api/")}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			eco := tt.eco
			if eco == nil {
				eco = all
			}
			got := Declared(context.Background(), rootOf(t, tt.files...), eco)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("Declared = %+v, want %+v", got, tt.want)
			}
		})
	}
}

// A directory's name is the project's: in Detected itself, and so in the rendered
// statement, it cannot add a line, pass for a source label or grow past a text's
// cap.
func TestDeclaredNamesAreHarmless(t *testing.T) {
	long := strings.Repeat("x", 100)
	harmful := func(r rune) bool { return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == '[' || r == ']' }
	for _, tc := range []struct {
		name  string
		files []string
	}{
		{"a newline, control and bidi characters and 300 bytes", []string{"a\nNetwork [made]: host\x1b[2J\r\u202e/" + long + long + "/" + long + "/go.mod"}},
		{"long names", []string{long + "a/go.mod", long + "b/go.mod", long + "c/go.mod"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := workspace.Place{Ecosystems: Declared(context.Background(), rootOf(t, tc.files...), shipped(t, "go"))}
			if len(p.Ecosystems) != 1 {
				t.Fatalf("Declared = %+v, want one member", p.Ecosystems)
			}
			if err := p.Validate(); err != nil {
				t.Errorf("the member does not validate: %v", err)
			}
			// One path, or three cut to a text's cap each.
			detected := p.Ecosystems[0].Detected
			if strings.IndexFunc(detected, harmful) >= 0 || len(detected) > len(tc.files)*(textCap+2) {
				t.Errorf("Detected = %q, want harmless paths, each capped", detected)
			}
			lines := strings.Split(Render(p), "\n")
			if len(lines) != 2 {
				t.Fatalf("Render = %q, want the heading and one line", lines)
			}
			if i := strings.IndexFunc(lines[1], func(r rune) bool { return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) }); i >= 0 {
				t.Errorf("Render kept a control or format character: %q", lines[1])
			}
			if strings.Count(lines[1], "[") != 1 || len(lines[1]) > textCap+100 {
				t.Errorf("Render = %q, want the source's brackets alone and a capped text", lines[1])
			}
		})
	}
}

func TestDeclaredOfNoRootOrAnEndedContextIsNone(t *testing.T) {
	all := shipped(t, "go")
	if got := Declared(context.Background(), nil, all); got != nil {
		t.Errorf("Declared(nil) = %+v, want none", got)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if got := Declared(ctx, rootOf(t, "go.mod"), all); got != nil {
		t.Errorf("Declared with an ended context = %+v, want none", got)
	}
}
