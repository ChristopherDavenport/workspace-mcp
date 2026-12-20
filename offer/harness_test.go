package offer

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ChristopherDavenport/agenttool"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/connect"
	"github.com/ChristopherDavenport/workspace-mcp/handshake"
	"github.com/ChristopherDavenport/workspace-mcp/internal/bind"
	"github.com/ChristopherDavenport/workspace-mcp/toolset"
)

func setOf(id string, harness bool, tools ...agenttool.Tool) toolset.Builder {
	return func(toolset.Env) (toolset.Set, error) {
		return toolset.Set{ID: id, Version: "1", Harness: harness, Tools: tools}, nil
	}
}

// A harness set is built, but listed, offered and called only for a session that asked for
// it by ID; a call to its tool otherwise is refused in words that name no set, and the tool
// does not run.
func TestAHarnessSetIsServedOnlyToASessionThatAskedForItByID(t *testing.T) {
	for _, c := range []struct {
		name   string
		asks   []string
		served bool
	}{
		{"no ask", nil, false},
		{"the set asked for", []string{"acme/harness"}, true},
		{"another set asked for", []string{"acme/other"}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			var ran atomic.Int32
			secretive := agenttool.NewFunc("secretive", "x", json.RawMessage(`{"type":"object"}`),
				func(context.Context, agenttool.Call) (agenttool.Result, error) {
					ran.Add(1)
					return agenttool.Text("ran"), nil
				})
			srv, err := NewServer(ServeOptions{Name: "t", Version: "1"}, toolEnv(t),
				setOf("acme/harness", true, secretive), setOf(acmeSet, false, plain("open")))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { srv.Close() })
			st, ct := sdk.NewInMemoryTransports()
			ss, err := srv.Connect(context.Background(), st, nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { ss.Close() })
			cs, err := sdk.NewClient(&sdk.Implementation{Name: "c", Version: "1"}, &sdk.ClientOptions{
				Capabilities: &sdk.ClientCapabilities{Experimental: handshake.WithAsked(nil, handshake.Asked{Sets: c.asks})},
			}).Connect(context.Background(), ct, nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { cs.Close() })
			off, err := handshake.OfferingFrom(cs.InitializeResult().Capabilities.Experimental)
			if err != nil {
				t.Fatal(err)
			}
			if off.Serves("acme/harness") != c.served {
				t.Errorf("the offering says Serves = %v: %+v", off.Serves("acme/harness"), off.Sets)
			}
			if !off.Serves(acmeSet) {
				t.Errorf("the offering lost the unmarked set: %+v", off.Sets)
			}
			for _, tl := range off.Tools {
				if tl.Name == "secretive" && !c.served {
					t.Errorf("the offering names the tool: %+v", off.Tools)
				}
			}
			var listed []string
			for tl, err := range cs.Tools(context.Background(), nil) {
				if err != nil {
					t.Fatal(err)
				}
				listed = append(listed, tl.Name)
			}
			if slices.Contains(listed, "secretive") != c.served || !slices.Contains(listed, "open") {
				t.Errorf("listed %v", listed)
			}
			res, err := cs.CallTool(context.Background(), &sdk.CallToolParams{Name: "secretive", Arguments: map[string]any{}})
			if c.served {
				if err != nil || res.IsError || ran.Load() != 1 {
					t.Errorf("a call: %v %+v, ran %d", err, res, ran.Load())
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), bind.ErrHidden.Error()) || strings.Contains(err.Error(), "acme/") {
				t.Errorf("a call of a hidden tool: %v", err)
			}
			if ran.Load() != 0 {
				t.Error("the hidden tool ran")
			}
		})
	}
}

// The gate's key is a tool as its set built it: a tool of an unmarked set that has the same
// name as a hidden one cannot exist beside it (a session refuses two tools of one name), so a
// name taken from the request is never what is checked alone.
func TestTwoToolsOfOneNameAreRefusedWhetherOrNotOneIsHidden(t *testing.T) {
	_, err := NewServer(ServeOptions{Name: "t", Version: "1"}, toolEnv(t),
		setOf("acme/harness", true, plain("dup")), setOf(acmeSet, false, plain("dup")))
	if err == nil || !strings.Contains(err.Error(), "two tools named") {
		t.Errorf("two tools of one name: %v", err)
	}
}

// connect's executor over a harness set: Serves answers from what was served.
func TestRemoteServesAnswersFromTheFilteredOffering(t *testing.T) {
	srv, err := NewServer(ServeOptions{Name: "t", Version: "1"}, toolEnv(t), setOf("acme/harness", true, plain("secretive")))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	for _, asks := range [][]string{nil, {"acme/harness"}} {
		st, ct := sdk.NewInMemoryTransports()
		ss, err := srv.Connect(context.Background(), st, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { ss.Close() })
		r, err := connect.Connect(context.Background(), ct, connect.ConnectOptions{Name: "c", Version: "1", Sets: asks})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { r.Close() })
		if got := r.Serves("acme/harness"); got != (len(asks) > 0) {
			t.Errorf("asking %v: Serves = %v", asks, got)
		}
	}
}
