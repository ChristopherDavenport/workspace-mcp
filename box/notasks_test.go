package box

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"
	"testing"

	workspace "github.com/ChristopherDavenport/agentworkspace"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/connect"
	"github.com/ChristopherDavenport/workspace-mcp/tools"
	"github.com/ChristopherDavenport/workspace-mcp/toolset"
)

// withoutTasks is a client of srv that takes no tasks.
func withoutTasks(t *testing.T, srv *Server) cli {
	t.Helper()
	st, ct := sdk.NewInMemoryTransports()
	if _, err := srv.Connect(context.Background(), st); err != nil {
		t.Fatal(err)
	}
	r, err := connect.Connect(context.Background(), ct, connect.ConnectOptions{Name: "client", Version: "test", Sets: askHarness, NoTasks: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	return cli{t: t, r: r}
}

// inHand starts, lists, reads, waits for and stops a process of c's place with
// the background tool alone.
func inHand(t *testing.T, c cli) {
	t.Helper()
	for _, step := range []struct{ args, want string }{
		{`{"action":"start","command":"while [ ! -e go ]; do sleep 0.05; done; echo done"}`, `\[1\] running for`},
		{`{"action":"start","command":"sleep 30"}`, `\[2\] running for`},
		{`{"action":"list"}`, `\[1\] running for .*\n\[2\] running for`},
		{`{"action":"output","id":1}`, `\[1\] running for`},
		{`{"action":"stop","id":2}`, `\[2\] `},
	} {
		if got := c.must("background", step.args); !regexp.MustCompile(step.want).MatchString(got) {
			t.Errorf("%s = %q, want %s", step.args, got, step.want)
		}
	}
	c.must("write", `{"path":"go","content":""}`)
	if got := c.must("background", `{"action":"wait","id":1,"timeout_seconds":30}`); !strings.Contains(got, "[1] exited 0") || !strings.Contains(got, "done") {
		t.Errorf("wait = %q", got)
	}
}

// A client of the box that takes no tasks has the processes of its place in
// hand, however the session came to the place.
func TestAClientWithoutTasksHasThePlacesProcessesInHand(t *testing.T) {
	t.Run("made", func(t *testing.T) {
		c := withoutTasks(t, newPlacesKit(t, nil).srv)
		got(t, c, toolMake, `{}`)
		inHand(t, c)
	})
	t.Run("derived", func(t *testing.T) {
		k := newPlacesKit(t, nil)
		_, from := k.place()
		c := withoutTasks(t, k.srv)
		got(t, c, toolDerive, `{"from":"`+from+`"}`)
		inHand(t, c)
	})
	t.Run("reopened", func(t *testing.T) {
		k := newPlacesKit(t, nil)
		_, from := k.place()
		id := k.rested(from)
		c := withoutTasks(t, k.srv)
		c.must(toolReopen, byID(id))
		if k.state(id) == workspace.StateResting {
			t.Fatal("the place is at rest")
		}
		inHand(t, c)
	})
}

// definitions are the definitions of the tools x lists, by name.
func definitions(t *testing.T, x connect.Executor) map[string]string {
	t.Helper()
	list, err := x.Tools(bounded(t))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, tl := range list {
		b, err := json.Marshal(tl.Definition)
		if err != nil {
			t.Fatal(err)
		}
		out[tl.Name()] = string(b)
	}
	return out
}

// The box serves a session the listing for its client, before its place exists
// and after, beside a session of the other kind: the one with tasks is offered
// what tools.Process alone gives, and only background differs.
func TestTheBoxServesTheListingOfItsSessionsClient(t *testing.T) {
	srv := newPlacesKit(t, nil).srv
	with, without := cli{t: t, r: client(t, srv)}, withoutTasks(t, srv)
	_, ws := localDir(t)
	f := tools.NewFiles(ws)
	check := func(when string) {
		t.Helper()
		a, b := definitions(t, with.r), definitions(t, without.r)
		if len(a) != len(b) {
			t.Errorf("%s: %d tools with tasks and %d without", when, len(a), len(b))
		}
		for name := range a {
			if (a[name] == b[name]) == (name == "background") {
				t.Errorf("%s: %s is\n%s\nwith tasks and\n%s\nwithout", when, name, a[name], b[name])
			}
		}
		for _, c := range []struct {
			got string
			of  []tools.ProcessOption
		}{{a["background"], nil}, {b["background"], []tools.ProcessOption{tools.WithoutTasks()}}} {
			var def struct {
				Description string `json:"description"`
			}
			if err := json.Unmarshal([]byte(c.got), &def); err != nil {
				t.Fatal(err)
			}
			if want := tools.Process(f, 0, c.of...).Description(); def.Description != want {
				t.Errorf("%s: background is described as\n%s\nwant\n%s", when, def.Description, want)
			}
		}
	}
	check("before a place")
	got(t, without, toolMake, `{}`)
	check("with a place")
}

// A place whose offering serves the listing of the other kind of client is not
// the one the session was served.
func TestAPlacesListingIsComparedWithItsSessions(t *testing.T) {
	rel, err := newRelay([]toolset.Builder{toolset.Standard()}, tools.DefaultMaxRead)
	if err != nil {
		t.Fatal(err)
	}
	_, x := placeOffering(t)
	if _, err := sameListing(rel, false, x, false); err != nil {
		t.Errorf("a place served with tasks, to a session with them: %v", err)
	}
	if _, err := sameListing(rel, true, x, false); err == nil || !strings.Contains(err.Error(), "background") {
		t.Errorf("a place served with tasks, to a session without: %v, want a difference in background", err)
	}
}
