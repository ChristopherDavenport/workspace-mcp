package box

import (
	"context"
	"strings"
	"sync"
	"testing"

	workspace "github.com/ChristopherDavenport/agentworkspace"
)

// peerSvcFake is the peer fake made to run services: the parent's place has the service
// "parentdb", a derived place has its own "childdb", and each is listed by place id.
type peerSvcFake struct {
	*peerFake
	smu   sync.Mutex
	asked []string // the place ids Services was asked for
}

func (m *peerSvcFake) Make(ctx context.Context, req workspace.MakeRequest) (workspace.Made, error) {
	made, err := m.peerFake.Make(ctx, req)
	for _, s := range req.Services {
		made.Place.Services = append(made.Place.Services, workspace.PlaceService{Name: s.Name, State: workspace.ServiceStateReady})
	}
	return made, err
}

func (m *peerSvcFake) Derive(ctx context.Context, from string, r workspace.DeriveRequest) (workspace.Made, error) {
	made, err := m.peerFake.Derive(ctx, from, r)
	made.Place.Services = []workspace.PlaceService{{Name: "childdb", State: workspace.ServiceStateReady}}
	return made, err
}

func (m *peerSvcFake) Services(_ context.Context, id string) ([]workspace.ServiceStatus, error) {
	m.smu.Lock()
	defer m.smu.Unlock()
	m.asked = append(m.asked, id)
	name := "parentdb"
	if m.kid(id) != nil {
		name = "childdb"
	}
	return []workspace.ServiceStatus{{Name: name, State: workspace.ServiceStateReady, Address: name, Image: "postgres:16", Starts: 1}}, nil
}

func (m *peerSvcFake) ServiceLogs(_ context.Context, id, name string, _ workspace.ServiceLogOptions) (workspace.ServiceLog, error) {
	m.smu.Lock()
	defer m.smu.Unlock()
	m.asked = append(m.asked, id)
	return workspace.ServiceLog{Text: "log of " + name}, nil
}

func (m *peerSvcFake) RestartService(_ context.Context, id, name string) (workspace.ServiceStatus, error) {
	m.smu.Lock()
	defer m.smu.Unlock()
	m.asked = append(m.asked, id)
	return workspace.ServiceStatus{Name: name, State: workspace.ServiceStateReady, Starts: 2}, nil
}

func TestAPeersSessionActsOnThePeersOwnServices(t *testing.T) {
	var fake *peerSvcFake
	k := newPeerKit(t, func(o *Options) {
		fake = &peerSvcFake{peerFake: o.Maker.(*peerFake)}
		o.Maker = fake
		o.Services = Services{Read: goodReader(nil), Caps: workspace.ServiceCaps{AnyImage: true}}
		// goodReader names "db"; the parent's place has it under that name.
	})
	parent := k.parent()
	d := k.derive(parent)
	child := k.open(d.Secret)

	// The statements: the parent's place has db, the peer's has its own childdb.
	pst, err := parent.r.Place(bounded(t))
	if err != nil || len(pst.Services) != 1 || pst.Services[0].Name != "db" {
		t.Fatalf("the parent's statement services = %+v, %v", pst.Services, err)
	}
	cst, err := child.r.Place(bounded(t))
	if err != nil || len(cst.Services) != 1 || cst.Services[0].Name != "childdb" {
		t.Fatalf("the peer's statement services = %+v, %v", cst.Services, err)
	}

	// The peer's tools act on the peer's place; the parent's on the parent's.
	if text := child.must("services", `{}`); !strings.Contains(text, "childdb") || strings.Contains(text, "parentdb") {
		t.Errorf("the peer's services = %s", text)
	}
	if text := parent.must("services", `{}`); !strings.Contains(text, "parentdb") || strings.Contains(text, "childdb") {
		t.Errorf("the parent's services = %s", text)
	}
	child.must("service_logs", `{"name":"childdb"}`)
	// A task-taking client gets a task and the same answer.
	taskChild := child
	taskChild.tasks = true
	if text := taskChild.must("service_restart", `{"name":"childdb"}`); !strings.Contains(text, "restarted empty") {
		t.Errorf("restart = %s", text)
	}
	fake.smu.Lock()
	asked := append([]string(nil), fake.asked...)
	fake.smu.Unlock()
	childID, parentID := "", ""
	for id := range fake.kids {
		childID = id
	}
	for _, id := range asked {
		if id != childID {
			parentID = id
		}
	}
	var onChild, onParent int
	for _, id := range asked {
		switch id {
		case childID:
			onChild++
		case parentID:
			onParent++
		}
	}
	if onChild != 3 || onParent != 1 {
		t.Errorf("calls on the peer's place %d, on the parent's %d (asked %v); want 3 and 1", onChild, onParent, asked)
	}

	// The parent's derived listing shows nothing of the peer's services.
	if text := parent.must("derived", `{}`); strings.Contains(text, "childdb") || strings.Contains(text, "services") {
		t.Errorf("derived = %s", text)
	}
}
