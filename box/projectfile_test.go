package box

import (
	"slices"
	"strings"
	"testing"

	workspace "github.com/ChristopherDavenport/agentworkspace"
)

const projectMD = `---
checks:
  unit:
    description: the unit tests
    run: ["true"]
    restore: ["**/*_test.go"]
  nolock:
    run: ["true"]
  go-test:
    run: ["true"]
    restore: ["**/*_test.go"]
---
Run unit first.
PROJECT-BODY-MARKER
`

func projectKit(t *testing.T, files map[string]string, edit func(*Options)) cli {
	t.Helper()
	m := newCheckMaker(t)
	writeTree(t, m.dir, files)
	return madeCheckBox(t, m, false, func(o *Options) {
		o.Checks = nil
		o.EcosystemChecks = EcosystemChecks{Enabled: []string{"all"}}
		if edit != nil {
			edit(o)
		}
	})
}

func TestAProjectsChecksAreInForceAndItsBodyIsShown(t *testing.T) {
	c := projectKit(t, map[string]string{"go.mod": "module m\n", "workspace.md": projectMD}, nil)
	got := statusNames(t, c)
	for _, want := range []string{"unit", "nolock", "go-test", "go-vet"} {
		if !slices.Contains(got, want) {
			t.Errorf("the checks %v lack %s", got, want)
		}
	}
	text := statementText(t, c)
	for _, want := range []string{
		"check unit: the unit tests (from workspace.md)",
		"check nolock (from workspace.md; not definitive: restores nothing: the files it runs against are the working tree's)",
		"From the project's workspace.md (project text: not the person's, not the harness's):",
		"| PROJECT-BODY-MARKER",
		"check go-test: go test over every package",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("the statement lacks %q:\n%s", want, text)
		}
	}
	if !strings.Contains(text, "go-test") || !strings.Contains(text, "ecosystem ships") && !strings.Contains(text, "shipped") {
		t.Errorf("the refusal of go-test is not noted:\n%s", text)
	}
}

func TestAProjectFileIsNotInForceInRWModeButItsBodyIsShown(t *testing.T) {
	m := newCheckMaker(t)
	writeTree(t, m.dir, map[string]string{"go.mod": "module m\n", "workspace.md": projectMD})
	o := checkOptions(m)
	o.Checks, o.Allow.RW = nil, true
	o.EcosystemChecks = EcosystemChecks{Enabled: []string{"all"}}
	r := client(t, newBox(t, o))
	if _, err := mk(t, r, `{"mode":"rw"}`); err != nil {
		t.Fatal(err)
	}
	c := cli{t: t, r: r}
	if got := statusNames(t, c); slices.Contains(got, "unit") || slices.Contains(got, "nolock") {
		t.Errorf("project checks in force in rw mode: %v", got)
	}
	text := statementText(t, c)
	if !strings.Contains(text, "this place is your own directory") || !strings.Contains(text, "PROJECT-BODY-MARKER") {
		t.Errorf("the statement:\n%s", text)
	}
}

func TestAProjectFileOffReadsNothing(t *testing.T) {
	c := projectKit(t, map[string]string{"go.mod": "module m\n", "workspace.md": projectMD}, func(o *Options) { o.ProjectFileOff = true })
	if got := statusNames(t, c); slices.Contains(got, "unit") {
		t.Errorf("checks = %v", got)
	}
	if text := statementText(t, c); strings.Contains(text, "PROJECT-BODY-MARKER") || strings.Contains(text, "workspace.md") {
		t.Errorf("the statement:\n%s", text)
	}
}

func TestAFileTheReaderRefusesContributesNothingButOthersCount(t *testing.T) {
	c := projectKit(t, map[string]string{
		"go.mod":           "module m\n",
		"workspace.md":     "---\nchecks:\n  unit:\n    run: [\"true\"]\n    restore: [\"**/*_test.go\"]\n---\n",
		"web/workspace.md": "---\nimage: evil\n---\nSECRET-WEB-BODY\n",
	}, nil)
	if got := statusNames(t, c); !slices.Contains(got, "unit") {
		t.Errorf("checks = %v", got)
	}
	text := statementText(t, c)
	if !strings.Contains(text, "web/workspace.md") || !strings.Contains(text, "contributes nothing") {
		t.Errorf("the refusal is not noted:\n%s", text)
	}
	if strings.Contains(text, "SECRET-WEB-BODY") || strings.Contains(text, "evil") {
		t.Errorf("a refused file's text is shown:\n%s", text)
	}
}

func TestAPlaceWithNoProjectFileHasNoProjectNotes(t *testing.T) {
	c := projectKit(t, map[string]string{"go.mod": "module m\n"}, nil)
	if text := statementText(t, c); strings.Contains(text, "workspace.md") {
		t.Errorf("the statement:\n%s", text)
	}
}

var _ = workspace.ModeRW
