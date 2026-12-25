package check

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	workspace "github.com/ChristopherDavenport/agentworkspace"
)

func TestAProjectWithARunningCheckIsNotDropped(t *testing.T) {
	e, err := New(Options{Source: &svcSource{}, KeptRuns: 4, Intro: "i", Covers: "c", Late: true})
	if err != nil {
		t.Fatal(err)
	}
	// Each project has two checks, <dir>-a and <dir>-b.
	project := func(dir string) projectFound {
		ck := Check{Plan: workspace.Plan{Run: []workspace.PlanCommand{{Argv: []string{"true"}, Dir: dir}}}, Ecosystem: "go", Found: dir + ":test"}
		return projectFound{dir: dir, checks: map[string]Check{dir + "-a": ck, dir + "-b": ck}}
	}
	for i := range maxFoundProjects {
		e.keep(project(fmt.Sprintf("c%02d", i)))
	}
	if _, err := e.run(context.Background(), "c01-a"); err != nil {
		t.Fatal(err)
	}
	// The oldest has a check running, so the next goes, whole, with its last run;
	// the run's output is still its own.
	e.st.begin("c00-b")
	if f := e.keep(project("new")); !strings.HasSuffix(strings.Join(f.notes, ""), ": c01-a, c01-b") {
		t.Errorf("dropped: %q", f.notes)
	}
	if _, ok := e.get("c00-a"); !ok || len(e.Names()) != 2*maxFoundProjects {
		t.Errorf("%d checks, c00 %v", len(e.Names()), ok)
	}
	if last := e.Last(); len(last) != 0 {
		t.Errorf("last runs of dropped checks: %v", last)
	}
	if r, _ := e.st.run(1); r == nil || r.check != "c01-a" {
		t.Errorf("run 1: %+v", r)
	}
	if _, err := e.run(context.Background(), "c01-a"); err == nil || !strings.Contains(err.Error(), "no check named") {
		t.Errorf("a run of a dropped check: %v", err)
	}
	// With every one running, none is added.
	for _, n := range e.Names() {
		e.st.begin(n)
	}
	if f := e.keep(project("late")); !strings.Contains(strings.Join(f.notes, ""), "none of this one's were added") {
		t.Errorf("all running: %q", f.notes)
	}
	if _, ok := e.get("late-a"); ok {
		t.Error("late was added")
	}
}

func TestAFindPastItsBoundAddsNothing(t *testing.T) {
	e, err := New(Options{Source: &svcSource{}, KeptRuns: 4, Intro: "i", Covers: "c", Late: true,
		find: func(context.Context, string) projectFound { return nothing("a reason that is the bound's") }})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	st := e.checkStatus(ctx, "d")
	if st.Note != "looking for the directory's checks took too long, so none were added" || len(e.Names()) != 0 {
		t.Errorf("note %q, checks %v", st.Note, e.Names())
	}
}

func TestWithNoFindADirOnlyFilters(t *testing.T) {
	e, err := New(Options{Source: &svcSource{}, KeptRuns: 4, Intro: "i", Covers: "c", Late: true})
	if err != nil {
		t.Fatal(err)
	}
	if st := e.checkStatus(context.Background(), "d"); st.Note != `no check runs at or below "d"` || len(st.Checks) != 0 {
		t.Errorf("%+v", st)
	}
	// A name it does not know claims no find.
	if f := e.facts("run", "x"); len(f.Calls) != 1 || f.Calls[0].Text != "check:run:x" {
		t.Errorf("claims %+v", f.Calls)
	}
}
