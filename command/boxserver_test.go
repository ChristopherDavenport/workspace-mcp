package command

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	workspace "github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/checkout"

	"github.com/ChristopherDavenport/workspace-mcp/box"
	"github.com/ChristopherDavenport/workspace-mcp/connect"
	"github.com/ChristopherDavenport/workspace-mcp/unit"
)

// valueOptions are a box server over fresh directories, made from a value.
func valueOptions(t *testing.T) BoxServerOptions {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	return BoxServerOptions{
		Config: BoxConfig{Image: "i", StateDir: filepath.Join(root, "state"), LockDir: filepath.Join(root, "lock")},
		Dir:    t.TempDir(), Self: self,
	}
}

// makeCheck is a check that runs make with the word target.
func makeCheck(target string) box.Check {
	return box.Check{Plan: workspace.Plan{Run: []workspace.PlanCommand{{Argv: []string{"make", target}}}}}
}

// A program's own config value is held to what a file's is, and its fault is a usage error.
func TestNewBoxServerChecksItsConfig(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*BoxServerOptions)
		want string
	}{
		{"no image", func(b *BoxServerOptions) { b.Config.Image = "" }, "names no image"},
		{"a network that is none", func(b *BoxServerOptions) { b.Config.Network.Internet = "some" }, `network.internet "some"`},
		{"a language with no server", func(b *BoxServerOptions) { b.Config.LanguageServers = []string{"cobol"} }, "language_servers: "},
		{"no such ecosystem", func(b *BoxServerOptions) { b.Config.EcosystemChecks = EcosystemChecks{"cobol"} }, "ecosystem_checks: "},
		{"a workdir outside", func(b *BoxServerOptions) { b.Workdir = "../x" }, "workdir"},
		{"a ceiling below none", func(b *BoxServerOptions) { b.MaxLimits.CPUs = -1 }, "ceilings"},
		{"a location that is not there", func(b *BoxServerOptions) { b.Dir = filepath.Join(b.Dir, "gone") }, "the location "},
		{"a read limit below none", func(b *BoxServerOptions) { b.MaxRead = -1 }, "MaxRead -1 is negative"},
		{"a check that says where it was derived from", func(b *BoxServerOptions) {
			ck := makeCheck("test")
			ck.Ecosystem = "go"
			b.Config.Checks = map[string]box.Check{"t": ck}
		}, `check "t" sets Ecosystem, which only a derived check has`},
		{"a check with tests it expects", func(b *BoxServerOptions) {
			ck := makeCheck("test")
			ck.Setup = 1
			b.Config.Checks = map[string]box.Check{"t": ck}
		}, `check "t" sets Setup`},
		{"off in a list", func(b *BoxServerOptions) { b.Config.EcosystemChecks = EcosystemChecks{"off"} },
			`"off" is not a name in a list`},
		// The copy would change it, and the check would run another command than was given.
		{"a word that is no UTF-8", func(b *BoxServerOptions) {
			b.Config.Checks = map[string]box.Check{"t": makeCheck("\xff")}
		}, "must be UTF-8"},
		{"a secret and an image named by tag", func(b *BoxServerOptions) {
			b.Units = []unit.Unit{{Name: "gh", Image: "example/gh:1", Command: []string{"serve"}, User: "1000:1000",
				Hosts: []string{"api.example.com"}, Secrets: map[string]unit.Secret{"TOKEN": unit.Value("a-value-of-some-length")}}}
		}, "must be named by digest"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := valueOptions(t)
			tc.edit(&b)
			bs, err := Options{Docker: &fakeDocker{}}.NewBoxServer(t.Context(), b)
			if err == nil {
				bs.Close()
				t.Fatal("a box server was made")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q, want it to hold %q", err, tc.want)
			}
		})
	}
}

// The config is the server's own from NewBoxServer on: a caller's later write to
// anything it holds changes nothing.
func TestTheConfigIsCopied(t *testing.T) {
	config := func() BoxConfig {
		c := BoxConfig{
			Image:           "i",
			EcosystemChecks: EcosystemChecks{},
			FetchAllow:      map[string][]string{"go": {"a.example.com"}},
			LanguageServers: []string{"go"},
			Services:        &ServicesConfig{File: "c.yaml", Images: []string{"db:1"}},
			Checks: map[string]box.Check{"t": {Services: []string{"db"}, Plan: workspace.Plan{
				Restore: []string{"Makefile"},
				Run:     []workspace.PlanCommand{{Argv: []string{"make"}, Env: map[string]string{"A": "1"}}},
			}}},
		}
		c.Network.Allow = []string{"b.example.com"}
		return c
	}
	mine := config()
	got, err := mine.copied()
	if err != nil {
		t.Fatal(err)
	}
	mine.FetchAllow["go"][0], mine.LanguageServers[0], mine.Network.Allow[0] = "x", "x", "x"
	mine.Services.File, mine.Services.Images[0] = "x", "x"
	check := mine.Checks["t"]
	check.Services[0], check.Plan.Restore[0], check.Plan.Run[0].Argv[0], check.Plan.Run[0].Env["A"] = "x", "x", "x", "x"
	mine.Checks["u"] = check
	// An empty list is off and nil is all, so the one must not come back as the other.
	if want := config(); !reflect.DeepEqual(got, want) {
		t.Errorf("the copy is %+v, want %+v", got, want)
	}
	if got, err := (BoxConfig{Image: "i"}).copied(); err != nil || got.EcosystemChecks != nil || got.Services != nil {
		t.Errorf("the copy of the least config is %+v, %v", got, err)
	}
}

// What a value has beyond a file's members reaches the maker and the request.
func TestTheMakerGetsTheOptionsOfAValue(t *testing.T) {
	b := valueOptions(t)
	b.Workdir, b.MaxPlaces, b.MaxLimits = "sub", 7, workspace.MakeLimits{CPUs: 3}
	b.LooksSecret = func(p string) bool { return p == ".env" }
	plan, nw, eco, err := Options{}.boxPlan(t.Context(), b, b.Self)
	if err != nil {
		t.Fatal(err)
	}
	if plan.MaxPlaces != 7 || plan.MaxLimits.CPUs != 3 || plan.LooksSecret == nil || !plan.LooksSecret(".env") {
		t.Errorf("the maker's options are %+v", plan)
	}
	if got := (Options{}).boxOptions(b, testMaker(t), nw, eco, standardSets(t)); got.Request.Workdir != "sub" {
		t.Errorf("Workdir %q", got.Request.Workdir)
	}
}

// foundMaker has a persistent place over every location.
type foundMaker struct {
	*checkout.DockerMaker
	execErr error
}

func (foundMaker) Persistent(context.Context, string) (workspace.Made, bool, error) {
	return workspace.Made{ID: "place-1"}, true, nil
}

func (m foundMaker) ExecArgv(_ context.Context, id string, req checkout.ExecRequest) ([]string, error) {
	return append([]string{"docker", "exec", id, fmt.Sprint(req.Interactive)}, req.Argv...), m.execErr
}

// A persistent place found is shown to Found with what its own program prints of its
// version, or why it could not be asked, and is taken only when Found takes it.
func TestAFoundPlaceIsShownBeforeItIsTaken(t *testing.T) {
	refused, noExec := errors.New("too old"), errors.New("no such place")
	for _, tc := range []struct {
		name    string
		exit    int
		execErr error
		refuse  error
		version string
		failed  string
	}{
		{name: "taken", version: "x workspace-mcp v1\n"},
		{name: "refused", version: "x workspace-mcp v1\n", refuse: refused},
		{name: "a program with no version", exit: 2, version: "x workspace-mcp v1\n", failed: "exit status 2"},
		{name: "a place that runs nothing", execErr: noExec, failed: noExec.Error()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeDocker{handle: func(_ context.Context, _ []string, stdout, _ io.Writer) (int, error) {
				io.WriteString(stdout, "x workspace-mcp v1\n")
				return tc.exit, nil
			}}
			b, shown := valueOptions(t), 0
			b.Found = func(made workspace.Made, version string, err error) error {
				shown++
				if made.ID != "place-1" || version != tc.version || (err == nil) != (tc.failed == "") || (err != nil && err.Error() != tc.failed) {
					t.Errorf("shown %q, %q, %v", made.ID, version, err)
				}
				return tc.refuse
			}
			o := Options{Docker: f, Self: []string{"workspace-mcp"}}
			made, found, err := o.boxOptions(b, foundMaker{testMaker(t), tc.execErr}, nil, nil, standardSets(t)).Persistent(t.Context(), b.Dir)
			if shown != 1 {
				t.Errorf("shown %d times", shown)
			}
			if taken := tc.refuse == nil; found != taken || (made.ID == "place-1") != taken || !errors.Is(err, tc.refuse) {
				t.Errorf("Persistent = %q, %v, %v", made.ID, found, err)
			}
			want := []string{"exec place-1 false " + offeringPath + " workspace-mcp version"}
			if tc.execErr != nil {
				want = nil
			}
			if got := f.recorded(); !slices.Equal(got, want) {
				t.Errorf("docker ran %q, want %q", got, want)
			}
		})
	}
}

// Why a unit did not start is told to OnStartError before the client is answered; the
// answer does not say it.
func TestAFailedStartIsTold(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("running as root, which a unit refuses")
	}
	b := valueOptions(t)
	b.Units = []unit.Unit{{Name: "gh", Image: "sha256:" + strings.Repeat("a", 64), Command: []string{"serve"}, Hosts: []string{"api.example.com"}, Secrets: map[string]unit.Secret{
		"TOKEN": func(context.Context) (string, error) { return "", errors.New("the vault is shut") },
	}}}
	var told []string
	b.OnStartError = func(name string, err error) { told = append(told, name+": "+err.Error()) }
	bs, err := Options{Docker: &fakeDocker{}}.NewBoxServer(t.Context(), b)
	if err != nil {
		t.Fatal(err)
	}
	defer bs.Close()
	r, err := connect.Dial(t.Context(), bs.Server.Dial, connect.ConnectOptions{Name: "test", Version: "1"})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := r.StartServer(t.Context(), "gh", nil); err == nil || strings.Contains(err.Error(), "the vault is shut") {
		t.Errorf("the client was told %v", err)
	}
	if len(told) != 1 || !strings.HasPrefix(told[0], "gh: ") || !strings.Contains(told[0], "the vault is shut") {
		t.Errorf("told %q", told)
	}
}

// A place's directory counts as there on any doubt, an id that is no plain name among them.
func TestAPlaceIsGoneOnlyWhenItsDirectoryIs(t *testing.T) {
	if placeDirExists("") != nil {
		t.Error("with no state directory there is a lookup")
	}
	state := t.TempDir()
	if err := os.Mkdir(filepath.Join(state, "here"), 0o700); err != nil {
		t.Fatal(err)
	}
	exists := placeDirExists(state)
	for id, want := range map[string]bool{"here": true, "gone": false, "": true, ".": true, "..": true, "../x": true, "a/b": true, "a\x00b": true} {
		if exists(id) != want {
			t.Errorf("%q: %v, want %v", id, !want, want)
		}
	}
}
