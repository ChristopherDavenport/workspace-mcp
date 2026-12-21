package box

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	workspace "github.com/ChristopherDavenport/agentworkspace"

	"github.com/ChristopherDavenport/workspace-mcp/handshake"
	"github.com/ChristopherDavenport/workspace-mcp/tools"
	"github.com/ChristopherDavenport/workspace-mcp/toolset"
)

func TestFetchBeforeMakeFails(t *testing.T) {
	m := newFakeMaker(t)
	r := client(t, newBox(t, testOptions(m)))
	const want = "no place: call make first"
	if _, err := run(t, r, toolFetch, `{"ecosystem":"go"}`); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("fetch before make gave %v; want an error containing %q", err, want)
	}
	if got := m.fetches(); len(got) != 0 {
		t.Errorf("the maker saw fetches %v for a fetch before make", got)
	}
}

func TestFetchRunsOnTheMadePlace(t *testing.T) {
	m := newFakeMaker(t)
	r := client(t, newBox(t, testOptions(m)))
	ans, err := mk(t, r, `{}`)
	if err != nil {
		t.Fatalf("make: %v", err)
	}
	res, err := run(t, r, toolFetch, `{"ecosystem":"go","dir":"sub","add":["x"]}`)
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if !strings.Contains(tools.Text(res), fakeFetchOutput) {
		t.Errorf("fetch answered %q; want the maker's result, containing %q", tools.Text(res), fakeFetchOutput)
	}
	want := []fetchCall{{id: ans.Made.ID, req: workspace.FetchRequest{Ecosystem: "go", Dir: "sub", Add: []string{"x"}}}}
	if got := m.fetches(); !reflect.DeepEqual(got, want) {
		t.Errorf("the maker saw fetches %+v; want %+v", got, want)
	}
}

func TestFetchRefusesADirThatIsNotClean(t *testing.T) {
	for _, args := range []string{
		`{"ecosystem":"go","dir":"../x"}`,
		`{"ecosystem":"go","dir":"a/../b"}`,
		`{"ecosystem":"go","dir":"secret/"}`,
	} {
		t.Run(args, func(t *testing.T) {
			m := newFakeMaker(t)
			r := client(t, newBox(t, testOptions(m)))
			if _, err := mk(t, r, `{}`); err != nil {
				t.Fatalf("make: %v", err)
			}
			if _, err := run(t, r, toolFetch, args); err == nil {
				t.Errorf("fetch %s succeeded; want it refused", args)
			}
			if got := m.fetches(); len(got) != 0 {
				t.Errorf("the maker saw fetches %+v for a refused dir", got)
			}
		})
	}
}

func TestFetchRefusesAnID(t *testing.T) {
	m := newFakeMaker(t)
	r := client(t, newBox(t, testOptions(m)))
	ans, err := mk(t, r, `{}`)
	if err != nil {
		t.Fatalf("make: %v", err)
	}
	// The place is the session's, so an id naming another one is refused,
	// not taken: the maker sees no fetch at all. The call is not stamped:
	// stamping reads its facts, which refuse it first.
	const want = `"id"`
	if _, err := r.Call(bounded(t), call(toolFetch, `{"id":"`+ans.Made.ID+`","ecosystem":"go"}`)); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("fetch with an id gave %v; want an error naming %s", err, want)
	}
	if got := m.fetches(); len(got) != 0 {
		t.Errorf("the maker saw fetches %+v for a call with an id", got)
	}
}

func TestFetchAfterReturnFails(t *testing.T) {
	m := newFakeMaker(t)
	r := client(t, newBox(t, testOptions(m)))
	if _, err := mk(t, r, `{}`); err != nil {
		t.Fatalf("make: %v", err)
	}
	if _, err := runReturn(t, r); err != nil {
		t.Fatalf("return: %v", err)
	}
	const want = "is ended"
	if _, err := run(t, r, toolFetch, `{"ecosystem":"go"}`); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("fetch after return gave %v; want an error containing %q", err, want)
	}
	if got := m.fetches(); len(got) != 0 {
		t.Errorf("the maker saw fetches %+v after return", got)
	}
}

func TestTheListingHasThePlaceThenFetchThenTheRelayedSets(t *testing.T) {
	// A client that asks for no harness set is offered the place, fetch and the relayed sets.
	r := clientAsking(t, newBox(t, testOptions(newFakeMaker(t))))
	want := []handshake.SetID{
		{ID: PlaceSetID, Version: PlaceSetVersion},
		{ID: FetchSetID, Version: FetchSetVersion},
		{ID: toolset.StandardID, Version: toolset.StandardVersion},
	}
	if got := r.Sets(); !slices.Equal(got, want) {
		t.Errorf("the sets are %v; want %v", got, want)
	}
}
