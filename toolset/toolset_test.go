package toolset

import (
	"slices"
	"strings"
	"testing"

	"github.com/ChristopherDavenport/agenttool"
	workspace "github.com/ChristopherDavenport/agentworkspace"

	"github.com/ChristopherDavenport/workspace-mcp/tools"
)

// local opens dir as a workspace for the test, with the environment the
// tools' own tests use, and closes it at the test's end.
func local(t *testing.T, dir string) workspace.Workspace {
	t.Helper()
	ws, err := workspace.NewLocal(dir, tools.DefaultEnv(nil))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ws.Close() })
	return ws
}

// build makes the standard set for e, failing the test on an error.
func build(t *testing.T, e Env) Set {
	t.Helper()
	set, err := Standard()(e)
	if err != nil {
		t.Fatal(err)
	}
	return set
}

// find is the tool of set named name, or nil.
func find(set Set, name string) agenttool.Tool {
	for _, tl := range set.Tools {
		if tl.Name() == name {
			return tl
		}
	}
	return nil
}

// TestStandardNamesInOrder checks the standard set holds the eight tools
// in the order the system prompt lists them.
func TestStandardNamesInOrder(t *testing.T) {
	set := build(t, Env{Workspace: local(t, t.TempDir())})
	var got []string
	for _, tl := range set.Tools {
		got = append(got, tl.Name())
	}
	want := []string{"read", "write", "edit", "glob", "grep", "ls", "bash", "background"}
	if !slices.Equal(got, want) {
		t.Errorf("names = %v, want %v", got, want)
	}
}

// TestStandardReadOnly checks the read-only list is the five names a
// sub-agent is given, each the name of a tool in the set, and that the
// returned slice is the caller's to change.
func TestStandardReadOnly(t *testing.T) {
	set := build(t, Env{Workspace: local(t, t.TempDir())})
	if want := []string{"read", "glob", "grep", "ls", "bash"}; !slices.Equal(set.ReadOnly, want) {
		t.Errorf("ReadOnly = %v, want %v", set.ReadOnly, want)
	}
	for _, name := range set.ReadOnly {
		if find(set, name) == nil {
			t.Errorf("ReadOnly names %q, which the set does not hold", name)
		}
	}
	set.ReadOnly[0] = "changed"
	if again := build(t, Env{Workspace: local(t, t.TempDir())}); again.ReadOnly[0] != "read" {
		t.Errorf("a changed ReadOnly altered a later set: %v", again.ReadOnly)
	}
}

// TestStandardIdentity checks the set names itself with the constants.
func TestStandardIdentity(t *testing.T) {
	set := build(t, Env{Workspace: local(t, t.TempDir())})
	if set.ID != "workspace-mcp/standard" || set.Version != "1" {
		t.Errorf("identity = %q %q, want workspace-mcp/standard 1", set.ID, set.Version)
	}
	if set.ID != StandardID || set.Version != StandardVersion {
		t.Errorf("identity %q %q differs from the constants %q %q", set.ID, set.Version, StandardID, StandardVersion)
	}
}

// TestStandardBackgroundDescription checks the background tool's
// description for each way the tools are reached: the same description
// tools.Process builds with the options the Env selects, and the phrase
// that says what the model has there.
func TestStandardBackgroundDescription(t *testing.T) {
	ws := local(t, t.TempDir())
	f := tools.NewFiles(ws)
	for _, c := range []struct {
		name string
		env  Env
		opts []tools.ProcessOption
		want []string
		not  []string
	}{
		{name: "local", env: Env{Workspace: ws}, want: []string{"Look at its output early with task_output"}},
		{name: "served", env: Env{Workspace: ws, Served: true}, opts: []tools.ProcessOption{tools.WithoutTaskOutput()},
			want: []string{"shows only its status"}, not: []string{"Look at its output early"}},
		{name: "no tasks", env: Env{Workspace: ws, NoTasks: true}, opts: []tools.ProcessOption{tools.WithoutTasks()},
			want: []string{"with no task", "nothing here lists it"}, not: []string{"task_output", "becomes a task"}},
		{name: "served and no tasks", env: Env{Workspace: ws, Served: true, NoTasks: true}, opts: []tools.ProcessOption{tools.WithoutTasks()},
			want: []string{"with no task"}, not: []string{"shows only its status"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			set := build(t, c.env)
			bg := find(set, "background")
			if bg == nil {
				t.Fatal("the set holds no background tool")
			}
			want := tools.Process(f, 0, c.opts...).Description()
			if got := bg.Description(); got != want {
				t.Errorf("description differs from tools.Process with the same options:\ngot  %s\nwant %s", got, want)
			}
			for _, w := range c.want {
				if !strings.Contains(bg.Description(), w) {
					t.Errorf("description lacks %q: %s", w, bg.Description())
				}
			}
			for _, n := range c.not {
				if strings.Contains(bg.Description(), n) {
					t.Errorf("description says %q: %s", n, bg.Description())
				}
			}
		})
	}
}

// TestStandardFilesAreTheWorkspaces checks a set built from a Workspace
// alone builds its Files from it, and that a set built from Files of
// another workspace uses those, with no Workspace given at all.
func TestStandardFilesAreTheWorkspaces(t *testing.T) {
	ws := local(t, t.TempDir())
	for _, c := range []struct {
		name string
		env  Env
		ok   bool
	}{
		{name: "workspace", env: Env{Workspace: ws}, ok: true},
		{name: "files", env: Env{Files: tools.NewFiles(ws)}, ok: true},
		{name: "neither", env: Env{}, ok: false},
	} {
		t.Run(c.name, func(t *testing.T) {
			set, err := Standard()(c.env)
			if (err == nil) != c.ok {
				t.Fatalf("err = %v, want an error: %v", err, !c.ok)
			}
			if c.ok && len(set.Tools) != 8 {
				t.Errorf("the set holds %d tools, want 8", len(set.Tools))
			}
		})
	}
}

// TestStandardAppendsProcessOptions checks the harness's Env.Process reaches
// the background tool, after the options Standard sets for Served and
// NoTasks: a description is the one tools.Process makes with the options in
// that order, so a harness's option that changes the description shows.
func TestStandardAppendsProcessOptions(t *testing.T) {
	ws := local(t, t.TempDir())
	f := tools.NewFiles(ws)
	for _, c := range []struct {
		name string
		env  Env
		opts []tools.ProcessOption
	}{
		{name: "harness option alone", env: Env{Workspace: ws, Process: []tools.ProcessOption{tools.WithoutTasks()}},
			opts: []tools.ProcessOption{tools.WithoutTasks()}},
		{name: "after Served", env: Env{Workspace: ws, Served: true, Process: []tools.ProcessOption{tools.WithoutTasks()}},
			opts: []tools.ProcessOption{tools.WithoutTaskOutput(), tools.WithoutTasks()}},
		{name: "harness option that changes nothing", env: Env{Workspace: ws, Process: []tools.ProcessOption{tools.WithExitNotice(func(tools.ExitNotice) {})}},
			opts: nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			bg := find(build(t, c.env), "background")
			if bg == nil {
				t.Fatal("the set holds no background tool")
			}
			want := tools.Process(f, 0, c.opts...).Description()
			if got := bg.Description(); got != want {
				t.Errorf("description differs from tools.Process with the same options:\ngot  %s\nwant %s", got, want)
			}
		})
	}
}

// TestStandardMatchesBuiltinsWith checks the standard set's tools are the
// ones tools.BuiltinsWith makes with the same arguments, name by name and
// description by description, under the Env's read limit.
func TestStandardMatchesBuiltinsWith(t *testing.T) {
	ws := local(t, t.TempDir())
	f := tools.NewFiles(ws)
	env := Env{Workspace: ws, MaxReadBytes: 4096}
	set := build(t, env)
	want := tools.BuiltinsWith(f, 4096, nil)
	if len(set.Tools) != len(want) {
		t.Fatalf("the set holds %d tools, BuiltinsWith %d", len(set.Tools), len(want))
	}
	for i := range want {
		if set.Tools[i].Name() != want[i].Name() || set.Tools[i].Description() != want[i].Description() {
			t.Errorf("tool %d is %q, BuiltinsWith makes %q", i, set.Tools[i].Name(), want[i].Name())
		}
	}
}
