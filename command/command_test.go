package command

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	workspace "github.com/ChristopherDavenport/agentworkspace"

	"github.com/ChristopherDavenport/workspace-mcp/tools"
	"github.com/ChristopherDavenport/workspace-mcp/toolset"
)

// TestMainCommandsAndExitStatus: Main runs serve, box, version and help, and
// anything else is a usage error, each naming the program as Options does.
func TestMainCommandsAndExitStatus(t *testing.T) {
	o := Options{Name: "dax workspace-mcp", Version: "v9"}
	for _, tc := range []struct {
		name   string
		args   []string
		code   int
		stdout string // must be in the standard output
		stderr string // must be in the standard error
	}{
		{"no command", nil, 2, "", "Usage: dax workspace-mcp <command>"},
		{"help", []string{"help"}, 0, "Usage: dax workspace-mcp <command>", ""},
		{"version", []string{"version"}, 0, "dax workspace-mcp v9\n", ""},
		{"version with an argument", []string{"version", "x"}, 2, "", `dax workspace-mcp version: unexpected argument "x"`},
		{"an unknown command", []string{"nope"}, 2, "", `dax workspace-mcp: unknown command "nope"`},
		{"serve's usage error", []string{"serve", "extra"}, 2, "", `dax workspace-mcp serve: unexpected argument "extra"`},
		{"serve's failure", []string{"serve", "--dir", filepath.Join(t.TempDir(), "missing")}, 1, "", "dax workspace-mcp: "},
		{"box's usage error", []string{"box"}, 2, "", "dax workspace-mcp box: --config is required"},
		{"box egress's failure", []string{"box", "egress", "--listen", "127.0.0.1:0"}, 1, "", "dax workspace-mcp box egress: "},
		{"export-skill's usage error", []string{"box", "export-skill"}, 2, "", "dax workspace-mcp box export-skill: want one directory"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := Main(context.Background(), tc.args, Stdio{In: strings.NewReader(""), Out: &stdout, Err: &stderr}, o)
			if code != tc.code {
				t.Errorf("exit %d, want %d (stderr %q)", code, tc.code, stderr.String())
			}
			if !strings.Contains(stdout.String(), tc.stdout) || !strings.Contains(stderr.String(), tc.stderr) {
				t.Errorf("stdout %q, stderr %q; want them to hold %q and %q", stdout.String(), stderr.String(), tc.stdout, tc.stderr)
			}
		})
	}
}

// TestOptionsSetsAreServed: a program's own sets are served in place of the
// standard set, over the served directory and its Files, and the server says
// the program's version.
func TestOptionsSetsAreServed(t *testing.T) {
	dir := t.TempDir()
	var root string
	o := Options{Version: "v9", Sets: func(ws workspace.Workspace, files *tools.Files) ([]toolset.Builder, error) {
		root = ws.Root()
		if files == nil || files.Workspace() != ws {
			return nil, errors.New("the Files are not over the served workspace")
		}
		return []toolset.Builder{func(env toolset.Env) (toolset.Set, error) {
			return toolset.Set{ID: "test/read", Version: "1", Tools: tools.ReadOnly(files, env.MaxReadBytes), ReadOnly: []string{"read"}}, nil
		}}, nil
	}}
	s := startServerWith(t, o, "--dir", dir)
	if sets := s.r.Sets(); len(sets) != 1 || sets[0].ID != "test/read" {
		t.Errorf("sets %v, want test/read", sets)
	}
	if root != dir {
		t.Errorf("sets built over %q, want %q", root, dir)
	}
	if name, v := s.r.Server(); name != "workspace-mcp" || v != "v9" {
		t.Errorf("server %q %q, want workspace-mcp v9", name, v)
	}
}

// TestSelfReachesMainInTheBoxesCommandLines: the words that reach Main come
// first in the command lines a box runs this binary with, the place's offering
// and the egress sidecar's.
func TestSelfReachesMainInTheBoxesCommandLines(t *testing.T) {
	o := Options{Self: []string{"workspace-mcp"}}
	cfg := BoxConfig{Image: "i"}
	cfg.Network.Internet = "on"
	plan, nw, eco, err := o.boxPlan(context.Background(), BoxServerOptions{Config: cfg, Dir: t.TempDir()}, "/usr/local/bin/dax")
	if err != nil {
		t.Fatal(err)
	}
	egress := []string{"workspace-mcp", "box", "egress"}
	if plan.PlaceProxy == nil || !slices.Equal(plan.PlaceProxy.Args, egress) {
		t.Errorf("place proxy %+v, want args %q", plan.PlaceProxy, egress)
	}
	if plan.FetchProxy == nil || !slices.Equal(plan.FetchProxy.Args, egress) {
		t.Errorf("fetch proxy %+v, want args %q", plan.FetchProxy, egress)
	}
	opts := o.boxOptions(BoxServerOptions{Config: cfg, Dir: t.TempDir()}, testMaker(t), nw, eco, standardSets(t))
	want := []string{offeringPath, "workspace-mcp", "serve", "--dir", "/work", "--processes", "--observe"}
	if got := opts.Offer(workspace.Made{Descriptor: workspace.Descriptor{Root: "/work"}}); !slices.Equal(got, want) {
		t.Errorf("offer argv %q, want %q", got, want)
	}
}

// TestBoxExportSkillNamesTheProgram: the skill's client configuration runs the
// program's box, its name's first word the command and the rest its arguments,
// and its text names the box as that program's.
func TestBoxExportSkillNamesTheProgram(t *testing.T) {
	for _, tc := range []struct {
		name    string
		program string
		command string
		args    []string
	}{
		{"workspace-mcp", "", "workspace-mcp", []string{"box"}},
		{"under a subcommand", "dax workspace-mcp", "dax", []string{"workspace-mcp", "box"}},
		{"under another name", "wsm", "wsm", []string{"box"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			var stderr bytes.Buffer
			std := Stdio{In: strings.NewReader(""), Out: &bytes.Buffer{}, Err: &stderr}
			if code := Box(context.Background(), []string{"export-skill", dir}, std, Options{Name: tc.program}); code != 0 {
				t.Fatalf("exit %d: %q", code, stderr.String())
			}
			b, err := os.ReadFile(filepath.Join(dir, "workspace-mcp-box", "SKILL.md"))
			if err != nil {
				t.Fatal(err)
			}
			_, line, ok := strings.Cut(string(b), "```json\n{\"command\"")
			if !ok {
				t.Fatal("the skill has no client configuration")
			}
			line, _, _ = strings.Cut(line, "\n")
			var got struct {
				Command string
				Args    []string
			}
			if err := json.Unmarshal([]byte("{\"command\""+line), &got); err != nil {
				t.Fatalf("the client configuration is not JSON: %v", err)
			}
			want := append(slices.Clone(tc.args), "--config", "/path/box.json", "--dir", "/path/to/project")
			if got.Command != tc.command || !slices.Equal(got.Args, want) {
				t.Errorf("command %q args %q, want %q %q", got.Command, got.Args, tc.command, want)
			}
			said := tc.command + " " + strings.Join(tc.args, " ")
			for _, want := range []string{"through the " + said + " MCP server", "\n# " + said + "\n", "`" + said + "` server"} {
				if !strings.Contains(string(b), want) {
					t.Errorf("the skill does not say %q", want)
				}
			}
			if strings.Contains(strings.ReplaceAll(string(b), said, ""), "workspace-mcp box") {
				t.Errorf("the skill still says workspace-mcp box under the name %q", tc.program)
			}
			if !strings.HasPrefix(string(b), "---\nname: workspace-mcp-box\n") {
				t.Errorf("the skill's own name changed: it starts %q", string(b[:min(len(b), 60)]))
			}
		})
	}
}

// TestBoxAsksTheProgramForItsSets: box asks a program's Sets over its --dir,
// for what the places' offering serves, and serves until the client's input
// ends, making no place and running no docker.
func TestBoxAsksTheProgramForItsSets(t *testing.T) {
	dir, state := t.TempDir(), t.TempDir()
	config := writeFile(t, state, "box.json", fmt.Sprintf(`{"image": "i", "state_dir": %q, "lock_dir": %q}`, state, state))
	for _, tc := range []struct {
		name   string
		err    error // Sets' error
		code   int
		stderr string
	}{
		{"its sets", nil, 0, ""},
		{"a failure", errors.New("no sets today"), 1, "dax workspace-mcp box: no sets today"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var root string
			o := Options{Name: "dax workspace-mcp", Sets: func(ws workspace.Workspace, files *tools.Files) ([]toolset.Builder, error) {
				root = ws.Root()
				return []toolset.Builder{toolset.Standard()}, tc.err
			}}
			var stderr bytes.Buffer
			code := Box(context.Background(), []string{"--config", config, "--dir", dir}, Stdio{In: strings.NewReader(""), Out: &bytes.Buffer{}, Err: &stderr}, o)
			if code != tc.code {
				t.Errorf("exit %d, want %d (stderr %q)", code, tc.code, stderr.String())
			}
			if !strings.Contains(stderr.String(), tc.stderr) {
				t.Errorf("stderr %q, want it to hold %q", stderr.String(), tc.stderr)
			}
			if root != dir {
				t.Errorf("Sets asked over %q, want %q", root, dir)
			}
		})
	}
}
