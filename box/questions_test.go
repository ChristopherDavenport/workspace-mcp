package box

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/ChristopherDavenport/agenttool"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/connect"
	"github.com/ChristopherDavenport/workspace-mcp/offer"
	"github.com/ChristopherDavenport/workspace-mcp/tools"
	"github.com/ChristopherDavenport/workspace-mcp/toolset"
)

// A relayed tool of the place that asks reaches an outer client with
// QuestionsAsResults as that client's own result, through the box, whose
// client of the place leaves the option off; and the answer reaches the
// place's tool.
func TestAQuestionOfThePlaceIsTheOuterClientsResult(t *testing.T) {
	var mu sync.Mutex
	var saw []string
	asking := func(toolset.Env) (toolset.Set, error) {
		return toolset.Set{ID: "test/ask", Version: "1", Tools: []agenttool.Tool{
			agenttool.NewFunc("ask", "Ask.", json.RawMessage(`{"type":"object"}`), func(ctx context.Context, _ agenttool.Call) (agenttool.Result, error) {
				e, ok := agenttool.ElicitorFrom(ctx)
				if !ok {
					return agenttool.Text("nobody to ask"), nil
				}
				a, err := e(ctx, agenttool.Elicitation{Message: "Which?", Schema: json.RawMessage(`{"type":"object","properties":{"pick":{"type":"string"}}}`)})
				if err != nil {
					return agenttool.Result{}, err
				}
				mu.Lock()
				saw = append(saw, string(a.Action)+" "+string(a.Content))
				mu.Unlock()
				return agenttool.Text("asked in the place"), nil
			}),
		}}, nil
	}
	sets := []toolset.Builder{toolset.Standard(), asking}
	dir, ws := localDir(t)
	inner, err := offer.NewServer(offer.ServeOptions{Name: "place", Version: "test", Processes: true},
		toolset.Env{Workspace: ws, Files: tools.NewFiles(ws)}, sets...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { inner.Close() })
	o := testOptions(&fakeMaker{dir: dir, inner: inner})
	o.Sets = sets
	srv := newBox(t, o)

	st, ct := sdk.NewInMemoryTransports()
	if _, err := srv.Connect(context.Background(), st); err != nil {
		t.Fatal(err)
	}
	r, err := connect.Connect(context.Background(), ct, connect.ConnectOptions{Name: "client", Version: "test", Sets: askHarness, QuestionsAsResults: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	if _, err := mk(t, r, `{}`); err != nil {
		t.Fatal(err)
	}

	res, err := r.Call(bounded(t), call("ask", `{}`))
	out := res.Output.String()
	m := regexp.MustCompile(`question ("[^"]*"):(?s:.*)"request":"([0-9a-f]+)"`).FindStringSubmatch(out)
	if err != nil || m == nil || !strings.Contains(out, "Which?") {
		t.Fatalf("ask = %q, %v; want the question and a token", out, err)
	}
	res, err = r.Call(bounded(t), call("ask", `{"mcp_continue":{"request":"`+m[2]+`","answers":{`+m[1]+`:{"action":"accept","content":{"pick":"b"}}}}}`))
	if err != nil || !strings.Contains(res.Output.String(), "asked in the place") {
		t.Fatalf("the answer = %q, %v", res.Output.String(), err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(saw) != 1 || saw[0] != `accept {"pick":"b"}` {
		t.Errorf("the place's tool saw %q", saw)
	}
}
