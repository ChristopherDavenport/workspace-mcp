package box

import (
	"context"
	"strings"
	"sync"
	"testing"

	workspace "github.com/ChristopherDavenport/agentworkspace"
)

// placesSvcFake is the places fake made to run services: a made place has the service
// "parentdb", a derived place has its own "childdb", and each is listed by place id.
type placesSvcFake struct {
	*placesFake
	smu   sync.Mutex
	asked []string // the place ids Services was asked for
}

func (m *placesSvcFake) Make(ctx context.Context, req workspace.MakeRequest) (workspace.Made, error) {
	made, err := m.placesFake.Make(ctx, req)
	for _, s := range req.Services {
		made.Place.Services = append(made.Place.Services, workspace.PlaceService{Name: s.Name, State: workspace.ServiceStateReady})
	}
	return made, err
}

func (m *placesSvcFake) Derive(ctx context.Context, from string, r workspace.DeriveRequest) (workspace.Made, error) {
	made, err := m.placesFake.Derive(ctx, from, r)
	made.Place.Services = []workspace.PlaceService{{Name: "childdb", State: workspace.ServiceStateReady}}
	return made, err
}

func (m *placesSvcFake) Services(_ context.Context, id string) ([]workspace.ServiceStatus, error) {
	m.smu.Lock()
	defer m.smu.Unlock()
	m.asked = append(m.asked, id)
	name := "parentdb"
	if _, ok := m.kid(id); ok {
		name = "childdb"
	}
	return []workspace.ServiceStatus{{Name: name, State: workspace.ServiceStateReady, Address: name, Image: "postgres:16", Starts: 1}}, nil
}

func (m *placesSvcFake) ServiceLogs(_ context.Context, id, name string, _ workspace.ServiceLogOptions) (workspace.ServiceLog, error) {
	m.smu.Lock()
	defer m.smu.Unlock()
	m.asked = append(m.asked, id)
	return workspace.ServiceLog{Text: "log of " + name}, nil
}

func (m *placesSvcFake) RestartService(_ context.Context, id, name string) (workspace.ServiceStatus, error) {
	m.smu.Lock()
	defer m.smu.Unlock()
	m.asked = append(m.asked, id)
	return workspace.ServiceStatus{Name: name, State: workspace.ServiceStateReady, Starts: 2}, nil
}

func TestADerivedPlacesSessionActsOnItsOwnServices(t *testing.T) {
	var fake *placesSvcFake
	k := newPlacesKit(t, func(o *Options) {
		fake = &placesSvcFake{placesFake: o.Maker.(*placesFake)}
		o.Maker = fake
		o.Services = Services{Read: goodReader(nil), Caps: workspace.ServiceCaps{AnyImage: true}}
		// goodReader names "db"; the made place has it under that name.
	})
	source, sourceID := k.place()
	derived, derivedID := k.derive(sourceID)

	// The statements: the made place has db, the derived place has its own childdb.
	sst, err := source.r.Place(bounded(t))
	if err != nil || len(sst.Services) != 1 || sst.Services[0].Name != "db" {
		t.Fatalf("the source's statement services = %+v, %v", sst.Services, err)
	}
	dst, err := derived.r.Place(bounded(t))
	if err != nil || len(dst.Services) != 1 || dst.Services[0].Name != "childdb" {
		t.Fatalf("the derived place's statement services = %+v, %v", dst.Services, err)
	}

	// Each session's tools act on its own place.
	if text := derived.must("services", `{}`); !strings.Contains(text, "childdb") || strings.Contains(text, "parentdb") {
		t.Errorf("the derived place's services = %s", text)
	}
	if text := source.must("services", `{}`); !strings.Contains(text, "parentdb") || strings.Contains(text, "childdb") {
		t.Errorf("the source's services = %s", text)
	}
	derived.must("service_logs", `{"name":"childdb"}`)
	// A task-taking client gets a task and the same answer.
	tasking := derived
	tasking.tasks = true
	if text := tasking.must("service_restart", `{"name":"childdb"}`); !strings.Contains(text, "restarted empty") {
		t.Errorf("restart = %s", text)
	}
	fake.smu.Lock()
	defer fake.smu.Unlock()
	var onDerived, onSource int
	for _, id := range fake.asked {
		switch id {
		case derivedID:
			onDerived++
		case sourceID:
			onSource++
		}
	}
	if onDerived != 3 || onSource != 1 {
		t.Errorf("calls on the derived place %d, on the source %d (asked %v); want 3 and 1", onDerived, onSource, fake.asked)
	}
}
