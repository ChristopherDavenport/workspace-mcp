package connect

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ChristopherDavenport/agenttool"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/offer"
)

// withoutTasks is a client of s that takes no tasks, in memory.
func (s executorServer) withoutTasks(t *testing.T) *Remote {
	t.Helper()
	st, ct := sdk.NewInMemoryTransports()
	ss, err := s.srv.Connect(context.Background(), st, nil)
	if err != nil {
		t.Fatal(err)
	}
	r, err := Connect(context.Background(), ct, ConnectOptions{Name: "workspace-mcp", Version: "test", NoTasks: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close(); ss.Close() })
	return r
}

// actionsOf are the actions x's background tool offers.
func actionsOf(t *testing.T, x Executor) []string {
	t.Helper()
	list, err := x.Tools(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(list, func(tl Tool) bool { return tl.Name() == "background" })
	if i < 0 {
		t.Fatal("no background tool")
	}
	return actionsIn(t, list[i].Definition.Parameters)
}

func actionsIn(t *testing.T, schema json.RawMessage) []string {
	t.Helper()
	var s struct {
		Properties struct {
			Action struct {
				Enum []string `json:"enum"`
			} `json:"action"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(schema, &s); err != nil {
		t.Fatal(err)
	}
	return s.Properties.Action.Enum
}

// everyAction are the actions of a session that takes no tasks.
var everyAction = []string{"start", "list", "output", "wait", "stop"}

// A client that takes no tasks starts, lists, reads, waits for and stops a
// process with the schema it is served, in memory and over HTTP. One that takes
// them is offered start alone.
func TestAClientWithoutTasksHasItsProcessesInHand(t *testing.T) {
	for _, c := range []struct {
		name string
		dial func(t *testing.T, s executorServer) *Remote
	}{
		{"in memory", func(t *testing.T, s executorServer) *Remote { return s.withoutTasks(t) }},
		{"over HTTP", func(t *testing.T, s executorServer) *Remote {
			return dialHTTP(t, s.serveHTTP(t).URL, offer.KeepAlive)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := newServer(t)
			r := c.dial(t, s)
			if got := actionsOf(t, r); !slices.Equal(got, everyAction) {
				t.Fatalf("offered %v, want %v", got, everyAction)
			}
			do := func(args string, want ...string) {
				t.Helper()
				res, err := r.Call(context.Background(), Call{Tool: "background", Call: agenttool.Call{ID: "b1", Args: json.RawMessage(args)}})
				if err != nil || res.Task != nil {
					t.Fatalf("%s: task %v, %v", args, res.Task, err)
				}
				for _, w := range want {
					if !strings.Contains(res.Output.String(), w) {
						t.Errorf("%s = %q, want %q in it", args, res.Output.String(), w)
					}
				}
			}
			do(`{"action":"start","command":"while [ ! -e go ]; do sleep 0.05; done; echo done"}`, "[1] running for")
			do(`{"action":"start","command":"echo two; sleep 30"}`, "[2] running for")
			do(`{"action":"list"}`, "[1] running for", "[2] running for")
			do(`{"action":"output","id":1}`, "[1] running for")
			do(`{"action":"stop","id":2}`, "[2]")
			if err := os.WriteFile(filepath.Join(s.dir, "go"), nil, 0o644); err != nil {
				t.Fatal(err)
			}
			do(`{"action":"wait","id":1,"timeout_seconds":30}`, "[1] exited 0", "done")
		})
	}
	r, _ := newServer(t).remote(t)
	if got := actionsOf(t, r); !slices.Equal(got, []string{"start"}) {
		t.Errorf("a client with tasks is offered %v, want start alone", got)
	}
}

// A client is offered the form its calls will have: one that declares tasks at
// the initialize of a protocol without them never gets one, so it is offered
// every action, as is one of the newer protocol that declares none.
func TestTheFormAClientIsOfferedIsTheOneItsCallsHave(t *testing.T) {
	declared := map[string]any{"io.modelcontextprotocol/tasks": map[string]any{}}
	for _, c := range []struct {
		name, version string
		extensions    map[string]any
		want          []string
		task          bool
	}{
		{name: "2025-11-25, tasks declared", version: "2025-11-25", extensions: declared, want: everyAction},
		{name: "2025-11-25, none declared", version: "2025-11-25", want: everyAction},
		{name: "2026-07-28, tasks declared", version: "2026-07-28", extensions: declared, want: []string{"start"}, task: true},
		{name: "2026-07-28, none declared", version: "2026-07-28", want: everyAction},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			st, ct := sdk.NewInMemoryTransports()
			ss, err := newServer(t).srv.Connect(ctx, st, nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { ss.Close() })
			cs, err := sdk.NewClient(&sdk.Implementation{Name: "raw", Version: "test"},
				&sdk.ClientOptions{Capabilities: &sdk.ClientCapabilities{Extensions: c.extensions}}).
				Connect(ctx, ct, &sdk.ClientSessionOptions{ProtocolVersion: c.version})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { cs.Close() })
			if got := cs.InitializeResult().ProtocolVersion; got != c.version {
				t.Fatalf("the session speaks %s", got)
			}
			list, err := cs.ListTools(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			i := slices.IndexFunc(list.Tools, func(tl *sdk.Tool) bool { return tl.Name == "background" })
			if i < 0 {
				t.Fatal("no background tool")
			}
			schema, err := json.Marshal(list.Tools[i].InputSchema)
			if err != nil {
				t.Fatal(err)
			}
			if got := actionsIn(t, schema); !slices.Equal(got, c.want) {
				t.Errorf("offered %v, want %v", got, c.want)
			}
			// What it is offered answers: list does exactly where no call is a task.
			res, err := cs.CallTool(ctx, &sdk.CallToolParams{Name: "background", Arguments: map[string]any{"action": "list"}})
			if c.task {
				if err == nil && !res.IsError {
					t.Error("list answered for a client that takes tasks")
				}
				return
			}
			if err != nil || res.IsError {
				t.Errorf("list = %+v, %v", res, err)
			}
		})
	}
}
