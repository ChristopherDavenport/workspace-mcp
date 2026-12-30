package check_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	workspace "github.com/ChristopherDavenport/agentworkspace"

	"github.com/ChristopherDavenport/workspace-mcp/check"
	"github.com/ChristopherDavenport/workspace-mcp/tools"
)

// A folder of links to clones elsewhere, beside a go.work: each clone's checks
// are found under its link's name, run with the go.work above the link in
// force, and are named by the clone's repository.
func TestChecksBehindFollowedLinks(t *testing.T) {
	base := files(t, map[string]string{
		"clones/a/go.mod": "module example.com/a\n\ngo 1.21\n", "clones/a/a.go": "package a\n\nfunc A() int { return 1 }\n",
		"clones/b/go.mod":      "module example.com/b\n\ngo 1.21\n\nrequire example.com/a v0.0.0\n",
		"clones/b/b_test.go":   "package b\n\nimport (\n\t\"testing\"\n\n\t\"example.com/a\"\n)\n\nfunc TestB(t *testing.T) {\n\tif a.A() != 1 {\n\t\tt.Fatal(\"a.A is not 1\")\n\t}\n}\n",
		"clones/mono/x/go.mod": gomod, "clones/mono/x/x.go": "package x\n", "clones/other/go.mod": gomod,
		"work/go.work": "go 1.21\n\nuse (\n\t./a\n\t./b\n)\n",
	}, "clones/a", "clones/b", "clones/mono", "clones/other")
	link(t, base, map[string]string{"a": "a", "b": "b", "x": "mono/x"})
	dir := filepath.Join(base, "work")
	t.Setenv("GOFLAGS", "")
	t.Setenv("GOWORK", "")
	ws := following(t, base)
	derived, _, err := check.DiscoverEcosystem(context.Background(), ws.FS(), check.EcosystemOptions{Enabled: []string{"go"}})
	if err != nil {
		t.Fatal(err)
	}
	k := newKitOver(t, ws, dir, nil, check.InPlaceOptions{Derived: derived, Find: []string{"go"}})
	if st := k.status(); entries(st) != "go-test-a go-test-b go-test-x go-vet-a go-vet-b go-vet-x" {
		t.Fatalf("checks: %s", entries(st))
	}
	rep := k.report("go-test-b")
	if rep.State != check.StatePassed || treePaths(rep) != "b" {
		t.Fatalf("state %s (%s), trees %q, notes %q", rep.State, rep.Why, treePaths(rep), rep.Notes)
	}
	if st := k.statusOf("b"); strings.Join(st.Done, " ") != "go-test-b" {
		t.Errorf("done %v", st.Done)
	}
	(&kit{t: t, dir: base}).write("clones/a/a.go", "package a\n\nfunc A() int { return 2 }\n")
	if rep := k.report("go-test-b"); rep.State != check.StateFailed {
		t.Errorf("after an edit of a: %s (%s)", rep.State, rep.Why)
	}
	// A clone's top that the link does not reach has no name here, as one
	// above the served directory has none.
	if rep := k.report("go-vet-x"); len(rep.Trees) != 0 {
		t.Errorf("x is in %q", treePaths(rep))
	}

	// A check is found behind a link that is made later.
	link(t, base, map[string]string{"late": "other"})
	if st := k.statusOf("late"); entries(st) != "go-test-late go-vet-late" {
		t.Errorf("late: %q, note %q", entries(st), st.Note)
	}
}

// What a runner says of a file by its real path is named by the link.
func TestANodeCheckBehindAFollowedLink(t *testing.T) {
	if _, err := exec.LookPath("npm"); err != nil {
		t.Skip("npm is not on PATH")
	}
	base := files(t, map[string]string{
		"clones/w/package.json":      `{"name":"w","version":"1.0.0","scripts":{"test":"node --test"}}`,
		"clones/w/package-lock.json": `{"name":"w","version":"1.0.0","lockfileVersion":3,"requires":true,"packages":{"":{"name":"w","version":"1.0.0"}}}`,
		"clones/w/x.test.js":         "const test = require(\"node:test\");\ntest(\"good\", () => {});\ntest(\"bad\", () => { throw new Error(\"no\"); });\n",
		"work/f":                     "",
	}, "clones/w")
	link(t, base, map[string]string{"web": "w"})
	ws := following(t, base)
	derived, rep, err := check.DiscoverEcosystem(context.Background(), ws.FS(), check.EcosystemOptions{Enabled: []string{"typescript"}})
	if err != nil {
		t.Fatal(err)
	}
	k := newKitOver(t, ws, filepath.Join(base, "work"), nil, check.InPlaceOptions{Derived: derived})
	if st := k.status(); !slices.Contains(strings.Fields(entries(st)), "typescript-test-web") {
		t.Fatalf("checks: %s, %+v", entries(st), rep)
	}
	r := k.report("typescript-test-web")
	if r.State != check.StateFailed || r.Tests == nil || len(r.Tests.Missing) != 0 || r.Tests.Passed != 1 || len(r.Tests.Failures) != 1 || r.Tests.Failures[0].Package != "web/x.test.js" {
		t.Errorf("state %s (%s), tests %+v, notes %q", r.State, r.Why, r.Tests, r.Notes)
	}
}

// A program that lies where a link leads is one the session can write.
func TestAProgramBehindAFollowedLinkIsNotRun(t *testing.T) {
	base := files(t, map[string]string{"clones/a/go.mod": gomod, "clones/a/bin/go": "#!/bin/sh\n", "work/f": ""}, "clones/a")
	if err := os.Chmod(filepath.Join(base, "clones/a/bin/go"), 0o755); err != nil {
		t.Fatal(err)
	}
	link(t, base, map[string]string{"a": "a"})
	t.Setenv("PATH", filepath.Join(base, "clones/a/bin")+string(os.PathListSeparator)+os.Getenv("PATH"))
	ws := following(t, base)
	derived, _, err := check.DiscoverEcosystem(context.Background(), ws.FS(), check.EcosystemOptions{Enabled: []string{"go"}})
	if err != nil || len(derived) == 0 {
		t.Fatalf("derived %d, %v", len(derived), err)
	}
	k := newKitOver(t, ws, filepath.Join(base, "work"), nil, check.InPlaceOptions{Derived: derived, Find: []string{"go"}})
	if st := k.status(); len(st.Checks) != 0 {
		t.Errorf("checks: %s", entries(st))
	}
	if st := k.statusOf("a"); len(st.Checks) != 0 || !strings.Contains(st.Note, "in a directory the served one links to, which the session can write") {
		t.Errorf("found: %q, note %q", entries(st), st.Note)
	}
}

// link makes links in base/work, each to a directory under base/clones.
func link(t *testing.T, base string, links map[string]string) {
	t.Helper()
	for name, to := range links {
		if err := os.Symlink(filepath.Join(base, "clones", to), filepath.Join(base, "work", name)); err != nil {
			t.Fatal(err)
		}
	}
}

// following is a workspace at base/work that follows links into base/clones.
func following(t *testing.T, base string) workspace.Workspace {
	t.Helper()
	ws, err := workspace.NewLocal(filepath.Join(base, "work"), tools.DefaultEnv(nil), workspace.WithFollowLinks(filepath.Join(base, "clones")))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ws.Close() })
	return ws
}
