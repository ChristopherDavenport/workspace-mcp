package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	workspace "github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/checkout"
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

// TestLoadBoxConfigReadsEveryField: a config with each field set reads back
// with each of them.
func TestLoadBoxConfigReadsEveryField(t *testing.T) {
	path := writeFile(t, t.TempDir(), "box.json", `{
		"image": "example/img:1",
		"runtime": "runc",
		"limits": {"cpus": 1.5, "memory_bytes": 1024, "pids": 64},
		"state_dir": "/var/lib/state",
		"lock_dir": "/var/lib/locks",
		"allow": {"rw": true, "persistent": true}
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
	if !cfg.Allow.RW || !cfg.Allow.Persistent {
		t.Errorf("allow %+v", cfg.Allow)
	}
}

// TestLoadBoxConfigRefusesABadConfig: an unknown field, a missing image, data
// after the object, a negative limit and a file that is not JSON are refused,
// each with its reason.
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
			cfg := boxConfig{Image: "example/img:1"}
			cfg.Limits.CPUs, cfg.Limits.MemoryBytes, cfg.Limits.PIDs = 2, 2048, 32
			cfg.Allow.RW, cfg.Allow.Persistent = tc.cfgRW, tc.cfgPers
			opts, err := boxOptions(cfg, boxFlags{dir: dir, allowRW: tc.flagRW, allowPersistent: tc.flagPer}, m)
			if err != nil {
				t.Fatal(err)
			}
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
			opts, err := boxOptions(boxConfig{Image: "i"}, boxFlags{dir: t.TempDir(), maxRead: tc.maxRead}, testMaker(t))
			if err != nil {
				t.Fatal(err)
			}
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
	for _, tc := range []struct {
		name   string
		args   []string
		code   int
		stderr string // must be in the standard error, when not ""
	}{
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
			code := serveBox(context.Background(), tc.args, strings.NewReader(""), io.Discard, &stderr)
			if code != tc.code {
				t.Errorf("exit %d, want %d (stderr %q)", code, tc.code, stderr.String())
			}
			if tc.stderr != "" && !strings.Contains(stderr.String(), tc.stderr) {
				t.Errorf("stderr %q, want it to hold %q", stderr.String(), tc.stderr)
			}
		})
	}
}

// TestBoxCommandIsNamedBox: the bundle's command that serves a box is named box.
func TestBoxCommandIsNamedBox(t *testing.T) {
	if got := boxCommand().Name; got != "box" {
		t.Errorf("command named %q, want box", got)
	}
}

// TestBoxExportSkill: box export-skill DIR writes the skill to
// DIR/workspace-mcp-box/SKILL.md, whose front matter names it; a DIR that does
// not exist, a missing DIR argument and a file given as DIR exit 2.
func TestBoxExportSkill(t *testing.T) {
	dir := t.TempDir()
	var stderr bytes.Buffer
	if code := serveBox(context.Background(), []string{"export-skill", dir}, strings.NewReader(""), io.Discard, &stderr); code != 0 {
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
			if code := serveBox(context.Background(), tc.args, strings.NewReader(""), io.Discard, &stderr); code != 2 {
				t.Errorf("exit %d, want 2 (stderr %q)", code, stderr.String())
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
