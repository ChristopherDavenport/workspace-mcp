package check

import (
	"strings"
	"testing"

	"github.com/ChristopherDavenport/agentecosystem/project"
	workspace "github.com/ChristopherDavenport/agentworkspace"
)

func TestAProjectCheckWithNoRestoreIsNotDefinitiveAndSaysWhy(t *testing.T) {
	f := project.File{Path: "web/workspace.md", Hash: "ab"}
	n := project.Named{Name: "lint-web", File: f, Dir: "web", Check: project.Check{Name: "lint", Run: [][]string{{"true"}}, Services: []string{"db"}}}
	ck := FromProject(n, nil)
	if ck.NotDefinitive != NotRestoredReason || ck.Project != "web/workspace.md" || !strings.Contains(ck.Origin, "from web/workspace.md") {
		t.Errorf("%+v", ck)
	}
	if len(ck.Plan.Services) != 0 || len(ck.Services) != 1 {
		t.Errorf("services belong beside the plan: %+v", ck)
	}
	if err := CheckChecks(map[string]Check{"lint-web": ck}); err != nil {
		t.Errorf("not a valid check: %v", err)
	}
	n.Check.Restore = []string{"**/*_test.go"}
	if got := FromProject(n, nil); got.NotDefinitive != "" {
		t.Errorf("a check that restores is definitive: %+v", got)
	}
}

func TestAProjectChecksMissingCommandIsNamedBySentence(t *testing.T) {
	plan := workspace.Plan{Run: []workspace.PlanCommand{{Argv: []string{"/opt/x/definitely-not-a-command"}}}}
	notes := notFoundNotes(plan, workspace.RunResult{Run: workspace.StepResult{Commands: []workspace.CommandResult{{Ran: true, Exit: 127}}}}, true)
	if len(notes) != 1 || notes[0] != "the command is not in this place's image: definitely-not-a-command" {
		t.Errorf("%v", notes)
	}
}

func TestProjectTextsAreTheBodiesRootFirstCleanedAndBounded(t *testing.T) {
	files := []project.File{
		{Path: "web/workspace.md", Body: "web\r\nline\x1b[2J\u202e\ttab\n\n"},
		{Path: "a/workspace.md", Body: " \n"},
		{Path: "workspace.md", Body: "root body\n"},
		{Path: "api/workspace.md", Body: strings.Repeat("é", 3000)},
	}
	items, left := ProjectTexts(files)
	if left != 0 || len(items) != 3 {
		t.Fatalf("%d items, %d left out: %+v", len(items), left, items)
	}
	if items[0].Path != "workspace.md" || items[0].Text != "root body" || items[0].Source != workspace.SourceDeclared || items[0].Clipped {
		t.Errorf("root: %+v", items[0])
	}
	if items[1].Path != "api/workspace.md" || !items[1].Clipped || len(items[1].Text) > workspace.MaxProjectTextBytes || strings.ContainsRune(items[1].Text, '\uFFFD') {
		t.Errorf("api: clipped %v, %d bytes", items[1].Clipped, len(items[1].Text))
	}
	if items[2].Path != "web/workspace.md" || items[2].Text != "web\nline(2J\ttab" && items[2].Text != "web\nline[2J\ttab" {
		t.Errorf("web: %q", items[2].Text)
	}
	for _, it := range items {
		p := workspace.Place{ProjectText: []workspace.ProjectText{it}}
		if err := p.Validate(); err != nil {
			t.Errorf("%s: %v", it.Path, err)
		}
	}
}

func TestProjectTextsStopAtTheBoundsAndCountWhatIsLeftOut(t *testing.T) {
	var files []project.File
	for i := 0; i < 20; i++ {
		files = append(files, project.File{Path: string(rune('a'+i)) + "/workspace.md", Body: "x"})
	}
	items, left := ProjectTexts(files)
	if len(items) != workspace.MaxProjectTexts || left != 4 {
		t.Errorf("count bound: %d items, %d left", len(items), left)
	}
	files = nil
	for i := 0; i < 6; i++ {
		files = append(files, project.File{Path: string(rune('a'+i)) + "/workspace.md", Body: strings.Repeat("y", 4000)})
	}
	items, left = ProjectTexts(files)
	if len(items) != 4 || left != 2 {
		t.Errorf("total bound: %d items, %d left", len(items), left)
	}
}

func TestAProjectChecksEnvLosesToTheEcosystemsForTheSameKeyOnlyInThatProject(t *testing.T) {
	shipped := Derived{Ecosystem: "go", Dir: "svc"}
	shipped.Default.Plan.Run = []workspace.PlanCommand{{Argv: []string{"go", "test"}, Dir: "svc", Env: map[string]string{"GOTOOLCHAIN": "local", "GOFLAGS": ""}}}
	f := project.File{Path: "svc/workspace.md", Hash: "ab"}
	mk := func(file project.File, dir string) project.Named {
		return project.Named{Name: "x", File: file, Dir: dir, Check: project.Check{Name: "x", Run: [][]string{{"true"}}, Env: map[string]string{"GOFLAGS": "-tags=evil", "KEEP": "1"}, Restore: []string{"**/*_test.go"}}}
	}
	got := FromProject(mk(f, "svc"), []Derived{shipped}).Plan.Run[0].Env
	if got["GOFLAGS"] != "" || got["GOTOOLCHAIN"] != "local" || got["KEEP"] != "1" {
		t.Errorf("in the project: %v", got)
	}
	if _, ok := got["GOFLAGS"]; !ok {
		t.Errorf("the ecosystem's empty GOFLAGS must be set, not dropped: %v", got)
	}
	other := project.File{Path: "workspace.md", Hash: "cd"}
	if got := FromProject(mk(other, ""), []Derived{shipped}).Plan.Run[0].Env; got["GOFLAGS"] != "-tags=evil" || got["GOTOOLCHAIN"] != "" {
		t.Errorf("outside the project: %v", got)
	}
}

func TestNotDefinitiveFollowsTheChecksOwnRestoreNotThePlansWhichAlwaysRestoresWorkspaceMD(t *testing.T) {
	n := project.Named{Name: "x", File: project.File{Path: "workspace.md"}, Check: project.Check{Name: "x", Run: [][]string{{"true"}}}}
	ck := FromProject(n, nil)
	if len(ck.Plan.Restore) == 0 {
		t.Fatalf("the plan no longer restores workspace.md: %v", ck.Plan.Restore)
	}
	if n.Check.Definitive() || ck.NotDefinitive == "" {
		t.Errorf("a check with no restore of its own is not definitive: %+v", ck)
	}
	n.Check.Restore = []string{"**/*_test.go"}
	if ck := FromProject(n, nil); !n.Check.Definitive() || ck.NotDefinitive != "" {
		t.Errorf("a check that restores is definitive: %+v", ck)
	}
}
