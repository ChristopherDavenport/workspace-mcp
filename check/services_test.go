package check

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	workspace "github.com/ChristopherDavenport/agentworkspace"
)

// svcSource is a source that records the plan it was given and answers services.
type svcSource struct {
	plans    []workspace.Plan
	services []workspace.ServiceStatus
}

func (s *svcSource) Run(_ context.Context, p workspace.Plan) (workspace.RunResult, error) {
	s.plans = append(s.plans, p)
	return workspace.RunResult{Run: workspace.StepResult{Ran: true, Commands: []workspace.CommandResult{{Ran: true}}}, Services: s.services}, nil
}

func (s *svcSource) Tree(context.Context) func(workspace.Plan) ([]workspace.RepoTree, error) {
	return noTrees
}

func svcCheck(services ...string) Check {
	return Check{Plan: workspace.Plan{Run: []workspace.PlanCommand{{Argv: []string{"go", "test"}}}}, Services: services}
}

func TestCheckChecksHoldsAChecksServices(t *testing.T) {
	inPlan := svcCheck()
	inPlan.Plan.Services = []string{"db"}
	for _, tc := range []struct {
		name    string
		ck      Check
		wantErr string
	}{
		{"none", svcCheck(), ""},
		{"two", svcCheck("db", "cache"), ""},
		{"empty name", svcCheck(""), "service name"},
		{"bad name", svcCheck("DB"), "service name"},
		{"twice", svcCheck("db", "db"), "twice"},
		{"inside plan", inPlan, "own services member"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := CheckChecks(map[string]Check{"t": tc.ck})
			switch {
			case tc.wantErr == "" && err != nil:
				t.Fatal(err)
			case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
				t.Fatalf("err = %v; want %q", err, tc.wantErr)
			}
		})
	}
}

func TestACheckWithServicesIsRefusedInPlace(t *testing.T) {
	err := ValidateInPlace(map[string]Check{"t": svcCheck("db")})
	if err == nil || !strings.Contains(err.Error(), "starts nothing") {
		t.Errorf("err = %v", err)
	}
	if err := ValidateInPlace(map[string]Check{"t": svcCheck()}); err != nil {
		t.Errorf("a check with no services: %v", err)
	}
}

func svcEngine(t *testing.T, src Source, have func() ([]string, bool), cs map[string]Check) *Engine {
	t.Helper()
	e, err := New(Options{Checks: cs, Source: src, KeptRuns: 4, Intro: "i", Covers: "c", Services: have})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func TestTheRunGetsTheChecksServicesAndTheReportListsThem(t *testing.T) {
	rc := 1
	src := &svcSource{services: []workspace.ServiceStatus{
		{Name: "db", State: workspace.ServiceStateReady},
		{Name: "cache", State: workspace.ServiceStateEnded, ExitCode: &rc},
		{Name: "api", State: workspace.ServiceStateUnhealthy, OutOfMemory: true},
	}}
	e := svcEngine(t, src, func() ([]string, bool) { return []string{"db", "cache", "api"}, true }, map[string]Check{"t": svcCheck("db", "cache", "api")})
	res, err := e.run(context.Background(), "t")
	if err != nil {
		t.Fatal(err)
	}
	if len(src.plans) != 1 || strings.Join(src.plans[0].Services, ",") != "db,cache,api" {
		t.Fatalf("the source's plans = %+v", src.plans)
	}
	var rep Report
	if err := json.Unmarshal([]byte(res.Output.Text), &rep); err != nil {
		t.Fatal(err)
	}
	if len(rep.Services) != 3 || rep.Services[0].Name != "db" || rep.Services[1].ExitCode == nil || *rep.Services[1].ExitCode != 1 || !rep.Services[2].OutOfMemory {
		t.Errorf("services = %+v", rep.Services)
	}
	notes := strings.Join(rep.Notes, "\n")
	for _, want := range []string{"service cache ended during the run (exit 1)", "service api was unhealthy at the end of the run, out of memory"} {
		if !strings.Contains(notes, want) {
			t.Errorf("notes %q lack %q", notes, want)
		}
	}
	if strings.Contains(notes, "service db") {
		t.Errorf("a ready service has a note: %q", notes)
	}
	st := e.checkStatus(context.Background(), "")
	if len(st.Checks) != 1 || strings.Join(st.Checks[0].Services, ",") != "db,cache,api" {
		t.Errorf("status = %+v", st.Checks)
	}
}

func TestACheckNamingAServiceThePlaceLacksIsRefusedAndNoted(t *testing.T) {
	src := &svcSource{}
	e := svcEngine(t, src, func() ([]string, bool) { return []string{"db", "cache"}, true }, map[string]Check{"t": svcCheck("web")})
	_, err := e.run(context.Background(), "t")
	want := `the check names service "web", which this place does not have; its services: db, cache`
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("err = %v; want %q", err, want)
	}
	if len(src.plans) != 0 {
		t.Errorf("the source was asked to run: %+v", src.plans)
	}
	var noted bool
	for _, n := range e.Notes() {
		noted = noted || strings.Contains(n.Text, "cannot run: "+want)
	}
	if !noted {
		t.Errorf("notes = %+v", e.Notes())
	}
	// Unknown services (no place yet) hold nothing back.
	e2 := svcEngine(t, &svcSource{}, func() ([]string, bool) { return nil, false }, map[string]Check{"t": svcCheck("web")})
	if _, err := e2.run(context.Background(), "t"); err != nil {
		t.Errorf("before the place's services are known: %v", err)
	}
	// A place with none says so.
	e3 := svcEngine(t, &svcSource{}, func() ([]string, bool) { return nil, true }, map[string]Check{"t": svcCheck("web")})
	if _, err := e3.run(context.Background(), "t"); err == nil || !strings.Contains(err.Error(), "this place has no services") {
		t.Errorf("err = %v", err)
	}
}
