package box

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	workspace "github.com/ChristopherDavenport/agentworkspace"

	"github.com/ChristopherDavenport/workspace-mcp/connect"
	"github.com/ChristopherDavenport/workspace-mcp/tools"
)

// svcFake is a fake maker that runs services: a ServiceRunner over a fixed list.
type svcFake struct {
	*fakeMaker

	smu      sync.Mutex
	list     []workspace.ServiceStatus
	restarts []string
	logCalls []workspace.ServiceLogOptions
	startErr error
}

func newSvcFake(t *testing.T) *svcFake {
	t.Helper()
	rc := 0
	return &svcFake{fakeMaker: newFakeMaker(t), list: []workspace.ServiceStatus{
		{Name: "db", State: workspace.ServiceStateReady, Address: "db", Expose: []int{5432}, Image: "postgres:16", Starts: 1, Dependents: []string{"api"}, Health: "ok\x1b[31m"},
		{Name: "api", State: workspace.ServiceStateEnded, Address: "api", Image: "api:1", Starts: 1, ExitCode: &rc},
	}}
}

func (m *svcFake) Make(ctx context.Context, req workspace.MakeRequest) (workspace.Made, error) {
	made, err := m.fakeMaker.Make(ctx, req)
	for _, s := range req.Services {
		made.Place.Services = append(made.Place.Services, workspace.PlaceService{Name: s.Name, State: workspace.ServiceStateReady})
	}
	return made, err
}

func (m *svcFake) Services(context.Context, string) ([]workspace.ServiceStatus, error) {
	m.smu.Lock()
	defer m.smu.Unlock()
	return slices.Clone(m.list), nil
}

func (m *svcFake) ServiceLogs(_ context.Context, _, name string, o workspace.ServiceLogOptions) (workspace.ServiceLog, error) {
	m.smu.Lock()
	defer m.smu.Unlock()
	m.logCalls = append(m.logCalls, o)
	if name != "db" {
		return workspace.ServiceLog{}, workspace.ErrNoService
	}
	return workspace.ServiceLog{Text: "\xa9line one\x1b[2Jline two\n\xc3", Truncated: true, Next: "c1"}, nil
}

func (m *svcFake) RestartService(_ context.Context, _, name string) (workspace.ServiceStatus, error) {
	m.smu.Lock()
	defer m.smu.Unlock()
	if m.startErr != nil {
		return workspace.ServiceStatus{}, m.startErr
	}
	for _, s := range m.list {
		if s.Name == name {
			m.restarts = append(m.restarts, name)
			s.Starts++
			return s, nil
		}
	}
	return workspace.ServiceStatus{}, workspace.ErrNoService
}

func svcOptions(m *svcFake, read ServiceReader) Options {
	o := testOptions(m.fakeMaker)
	o.Maker = m
	o.Services = Services{Read: read, Caps: workspace.ServiceCaps{MaxServices: 8, Images: []string{"postgres:*", "api:1"}}}
	return o
}

func goodReader(modes *[]workspace.MakeMode) ServiceReader {
	return func(_ context.Context, mode workspace.MakeMode) ([]workspace.Service, []string, error) {
		if modes != nil {
			*modes = append(*modes, mode)
		}
		return []workspace.Service{{Name: "db", Image: "postgres:16"}}, []string{"the key restart was overridden"}, nil
	}
}

func toolNames(t *testing.T, r *connect.Remote) []string {
	t.Helper()
	ts, err := r.Tools(bounded(t))
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, x := range ts {
		out = append(out, x.Name())
	}
	return out
}

func TestMakePassesTheServicesAndTheStatementListsThem(t *testing.T) {
	m := newSvcFake(t)
	var modes []workspace.MakeMode
	r := client(t, newBox(t, svcOptions(m, goodReader(&modes))))
	ans, err := mk(t, r, `{}`)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.reqs) != 1 || len(m.reqs[0].Services) != 1 || m.reqs[0].Services[0].Name != "db" {
		t.Errorf("the maker was asked for %+v", m.reqs)
	}
	if len(modes) != 1 || modes[0] != workspace.ModeClone {
		t.Errorf("the reader was given the modes %v; want clone", modes)
	}
	if len(ans.Place.Services) != 1 || ans.Place.Services[0].Name != "db" {
		t.Errorf("the statement's services = %+v", ans.Place.Services)
	}
	var note bool
	for _, n := range ans.Place.Notes {
		note = note || n.Text == "the key restart was overridden"
	}
	if !note {
		t.Errorf("the reader's note is not in the statement: %+v", ans.Place.Notes)
	}
}

func TestMakeGivesTheReaderTheModeOfTheCall(t *testing.T) {
	m := newSvcFake(t)
	var modes []workspace.MakeMode
	o := svcOptions(m, goodReader(&modes))
	o.Allow.RW = true
	r := client(t, newBox(t, o))
	if _, err := mk(t, r, `{"mode":"rw"}`); err != nil {
		t.Fatal(err)
	}
	if len(modes) != 1 || modes[0] != workspace.ModeRW {
		t.Errorf("modes = %v; want rw", modes)
	}
}

func TestAReaderRefusalFailsMakeWithItsText(t *testing.T) {
	m := newSvcFake(t)
	r := client(t, newBox(t, svcOptions(m, func(context.Context, workspace.MakeMode) ([]workspace.Service, []string, error) {
		return nil, nil, errors.New("service db: key privileged is refused")
	})))
	_, err := mk(t, r, `{}`)
	if err == nil || !strings.Contains(err.Error(), "service db: key privileged is refused") {
		t.Fatalf("make = %v", err)
	}
	if len(m.reqs) != 0 {
		t.Errorf("the maker was asked to make: %+v", m.reqs)
	}
}

func TestAnImageOutsideTheListIsNamedAndTheMakerIsNotAsked(t *testing.T) {
	m := newSvcFake(t)
	r := client(t, newBox(t, svcOptions(m, func(context.Context, workspace.MakeMode) ([]workspace.Service, []string, error) {
		return []workspace.Service{{Name: "db", Image: "mysql:8"}, {Name: "cache", Image: "postgres:16"}}, nil, nil
	})))
	_, err := mk(t, r, `{}`)
	if err == nil || !strings.Contains(err.Error(), "mysql:8") || !strings.Contains(err.Error(), "services.images") || strings.Contains(err.Error(), "postgres:16") {
		t.Fatalf("make = %v", err)
	}
	if len(m.reqs) != 0 {
		t.Errorf("the maker was asked to make: %+v", m.reqs)
	}
}

func TestAMakeErrorWithServicesIsNotPassedRaw(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want string
		ref  bool
	}{
		{"path", errors.New("checkout: service db: the image postgres:16 is not on this machine /home/chris/secret"), "reference", true},
		{"places", fmt.Errorf("x /home/chris/p: %w", workspace.ErrTooManyPlaces), "as many places", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logged []error
			m := newSvcFake(t)
			o := svcOptions(m, goodReader(nil))
			o.OnError = func(_ string, e error) { logged = append(logged, e) }
			m.failMakes(tc.err)
			r := client(t, newBox(t, o))
			_, err := mk(t, r, `{}`)
			if err == nil || strings.Contains(err.Error(), "/home/chris") || strings.Contains(err.Error(), "postgres:16 is not") || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("make = %v", err)
			}
			if tc.ref && len(logged) != 1 {
				t.Errorf("OnError was told %v; want the full error once", logged)
			}
		})
	}
}

func TestAMakeErrorWithoutServicesIsAsItWas(t *testing.T) {
	m := newSvcFake(t)
	o := svcOptions(m, func(context.Context, workspace.MakeMode) ([]workspace.Service, []string, error) { return nil, nil, nil })
	m.failMakes(errors.New("raw maker words"))
	r := client(t, newBox(t, o))
	if _, err := mk(t, r, `{}`); err == nil || !strings.Contains(err.Error(), "raw maker words") {
		t.Fatalf("make = %v", err)
	}
}

func TestTheServiceSetIsAbsentWithoutConfigOrARunner(t *testing.T) {
	m := newSvcFake(t)
	o := svcOptions(m, nil)
	if got := toolNames(t, client(t, newBox(t, o))); slices.Contains(got, "services") {
		t.Errorf("tools %v with no reader", got)
	}
	plain := testOptions(newFakeMaker(t))
	plain.Services = Services{Read: goodReader(nil)}
	if got := toolNames(t, client(t, newBox(t, plain))); slices.Contains(got, "services") {
		t.Errorf("tools %v with a maker that runs no services", got)
	}
	got := toolNames(t, client(t, newBox(t, svcOptions(m, goodReader(nil)))))
	for _, n := range []string{"services", "service_logs", "service_restart"} {
		if !slices.Contains(got, n) {
			t.Errorf("tools %v lack %s", got, n)
		}
	}
}

func TestTheServiceToolsBeforeAndAfterThePlace(t *testing.T) {
	m := newSvcFake(t)
	r := client(t, newBox(t, svcOptions(m, goodReader(nil))))
	if _, err := run(t, r, "services", `{}`); err == nil || !strings.Contains(err.Error(), "no place") {
		t.Errorf("before make: %v", err)
	}
	if _, err := mk(t, r, `{}`); err != nil {
		t.Fatal(err)
	}
	if _, err := runReturn(t, r); err != nil {
		t.Fatal(err)
	}
	if _, err := run(t, r, "service_restart", `{"name":"db"}`); err == nil || !strings.Contains(err.Error(), "ended") {
		t.Errorf("after return: %v", err)
	}
}

func TestServicesListsThemCleaned(t *testing.T) {
	m := newSvcFake(t)
	r := client(t, newBox(t, svcOptions(m, goodReader(nil))))
	if _, err := mk(t, r, `{}`); err != nil {
		t.Fatal(err)
	}
	res, err := run(t, r, "services", `{}`)
	if err != nil {
		t.Fatal(err)
	}
	text := tools.Text(res)
	for _, want := range []string{`"name":"db"`, `"state":"ready"`, `"expose":[5432]`, `"image":"postgres:16"`, `"exit_code":0`, `"starts":1`} {
		if !strings.Contains(text, want) {
			t.Errorf("services = %s; want %s", text, want)
		}
	}
	if strings.ContainsRune(text, 0x1b) {
		t.Errorf("services = %q holds a control character", text)
	}
}

func TestServiceLogsBoundsAndCleans(t *testing.T) {
	m := newSvcFake(t)
	r := client(t, newBox(t, svcOptions(m, goodReader(nil))))
	if _, err := mk(t, r, `{}`); err != nil {
		t.Fatal(err)
	}
	res, err := run(t, r, "service_logs", `{"name":"db"}`)
	if err != nil {
		t.Fatal(err)
	}
	text := tools.Text(res)
	if !strings.Contains(text, `"truncated":true`) || !strings.Contains(text, `"next":"c1"`) || strings.ContainsRune(text, 0x1b) || strings.ContainsRune(text, 0xfffd) {
		t.Errorf("logs = %q", text)
	}
	if _, err := run(t, r, "service_logs", `{"name":"db","tail_bytes":10000000,"cursor":"c1"}`); err != nil {
		t.Fatal(err)
	}
	if len(m.logCalls) != 2 || m.logCalls[0].MaxBytes != defaultLogBytes || m.logCalls[1].MaxBytes != maxLogBytes || m.logCalls[1].Since != "c1" {
		t.Errorf("the maker was asked %+v", m.logCalls)
	}
	if _, err := run(t, r, "service_logs", `{"name":"db","tail_bytes":-1}`); err == nil {
		t.Error("a negative tail_bytes was accepted")
	}
}

func TestServiceRestartAnswersWhatIsLost(t *testing.T) {
	m := newSvcFake(t)
	r := client(t, newBox(t, svcOptions(m, goodReader(nil))))
	if _, err := mk(t, r, `{}`); err != nil {
		t.Fatal(err)
	}
	res, err := run(t, r, "service_restart", `{"name":"db"}`)
	if err != nil {
		t.Fatal(err)
	}
	text := tools.Text(res)
	if !strings.Contains(text, "restarted empty: everything a service writes is in memory; services that depend on it were not restarted: api") || len(m.restarts) != 1 {
		t.Errorf("restart = %q, %v", text, m.restarts)
	}
}

func TestServiceToolErrors(t *testing.T) {
	m := newSvcFake(t)
	var logged []error
	o := svcOptions(m, goodReader(nil))
	o.OnError = func(_ string, e error) { logged = append(logged, e) }
	r := client(t, newBox(t, o))
	if _, err := mk(t, r, `{}`); err != nil {
		t.Fatal(err)
	}
	if _, err := run(t, r, "service_logs", `{"name":"nope"}`); err == nil || !strings.Contains(err.Error(), `no service named "nope"; the services are: db, api`) {
		t.Errorf("unknown: %v", err)
	}
	m.startErr = workspace.ErrServiceStarting
	if _, err := run(t, r, "service_restart", `{"name":"db"}`); err == nil || !strings.Contains(err.Error(), "already starting") {
		t.Errorf("starting: %v", err)
	}
	m.startErr = errors.New("docker said /var/lib/secret")
	_, err := run(t, r, "service_restart", `{"name":"db"}`)
	if err == nil || strings.Contains(err.Error(), "/var/lib") || !strings.Contains(err.Error(), "reference") || len(logged) != 1 {
		t.Errorf("other: %v, logged %v", err, logged)
	}
}

// svcCheckMaker is the check maker made to run services: its place has the requested ones.
type svcCheckMaker struct{ *checkMaker }

func (m svcCheckMaker) Make(ctx context.Context, req workspace.MakeRequest) (workspace.Made, error) {
	made, err := m.checkMaker.Make(ctx, req)
	for _, s := range req.Services {
		made.Place.Services = append(made.Place.Services, workspace.PlaceService{Name: s.Name, State: workspace.ServiceStateReady})
	}
	return made, err
}

func TestACheckNamesServicesOfThePlace(t *testing.T) {
	m := newCheckMaker(t)
	sm := svcCheckMaker{m}
	run := workspace.Plan{Run: []workspace.PlanCommand{{Argv: []string{"go", "test"}}}}
	c := madeCheckBox(t, m, false, func(o *Options) {
		o.Maker = sm
		o.Services = Services{Read: goodReader(nil), Caps: workspace.ServiceCaps{AnyImage: true}}
		o.Checks = map[string]Check{
			"svc": {Plan: run, Services: []string{"db"}},
			"bad": {Plan: run, Services: []string{"web"}},
		}
	})
	if text, isErr := c.do(toolCheck, `{"name":"svc"}`); isErr {
		t.Fatalf("check svc: %s", text)
	}
	m.cmu.Lock()
	plans := slices.Clone(m.plans)
	m.cmu.Unlock()
	if len(plans) != 1 || !slices.Equal(plans[0].Services, []string{"db"}) {
		t.Errorf("the maker ran %+v; want the plan with the service db", plans)
	}
	text, isErr := c.do(toolCheck, `{"name":"bad"}`)
	if !isErr || !strings.Contains(text, `names service "web", which this place does not have; its services: db`) {
		t.Errorf("check bad = %q, %v", text, isErr)
	}
	if m.planCount() != 1 {
		t.Errorf("the refused check reached the maker: %d plans", m.planCount())
	}
	st, err := c.r.Place(bounded(t))
	if err != nil {
		t.Fatal(err)
	}
	var runs, cannot bool
	for _, n := range st.Notes {
		runs = runs || strings.Contains(n.Text, "check svc") && strings.Contains(n.Text, "runs with the services db")
		cannot = cannot || strings.Contains(n.Text, "check bad cannot run")
	}
	if !runs || !cannot {
		t.Errorf("notes = %+v", st.Notes)
	}
}

func (svcCheckMaker) Services(context.Context, string) ([]workspace.ServiceStatus, error) {
	return nil, nil
}

func (svcCheckMaker) ServiceLogs(context.Context, string, string, workspace.ServiceLogOptions) (workspace.ServiceLog, error) {
	return workspace.ServiceLog{}, workspace.ErrNoService
}

func (svcCheckMaker) RestartService(context.Context, string, string) (workspace.ServiceStatus, error) {
	return workspace.ServiceStatus{}, workspace.ErrNoService
}

func svcErr(kind workspace.ServiceErrorKind, service, image string, state workspace.ServiceState, output string) error {
	return fmt.Errorf("checkout: /home/chris/secret: %w", &workspace.ServiceError{Kind: kind, Service: service, Image: image, State: state, Output: output, Err: errors.New("raw /home/chris/secret words")})
}

func TestTypedServiceFailuresOfAMakeHaveTheirOwnSentences(t *testing.T) {
	long := strings.Repeat("x", 5000) + "tail-of-output\x1b[2J"
	for _, tc := range []struct {
		name  string
		err   error
		wants []string
	}{
		{"not listed", svcErr(workspace.ServiceImageNotListed, "db", "mysql:8", "", ""), []string{`service db: image "mysql:8" is not in the box's list of service images (services.images)`}},
		{"missing", svcErr(workspace.ServiceImageMissing, "db", "postgres:16", "", ""), []string{`service db: image "postgres:16" is not on the host; pull it on the host first`}},
		{"not ready", svcErr(workspace.ServiceNotReady, "db", "", workspace.ServiceStateEnded, long), []string{"service db did not become ready (ended); its last output:\n  | ", "tail-of-output"}},
		{"too many", svcErr(workspace.ServiceTooMany, "", "", "", ""), []string{"too many services are held by this box; end a place first"}},
		{"two", errors.Join(svcErr(workspace.ServiceImageMissing, "a", "i:1", "", ""), svcErr(workspace.ServiceImageMissing, "b", "j:1", "", "")), []string{`service a: image "i:1"`, `service b: image "j:1"`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newSvcFake(t)
			o := svcOptions(m, goodReader(nil))
			var logged int
			o.OnError = func(string, error) { logged++ }
			m.failMakes(tc.err)
			r := client(t, newBox(t, o))
			_, err := mk(t, r, `{}`)
			if err == nil {
				t.Fatal("make succeeded")
			}
			for _, w := range tc.wants {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("make = %q; want %q", err, w)
				}
			}
			if strings.Contains(err.Error(), "/home/chris") || strings.ContainsRune(err.Error(), 0x1b) || strings.Contains(err.Error(), "reference") || logged != 0 {
				t.Errorf("make = %q (logged %d): the maker's words or a reference", err, logged)
			}
			if tc.name == "not ready" && len(err.Error()) > 3000 {
				t.Errorf("the output was not clipped: %d bytes", len(err.Error()))
			}
		})
	}
}

func TestTypedServiceFailuresOfARestart(t *testing.T) {
	m := newSvcFake(t)
	r := client(t, newBox(t, svcOptions(m, goodReader(nil))))
	if _, err := mk(t, r, `{}`); err != nil {
		t.Fatal(err)
	}
	m.startErr = svcErr(workspace.ServiceNotReady, "db", "", workspace.ServiceStateUnhealthy, "connection refused")
	_, err := run(t, r, "service_restart", `{"name":"db"}`)
	if err == nil || !strings.Contains(err.Error(), "service db did not become ready (unhealthy); its last output:\n  | connection refused") || strings.Contains(err.Error(), "/home/chris") {
		t.Errorf("restart = %v", err)
	}
}

func TestTypedServiceFailuresOfADerive(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"too many", svcErr(workspace.ServiceTooMany, "", "", "", ""), "too many services are held by this box; end a place first; no place was derived"},
		{"not ready", svcErr(workspace.ServiceNotReady, "childdb", "", workspace.ServiceStateFailed, "boom"), "service childdb did not become ready (failed)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var fake *placesSvcFake
			k := newPlacesKit(t, func(o *Options) {
				fake = &placesSvcFake{placesFake: o.Maker.(*placesFake)}
				o.Maker = fakeDeriveErr{fake, tc.err}
				o.Services = Services{Read: goodReader(nil), Caps: workspace.ServiceCaps{AnyImage: true}}
			})
			_, from := k.place()
			text, isErr := k.session().do("derive", `{"from":"`+from+`"}`)
			if !isErr || !strings.Contains(text, tc.want) || strings.Contains(text, "/home/chris") {
				t.Errorf("derive = %q, %v; want %q", text, isErr, tc.want)
			}
		})
	}
}

// fakeDeriveErr is a places maker whose Derive fails with err.
type fakeDeriveErr struct {
	*placesSvcFake
	err error
}

func (f fakeDeriveErr) Derive(context.Context, string, workspace.DeriveRequest) (workspace.Made, error) {
	return workspace.Made{}, f.err
}

func TestTypedServiceFailuresOfACheckRun(t *testing.T) {
	m := newCheckMaker(t)
	run := workspace.Plan{Run: []workspace.PlanCommand{{Argv: []string{"go", "test"}}}}
	c := madeCheckBox(t, m, false, func(o *Options) {
		o.Maker = svcCheckMaker{m}
		o.Services = Services{Read: goodReader(nil), Caps: workspace.ServiceCaps{AnyImage: true}}
		o.Checks = map[string]Check{"svc": {Plan: run, Services: []string{"db"}}}
	})
	for _, tc := range []struct {
		err  error
		want string
	}{
		{svcErr(workspace.ServiceUnknown, "web", "", "", ""), `the check names service "web", which this place does not have; its services: db`},
		{svcErr(workspace.ServiceNotReady, "db", "", workspace.ServiceStateEnded, "out"), "service db did not become ready (ended)"},
		{svcErr(workspace.ServiceImageMissing, "db", "postgres:16", "", ""), `service db: image "postgres:16" is not on the host; pull it on the host first`},
		{svcErr(workspace.ServiceTooMany, "", "", "", ""), "too many services are held by this box"},
	} {
		err := tc.err
		m.setRun(func(context.Context, workspace.Plan) (workspace.RunResult, error) { return workspace.RunResult{}, err })
		text, isErr := c.do(toolCheck, `{"name":"svc"}`)
		if !isErr || !strings.Contains(text, tc.want) || strings.Contains(text, "/home/chris") || strings.Contains(text, "reference") {
			t.Errorf("check = %q, %v; want %q", text, isErr, tc.want)
		}
	}
}
