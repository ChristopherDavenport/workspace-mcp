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
	ck := FromProject(n)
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
	if got := FromProject(n); got.NotDefinitive != "" {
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
