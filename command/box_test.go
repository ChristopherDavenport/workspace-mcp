package command

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	workspace "github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/checkout"

	"github.com/ChristopherDavenport/workspace-mcp/toolset"
)

// writeFile writes body to name in dir and returns the path.
func writeFile(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// testMaker is a docker maker over temporary directories. NewDocker does not
// run docker, so the tests need no docker.
func testMaker(t *testing.T) *checkout.DockerMaker {
	t.Helper()
	m, err := checkout.NewDocker(checkout.DockerOptions{StateDir: t.TempDir(), LockDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// boxFrom is the box server over dir of the config file at path, as Box makes it, whose
// program is self.
func boxFrom(ctx context.Context, o Options, path, dir, self string, say, warn func(string)) (*BoxServer, error) {
	b, err := loadBox(path, dir, func(string) {})
	if err != nil {
		return nil, err
	}
	b.Dir, b.Self, b.Say, b.Warn = dir, self, say, warn
	return o.NewBoxServer(ctx, b)
}

// standardSets are the sets workspace-mcp's box relays.
func standardSets(t *testing.T) []toolset.Builder {
	t.Helper()
	sets, err := Options{}.sets(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	return sets
}

// TestLoadBoxConfigReadsEveryField: a config with each field set reads back
// with each of them.
func TestLoadBoxConfigReadsEveryField(t *testing.T) {
	path := writeFile(t, t.TempDir(), "box.json", `{
		"image": "example/img:1",
		"runtime": "runc",
		"limits": {"cpus": 1.5, "memory_bytes": 1024, "pids": 64},
		"state_dir": "/var/lib/state",
		"lock_dir": "/var/lib/locks",
		"allow": {"rw": true, "persistent": true, "groups": true}
	}`)
	cfg, err := loadBoxConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Image != "example/img:1" || cfg.Runtime != "runc" || cfg.StateDir != "/var/lib/state" || cfg.LockDir != "/var/lib/locks" {
		t.Errorf("config %+v", cfg)
	}
	if cfg.Limits.CPUs != 1.5 || cfg.Limits.MemoryBytes != 1024 || cfg.Limits.PIDs != 64 {
		t.Errorf("limits %+v", cfg.Limits)
	}
	if !cfg.Allow.RW || !cfg.Allow.Persistent || !cfg.Allow.Groups {
		t.Errorf("allow %+v", cfg.Allow)
	}
}

// TestLoadBoxConfigReadsTheChecks: a check's plan, refused writes and
// description read back, with the kept runs and the clip, and reach the box's
// options.
func TestLoadBoxConfigReadsTheChecks(t *testing.T) {
	path := writeFile(t, t.TempDir(), "box.json", `{
		"image": "i",
		"check_kept_runs": 3,
		"check_clip_bytes": 512,
		"checks": {"test": {
			"plan": {"build": [{"argv": ["go", "test", "-c", "-o", "{out}/t.test", "."]}], "run": [{"argv": ["{out}/t.test"], "dir": "pkg"}], "restore": ["**/*_test.go"], "timeout_seconds": 60},
			"refuse_writes": true,
			"description": "the person's tests"
		}}
	}`)
	cfg, err := loadBoxConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	ck, ok := cfg.Checks["test"]
	if !ok || !ck.RefuseWrites || ck.Description != "the person's tests" || ck.Plan.TimeoutSeconds != 60 || ck.Plan.Run[0].Dir != "pkg" || ck.Plan.Restore[0] != "**/*_test.go" || ck.Plan.Build[0].Argv[4] != "{out}/t.test" {
		t.Errorf("check %+v", cfg.Checks)
	}
	if cfg.CheckKeptRuns != 3 || cfg.CheckClipBytes != 512 {
		t.Errorf("kept runs %d, clip %d", cfg.CheckKeptRuns, cfg.CheckClipBytes)
	}
	m, err := checkout.NewDocker(checkout.DockerOptions{StateDir: t.TempDir(), LockDir: t.TempDir(), MaxKeptRuns: cfg.CheckKeptRuns})
	if err != nil {
		t.Fatal(err)
	}
	o := Options{}.boxOptions(BoxServerOptions{Config: cfg.BoxConfig, Dir: t.TempDir()}, m, nil, nil, standardSets(t))
	// The docker maker is what the check set needs of a maker.
	if _, ok := any(m).(workspace.PlanRunner); !ok {
		t.Error("the docker maker is not a PlanRunner")
	}
	if _, ok := any(m).(workspace.TreeNamer); !ok {
		t.Error("the docker maker is not a TreeNamer")
	}
	if d := (Options{}).boxOptions(BoxServerOptions{Config: BoxConfig{Image: "i"}, Dir: t.TempDir()}, testMaker(t), nil, nil, standardSets(t)); d.KeptRuns != checkout.DefaultMaxKeptRuns {
		t.Errorf("the default kept runs are %d; want checkout's %d, read from the maker", d.KeptRuns, checkout.DefaultMaxKeptRuns)
	}
	if _, ok := any(m).(workspace.PinReader); !ok {
		t.Error("the docker maker is not a PinReader")
	}
	if len(o.Checks) != 1 || o.KeptRuns != 3 || o.ClipBytes != 512 {
		t.Errorf("box options: checks %v, kept %d, clip %d", o.Checks, o.KeptRuns, o.ClipBytes)
	}
}

// TestLoadBoxConfigReadsTheNetwork: each internet value with its hosts reads
// back; off, and no internet, names no hosts.
func TestLoadBoxConfigReadsTheNetwork(t *testing.T) {
	for _, tc := range []struct {
		name     string
		body     string
		internet string
		hosts    []string
	}{
		{"no network", `{"image": "i"}`, "", nil},
		{"off", `{"image": "i", "network": {"internet": "off"}}`, "off", nil},
		{"on", `{"image": "i", "network": {"internet": "on"}}`, "on", nil},
		{"allow", `{"image": "i", "network": {"internet": "allow", "allow": ["a.example", "*.b.example:443"]}}`, "allow", []string{"a.example", "*.b.example:443"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := loadBoxConfig(writeFile(t, t.TempDir(), "box.json", tc.body))
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Network.Internet != tc.internet || !slices.Equal(cfg.Network.Allow, tc.hosts) {
				t.Errorf("network %+v, want internet %q hosts %q", cfg.Network, tc.internet, tc.hosts)
			}
		})
	}
}

// TestLoadBoxConfigRefusesABadConfig: an unknown field, a missing image, data
// after the object, a negative limit, a file that is not JSON and a network
// that is not one the place can have are refused, each with its reason.
func TestLoadBoxConfigRefusesABadConfig(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		err  string // must be in the error
	}{
		{"an unknown field", `{"image": "i", "nope": 1}`, `unknown field "nope"`},
		{"a missing image", `{"runtime": "runc"}`, "names no image"},
		{"data after the object", `{"image": "i"} {}`, "data after the object"},
		{"a negative limit", `{"image": "i", "limits": {"cpus": -1}}`, "are negative"},
		{"not JSON", `{`, "not a box config"},
		{"an unknown network field", `{"image": "i", "network": {"mode": "allow"}}`, `unknown field "mode"`},
		{"an internet that is not one", `{"image": "i", "network": {"internet": "some"}}`, `network.internet "some": want off, on or allow`},
		{"allow with no hosts", `{"image": "i", "network": {"internet": "allow"}}`, "names no host"},
		{"hosts with no internet", `{"image": "i", "network": {"allow": ["a.example"]}}`, `need network.internet "allow"`},
		{"hosts with off", `{"image": "i", "network": {"internet": "off", "allow": ["a.example"]}}`, `need network.internet "allow"`},
		{"hosts with on", `{"image": "i", "network": {"internet": "on", "allow": ["a.example"]}}`, `need network.internet "allow"`},
		{"an empty host", `{"image": "i", "network": {"internet": "allow", "allow": ["a.example", ""]}}`, "empty host"},
		{"a check with a bad name", `{"image": "i", "checks": {"Test": {"plan": {"run": [{"argv": ["x"]}]}}}}`, "check name"},
		{"a check with no run command", `{"image": "i", "checks": {"t": {"plan": {}}}}`, `check "t"`},
		{"a check with an unknown field", `{"image": "i", "checks": {"t": {"plan": {"run": [{"argv": ["x"]}]}, "nope": 1}}}`, `unknown field "nope"`},
		{"a check refusing writes that restores nothing", `{"image": "i", "checks": {"t": {"plan": {"run": [{"argv": ["x"]}]}, "refuse_writes": true}}}`, "restores no path"},
		{"a restore pattern the maker refuses", `{"image": "i", "checks": {"t": {"plan": {"run": [{"argv": ["x"]}], "restore": ["a/*/b"]}}}}`, "wildcard"},
		{"a negative kept runs", `{"image": "i", "check_kept_runs": -1}`, "are negative"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeFile(t, t.TempDir(), "box.json", tc.body)
			_, err := loadBoxConfig(path)
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("error %v, want it to hold %q", err, tc.err)
			}
		})
	}
}

// TestBoxOptionsRequestAndAllow: the request is the location and the image,
// the config's limits and the allow flags are ORed with the command line's.
func TestBoxOptionsRequestAndAllow(t *testing.T) {
	m := testMaker(t)
	dir := t.TempDir()
	for _, tc := range []struct {
		name            string
		cfgRW, cfgPers  bool
		flagRW, flagPer bool
		wantRW, wantPer bool
	}{
		{"nothing allowed", false, false, false, false, false, false},
		{"rw from the flag", false, false, true, false, true, false},
		{"persistent from the config", false, true, false, false, false, true},
		{"both from the config, flags off", true, true, false, false, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := BoxConfig{Image: "example/img:1"}
			cfg.Limits.CPUs, cfg.Limits.MemoryBytes, cfg.Limits.PIDs = 2, 2048, 32
			cfg.Allow.RW, cfg.Allow.Persistent = tc.cfgRW, tc.cfgPers
			cfg.allow(tc.flagRW, tc.flagPer)
			opts := Options{}.boxOptions(BoxServerOptions{Config: cfg, Dir: dir}, m, nil, nil, standardSets(t))
			if !filepath.IsAbs(opts.Request.Location) || opts.Request.Location != dir {
				t.Errorf("location %q, want %q", opts.Request.Location, dir)
			}
			if opts.Request.Image != "example/img:1" {
				t.Errorf("image %q", opts.Request.Image)
			}
			if got := opts.Request.Limits; got != (workspace.MakeLimits{CPUs: 2, MemoryBytes: 2048, PIDs: 32}) {
				t.Errorf("limits %+v", got)
			}
			if opts.Allow.RW != tc.wantRW || opts.Allow.Persistent != tc.wantPer {
				t.Errorf("allow %+v, want rw %v persistent %v", opts.Allow, tc.wantRW, tc.wantPer)
			}
			if opts.Name != "workspace-mcp" || len(opts.Sets) != 1 {
				t.Errorf("name %q, %d sets", opts.Name, len(opts.Sets))
			}
		})
	}
}

// TestBoxOfferArgv: the place's offering is this binary's serve, in the place's
// own directory, with the observed members, and --max-read only when it is set.
func TestBoxOfferArgv(t *testing.T) {
	made := workspace.Made{Descriptor: workspace.Descriptor{Kind: workspace.KindContainer, Root: "/work/repo"}}
	for _, tc := range []struct {
		name    string
		maxRead int64
		want    []string
	}{
		{"no max-read", 0, []string{offeringPath, "serve", "--dir", "/work/repo", "--processes", "--observe"}},
		{"with max-read", 4096, []string{offeringPath, "serve", "--dir", "/work/repo", "--processes", "--observe", "--max-read", "4096"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := Options{}.boxOptions(BoxServerOptions{Config: BoxConfig{Image: "i"}, Dir: t.TempDir(), MaxRead: tc.maxRead}, testMaker(t), nil, nil, standardSets(t))
			if got := opts.Offer(made); !slices.Equal(got, tc.want) {
				t.Errorf("offer argv %q, want %q", got, tc.want)
			}
			if opts.MaxReadBytes != tc.maxRead {
				t.Errorf("max read %d, want %d", opts.MaxReadBytes, tc.maxRead)
			}
		})
	}
}

// TestBoxCommandArgumentsAndExitStatus: help exits 0; a bad flag, a stray
// argument, a negative limit and a missing or bad config exit 2, each with its
// reason on standard error.
func TestBoxCommandArgumentsAndExitStatus(t *testing.T) {
	dir := t.TempDir()
	bad := writeFile(t, dir, "bad.json", `{"image": "i", "nope": 1}`)
	good := writeFile(t, dir, "good.json", `{"image": "i"}`)
	badNet := writeFile(t, dir, "badnet.json", `{"image": "i", "network": {"internet": "some"}}`)
	badHost := writeFile(t, dir, "badhost.json", fmt.Sprintf(`{"image": "i", "state_dir": %q, "lock_dir": %q, "network": {"internet": "allow", "allow": ["http://a.com"]}}`, dir, dir))
	for _, tc := range []struct {
		name   string
		args   []string
		code   int
		stderr string // must be in the standard error, when not ""
	}{
		{"a location that is not there", []string{"--config", good, "--dir", filepath.Join(dir, "missing")}, 2, "the location "},
		{"a network that is refused", []string{"--config", badNet}, 2, `network.internet "some"`},
		{"a host the place cannot name", []string{"--config", badHost, "--dir", dir}, 2, `workspace-mcp box: agentworkspace: network host "http://a.com"`},
		{"help", []string{"--help"}, 0, "-config"},
		{"a bad flag", []string{"--nope"}, 2, "flag provided but not defined"},
		{"a stray argument", []string{"--config", bad, "extra"}, 2, `unexpected argument "extra"`},
		{"a negative max-read", []string{"--config", bad, "--max-read", "-1"}, 2, "is negative"},
		{"no config", []string{"--dir", dir}, 2, "--config is required"},
		{"a missing config file", []string{"--config", filepath.Join(dir, "missing.json")}, 2, "no such file"},
		{"a config with an unknown field", []string{"--config", bad}, 2, `unknown field "nope"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stderr bytes.Buffer
			code := Box(context.Background(), tc.args, Stdio{In: strings.NewReader(""), Out: io.Discard, Err: &stderr}, Options{})
			if code != tc.code {
				t.Errorf("exit %d, want %d (stderr %q)", code, tc.code, stderr.String())
			}
			if tc.stderr != "" && !strings.Contains(stderr.String(), tc.stderr) {
				t.Errorf("stderr %q, want it to hold %q", stderr.String(), tc.stderr)
			}
		})
	}
}

// TestBoxExportSkill: box export-skill DIR writes the skill to
// DIR/workspace-mcp-box/SKILL.md, whose front matter names it; a DIR that does
// not exist, a missing DIR argument and a file given as DIR exit 2.
func TestBoxExportSkill(t *testing.T) {
	dir := t.TempDir()
	var stderr bytes.Buffer
	if code := Box(context.Background(), []string{"export-skill", dir}, Stdio{In: strings.NewReader(""), Out: io.Discard, Err: &stderr}, Options{}); code != 0 {
		t.Fatalf("export-skill exit %d: %q", code, stderr.String())
	}
	path := filepath.Join(dir, "workspace-mcp-box", "SKILL.md")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(b), "---\nname: workspace-mcp-box\n") {
		t.Errorf("skill starts %q", string(b[:min(len(b), 60)]))
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o644 {
		t.Errorf("skill mode %v, want 0644", info.Mode().Perm())
	}
	if dinfo, err := os.Stat(filepath.Join(dir, "workspace-mcp-box")); err != nil || dinfo.Mode().Perm() != 0o755 {
		t.Errorf("skill directory %v, %v; want 0755", dinfo, err)
	}
	file := writeFile(t, dir, "not-a-dir", "x")
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"a missing DIR", []string{"export-skill", filepath.Join(dir, "missing")}},
		{"no DIR argument", []string{"export-skill"}},
		{"a file as DIR", []string{"export-skill", file}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stderr bytes.Buffer
			if code := Box(context.Background(), tc.args, Stdio{In: strings.NewReader(""), Out: io.Discard, Err: &stderr}, Options{}); code != 2 {
				t.Errorf("exit %d, want 2 (stderr %q)", code, stderr.String())
			}
		})
	}
}

// TestBoxPlan: the maker's options for each network. Off has no place proxy;
// allow and on go through the egress sidecar. The fetch proxy is always the
// sidecar, the ecosystems are the shipped ones, and the names are those the
// location is: go for a go.mod, none for an empty directory. A location that is
// not there is refused; a network that is not one, before the plan is made
// (TestNewBoxServerChecksItsConfig).
func TestBoxPlan(t *testing.T) {
	goDir := t.TempDir()
	writeFile(t, goDir, "go.mod", "module example.com/x\n\ngo 1.26\n")
	// A folder of a Rust project and two Go ones, none at its root.
	folder := t.TempDir()
	for _, f := range []string{"rs/Cargo.toml", "api/go.mod", "cli/go.mod"} {
		if err := os.Mkdir(filepath.Join(folder, filepath.Dir(f)), 0o755); err != nil {
			t.Fatal(err)
		}
		writeFile(t, folder, f, "")
	}
	// A Go project at the root with a Rust one below it.
	mixed := t.TempDir()
	writeFile(t, mixed, "go.mod", "module example.com/x\n\ngo 1.26\n")
	if err := os.Mkdir(filepath.Join(mixed, "rs"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, mixed, "rs/Cargo.toml", "")
	ended, end := context.WithCancel(context.Background())
	end()
	if _, _, _, err := (Options{}).boxPlan(ended, BoxServerOptions{Config: BoxConfig{Image: "i"}, Dir: folder}, "/bin/self"); !errors.Is(err, context.Canceled) {
		t.Errorf("boxPlan with an ended context: %v, want context.Canceled", err)
	}
	const self = "/usr/local/bin/workspace-mcp"
	for _, tc := range []struct {
		name         string
		internet     string
		hosts        []string
		dir          string // "go", "folder", "mixed", "empty" or "missing"
		wantErr      bool
		wantMode     string
		wantHosts    []string
		wantNetworks []string
		wantProxy    bool
		wantNames    []string
	}{
		{"off", "off", nil, "go", false, "none", nil, []string{"none"}, false, []string{"go"}},
		{"no internet is off", "", nil, "empty", false, "none", nil, []string{"none"}, false, nil},
		{"allow", "allow", []string{"a.example", "*.b.example:443"}, "go", false, "allow", []string{"a.example", "*.b.example:443"}, []string{"none", "allow"}, true, []string{"go"}},
		{"on", "on", nil, "empty", false, "allow", []string{"*"}, []string{"none", "allow"}, true, nil},
		{"a location that is not there", "off", nil, "missing", true, "", nil, nil, false, nil},
		{"projects below the location", "off", nil, "folder", false, "none", nil, []string{"none"}, false, []string{"cargo", "go"}},
		{"a project at the root and another ecosystem below it", "off", nil, "mixed", false, "none", nil, []string{"none"}, false, []string{"cargo", "go"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := BoxConfig{Image: "i"}
			cfg.Network.Internet, cfg.Network.Allow = tc.internet, tc.hosts
			dir := map[string]string{"go": goDir, "folder": folder, "mixed": mixed, "empty": t.TempDir(), "missing": filepath.Join(t.TempDir(), "missing")}[tc.dir]
			opts, nw, eco, err := Options{}.boxPlan(context.Background(), BoxServerOptions{Config: cfg, Dir: dir}, self)
			if tc.wantErr {
				if err == nil {
					t.Fatal("no error")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if nw == nil || nw.Mode != tc.wantMode || !slices.Equal(nw.Hosts, tc.wantHosts) {
				t.Errorf("network %+v, want mode %q hosts %q", nw, tc.wantMode, tc.wantHosts)
			}
			if !slices.Equal(opts.Networks, tc.wantNetworks) {
				t.Errorf("networks %q, want %q", opts.Networks, tc.wantNetworks)
			}
			if (opts.PlaceProxy != nil) != tc.wantProxy {
				t.Errorf("place proxy %+v, want set %v", opts.PlaceProxy, tc.wantProxy)
			}
			if tc.wantProxy && (opts.PlaceProxy.Binary != self || !slices.Equal(opts.PlaceProxy.Args, []string{"box", "egress"})) {
				t.Errorf("place proxy %+v, want this binary's box egress", opts.PlaceProxy)
			}
			if opts.FetchProxy == nil || opts.FetchProxy.Binary != self || !slices.Equal(opts.FetchProxy.Args, []string{"box", "egress"}) {
				t.Errorf("fetch proxy %+v, want this binary's box egress", opts.FetchProxy)
			}
			if opts.Offering != self {
				t.Errorf("offering %q, want %q", opts.Offering, self)
			}
			if len(opts.Ecosystems) == 0 {
				t.Errorf("no ecosystems: the shipped ones are the maker's")
			}
			var names []string
			for _, e := range eco {
				names = append(names, e.Name)
			}
			if !slices.Equal(names, tc.wantNames) {
				t.Errorf("ecosystem names %q, want %q", names, tc.wantNames)
			}
		})
	}
}

// TestBoxRequestNamesTheNetworkAndEcosystems: the box's request carries the
// place's network and the ecosystem names boxPlan gave.
func TestBoxRequestNamesTheNetworkAndEcosystems(t *testing.T) {
	nw := &workspace.PlaceNetwork{Mode: "allow", Hosts: []string{"a.example"}}
	opts := Options{}.boxOptions(BoxServerOptions{Config: BoxConfig{Image: "i"}, Dir: t.TempDir()}, testMaker(t), nw, []workspace.Ecosystem{{Name: "go"}}, standardSets(t))
	if opts.Request.Network != nw || !slices.Equal(opts.Request.Ecosystems, []string{"go"}) {
		t.Errorf("request network %+v ecosystems %q", opts.Request.Network, opts.Request.Ecosystems)
	}
}

// TestBoxServerSaysItsEcosystems: a box server says on its log at start the
// ecosystems its places get, each with its marker files, and nothing when there
// are none.
func TestBoxServerSaysItsEcosystems(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files []string
		want  string
	}{
		{"none", nil, ""},
		{"at the root and below", []string{"go.mod", "tools/x/Cargo.toml"}, "ecosystems: cargo (tools/x/Cargo.toml), go (go.mod)\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, root := t.TempDir(), t.TempDir()
			for _, f := range tc.files {
				if err := os.MkdirAll(filepath.Join(dir, filepath.Dir(f)), 0o755); err != nil {
					t.Fatal(err)
				}
				writeFile(t, dir, f, "")
			}
			cfg := writeFile(t, root, "box.json", fmt.Sprintf(`{"image": "i", "state_dir": %q, "lock_dir": %q}`,
				filepath.Join(root, "state"), filepath.Join(root, "lock")))
			var said bytes.Buffer
			say := func(line string) { fmt.Fprintln(&said, line) }
			bs, err := boxFrom(context.Background(), Options{Docker: &fakeDocker{}}, cfg, dir, "/bin/self", say, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer bs.Close()
			if got := said.String(); got != tc.want {
				t.Errorf("the log says %q, want %q", got, tc.want)
			}
		})
	}
}

// TestBoxRequestIsCheckedAtStart: the box's request, built as serveBox builds
// it, is checked once with the clone mode every make sets. A host the place
// cannot name, a port out of range, a duplicate host and more hosts than a place
// may name are refused, each naming its fault; a good allow config with limits
// over a Go project (its ecosystem name), an on network and no network pass.
func TestBoxRequestIsCheckedAtStart(t *testing.T) {
	goDir := t.TempDir()
	writeFile(t, goDir, "go.mod", "module example.com/x\n\ngo 1.26\n")
	many := make([]string, workspace.MaxPlaceHosts+1)
	for i := range many {
		many[i] = fmt.Sprintf("h%d.example", i)
	}
	allow := func(hosts ...string) BoxConfig {
		cfg := BoxConfig{Image: "i"}
		cfg.Network.Internet, cfg.Network.Allow = "allow", hosts
		return cfg
	}
	limited := allow("a.example", "*.b.example:443")
	limited.Limits.CPUs, limited.Limits.MemoryBytes, limited.Limits.PIDs = 1.5, 1<<30, 64
	on := BoxConfig{Image: "i"}
	on.Network.Internet = "on"
	for _, tc := range []struct {
		name      string
		cfg       BoxConfig
		goProject bool   // the location is goDir, with a go.mod; else an empty directory
		want      string // in the error; "" means the request passes
	}{
		{"a good allow config with limits over a Go project", limited, true, ""},
		{"an on network", on, false, ""},
		{"no network", BoxConfig{Image: "i"}, false, ""},
		{"a host with a scheme", allow("http://a.example"), false, `network host "http://a.example"`},
		{"a port of zero", allow("a.example:0"), false, `port "0" is not 1 to 65535`},
		{"a port over 65535", allow("*.example:99999"), false, `port "99999" is not 1 to 65535`},
		{"a host listed twice", allow("a.example", "a.example"), false, `network host "a.example" is listed twice`},
		{"more hosts than a place may name", allow(many...), false, "over the 256 a place may name"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if tc.goProject {
				dir = goDir
			}
			const self = "/usr/local/bin/workspace-mcp"
			_, nw, eco, err := Options{}.boxPlan(context.Background(), BoxServerOptions{Config: tc.cfg, Dir: dir}, self)
			if err != nil {
				t.Fatal(err)
			}
			opts := Options{}.boxOptions(BoxServerOptions{Config: tc.cfg, Dir: dir}, testMaker(t), nw, eco, standardSets(t))
			err = checkRequest(opts.Request)
			if tc.want == "" {
				if err != nil {
					t.Errorf("the request is refused: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %v, want it to hold %q", err, tc.want)
			}
		})
	}
}

// TestBoxEgressArgumentsAndExitStatus: box egress runs the egress proxy on its
// arguments. An argument the proxy refuses exits 1 with its reason, and nothing
// listens.
func TestBoxEgressArgumentsAndExitStatus(t *testing.T) {
	for _, tc := range []struct {
		name   string
		args   []string
		stderr string
	}{
		{"a bad flag", []string{"egress", "--nope"}, "flag provided but not defined"},
		{"no rules file", []string{"egress", "--listen", "127.0.0.1:0"}, "--rules is required"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stderr bytes.Buffer
			code := Box(context.Background(), tc.args, Stdio{In: strings.NewReader(""), Out: io.Discard, Err: &stderr}, Options{})
			if code != 1 {
				t.Errorf("exit %d, want 1 (stderr %q)", code, stderr.String())
			}
			if !strings.Contains(stderr.String(), "workspace-mcp box egress: ") || !strings.Contains(stderr.String(), tc.stderr) {
				t.Errorf("stderr %q, want the egress error holding %q", stderr.String(), tc.stderr)
			}
		})
	}
}

// TestServeObservedStatementIsRead: a server started with --observe and no made
// part serves a statement that connect reads back: the directory's declared
// ecosystem is in it, and it validates. This is the statement a box's place
// offering serves, which the box reads.
func TestServeObservedStatementIsRead(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "go.mod", "module example.com/x\n\ngo 1.26\n")
	s := startServer(t, "--dir", dir, "--observe")
	p, err := s.r.Place(s.ctx)
	if err != nil {
		t.Fatalf("reading the place statement: %v", err)
	}
	if p == nil {
		t.Fatal("no place statement: the server listed none for an observed Go module")
	}
	if err := p.Validate(); err != nil {
		t.Errorf("the observed statement does not validate: %v", err)
	}
	if len(p.Ecosystems) == 0 {
		t.Errorf("no ecosystem in the statement for a go.mod: %+v", p)
	}
}

// TestBoxConfigLanguageServers: the config's language servers are checked and
// resolved, reach the box's options, and are passed to the place's own program,
// which runs them in the place.
func TestBoxConfigLanguageServers(t *testing.T) {
	cfg, err := loadBoxConfig(writeFile(t, t.TempDir(), "box.json", `{"image":"i","language_servers":["rust","go","go"],"language_servers_max":2}`))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(cfg.LanguageServers, []string{"go", "rust"}) || cfg.LanguageServersMax != 2 {
		t.Errorf("language servers %v, max %d", cfg.LanguageServers, cfg.LanguageServersMax)
	}
	all, err := loadBoxConfig(writeFile(t, t.TempDir(), "box.json", `{"image":"i","language_servers":["all"]}`))
	if err != nil || len(all.LanguageServers) < 4 {
		t.Errorf("all: %v, %v", all.LanguageServers, err)
	}
	for _, body := range []string{
		`{"image":"i","language_servers":["cobol"]}`,
		`{"image":"i","language_servers":["go"],"language_servers_max":-1}`,
	} {
		if _, err := loadBoxConfig(writeFile(t, t.TempDir(), "box.json", body)); err == nil {
			t.Errorf("%s was accepted", body)
		}
	}
	o := Options{}.boxOptions(BoxServerOptions{Config: cfg.BoxConfig, Dir: t.TempDir()}, testMaker(t), nil, nil, standardSets(t))
	if !slices.Equal(o.Language.Servers, []string{"go", "rust"}) || o.Language.Max != 2 {
		t.Errorf("box language options %+v", o.Language)
	}
	// The flags and the set are the box's to add from Language (box.NewServer); the
	// command's argv is the program's own words.
	argv := o.Offer(workspace.Made{Descriptor: workspace.Descriptor{Root: "/work/repo"}})
	line := strings.Join(argv, " ")
	if !strings.Contains(line, "serve --dir /work/repo") || strings.Contains(line, "--language-servers") {
		t.Errorf("the place's program is run as %q", line)
	}
	// With none configured the place's program is not told of language servers.
	plain := Options{}.boxOptions(BoxServerOptions{Config: BoxConfig{Image: "i"}, Dir: t.TempDir()}, testMaker(t), nil, nil, standardSets(t))
	if l := strings.Join(plain.Offer(workspace.Made{Descriptor: workspace.Descriptor{Root: "/work/repo"}}), " "); strings.Contains(l, "language") || len(plain.Language.Servers) != 0 {
		t.Errorf("without language servers: %q, %+v", l, plain.Language)
	}
}

func TestBoxConfigPeersMax(t *testing.T) {
	cfg, err := loadBoxConfig(writeFile(t, t.TempDir(), "box.json", `{"image":"i","peers_max":3}`))
	if err != nil || cfg.PeersMax != 3 {
		t.Fatalf("%+v, %v", cfg, err)
	}
	if o := (Options{}).boxOptions(BoxServerOptions{Config: cfg.BoxConfig, Dir: t.TempDir()}, testMaker(t), nil, nil, standardSets(t)); o.MaxDerived != 3 {
		t.Errorf("the box's most derived places: %d", o.MaxDerived)
	}
	if _, err := loadBoxConfig(writeFile(t, t.TempDir(), "box.json", `{"image":"i","peers_max":-1}`)); err == nil {
		t.Error("a negative peers_max was accepted")
	}
	// The docker maker keeps derived places.
	var m any = testMaker(t)
	if _, ok := m.(workspace.PeerPlaces); !ok {
		t.Error("the docker maker is not a PeerPlaces")
	}
	if _, ok := m.(workspace.Deriver); !ok {
		t.Error("the docker maker is not a Deriver")
	}
	if _, ok := m.(workspace.Bringer); !ok {
		t.Error("the docker maker is not a Bringer")
	}
}

func TestBoxConfigEcosystemChecks(t *testing.T) {
	for body, want := range map[string][]string{
		`{"image":"i"}`:                                  {"all"},
		`{"image":"i","ecosystem_checks":"all"}`:         {"all"},
		`{"image":"i","ecosystem_checks":"off"}`:         nil,
		`{"image":"i","ecosystem_checks":[]}`:            nil,
		`{"image":"i","ecosystem_checks":["go","rust"]}`: {"go", "rust"},
		`{"image":"i","ecosystem_checks":"go"}`:          {"go"},
	} {
		cfg, err := loadBoxConfig(writeFile(t, t.TempDir(), "box.json", body))
		if err != nil {
			t.Errorf("%s: %v", body, err)
			continue
		}
		o := Options{}.boxOptions(BoxServerOptions{Config: cfg.BoxConfig, Dir: t.TempDir()}, testMaker(t), nil, nil, standardSets(t))
		if !slices.Equal(o.EcosystemChecks.Enabled, want) {
			t.Errorf("%s: enabled %v; want %v", body, o.EcosystemChecks.Enabled, want)
		}
	}
	for _, body := range []string{`{"image":"i","ecosystem_checks":["cobol"]}`, `{"image":"i","ecosystem_checks":["go","off"]}`, `{"image":"i","ecosystem_checks":7}`} {
		if _, err := loadBoxConfig(writeFile(t, t.TempDir(), "box.json", body)); err == nil {
			t.Errorf("%s was accepted", body)
		}
	}
}

// place_argument and place_idle_seconds are gone: still accepted, whatever their value, and
// doing nothing; a member that never existed is still refused.
func TestBoxConfigGoneMembersAreAcceptedAndUnknownOnesAreNot(t *testing.T) {
	for _, tc := range []struct {
		body string
		ok   bool
		gone bool
	}{
		{`{"image":"i"}`, true, false},
		{`{"image":"i","place_argument":true}`, true, true},
		{`{"image":"i","place_argument":"yes"}`, true, true},
		{`{"image":"i","place_idle_seconds":0}`, true, true},
		{`{"image":"i","place_idle_seconds":90,"place_argument":false}`, true, true},
		{`{"image":"i","place_argumentt":true}`, false, false},
		{`{"image":"i","embedded_idle":5}`, false, false},
	} {
		cfg, err := loadBoxConfig(writeFile(t, t.TempDir(), "box.json", tc.body))
		if (err == nil) != tc.ok {
			t.Errorf("%s: %v", tc.body, err)
			continue
		}
		if tc.ok && cfg.namesGoneMember() != tc.gone {
			t.Errorf("%s: names a gone member = %v", tc.body, cfg.namesGoneMember())
		}
	}
}
