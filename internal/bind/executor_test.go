package bind

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ChristopherDavenport/agenttool"

	"github.com/ChristopherDavenport/workspace-mcp/toolset"
)

// namedTool is a tool of name whose close counts into closed.
func namedTool(name string, closed *atomic.Int32) agenttool.Tool {
	return agenttool.NewFunc(name, "A tool.", json.RawMessage(`{"type":"object"}`),
		func(context.Context, agenttool.Call) (agenttool.Result, error) { return agenttool.Text(name), nil },
		agenttool.WithCloser(func() error { closed.Add(1); return nil }))
}

// setOf is a builder of the set id at version, with tools.
func setOf(id, version string, tools ...agenttool.Tool) toolset.Builder {
	return func(toolset.Env) (toolset.Set, error) {
		return toolset.Set{ID: id, Version: version, Tools: tools}, nil
	}
}

// TestBuildRefusesWhatCannotBeServed: a set with no ID or no version, two
// sets with one ID, and two tools of one name, across sets or within one,
// are refused, each with the error that names what is wrong.
func TestBuildRefusesWhatCannotBeServed(t *testing.T) {
	var closed atomic.Int32
	for _, tc := range []struct {
		name     string
		builders []toolset.Builder
		want     string
	}{
		{"a set with no ID", []toolset.Builder{setOf("", "1")}, "a tool set with no ID"},
		{"a set with no version", []toolset.Builder{setOf("acme/tools", "")}, "set acme/tools: no version"},
		{"two sets with one ID", []toolset.Builder{
			setOf("acme/tools", "1", namedTool("a", &closed)),
			setOf("acme/tools", "2", namedTool("b", &closed)),
		}, "two tool sets with the ID acme/tools"},
		{"a tool named in two sets", []toolset.Builder{
			setOf("acme/tools", "1", namedTool("read", &closed)),
			setOf("other/tools", "1", namedTool("read", &closed)),
		}, `two tools named "read", of the sets acme/tools and other/tools`},
		{"a tool named twice in one set", []toolset.Builder{
			setOf("acme/tools", "1", namedTool("read", &closed), namedTool("read", &closed)),
		}, `two tools named "read", both of the set acme/tools`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x, err := Build(toolset.Env{}, tc.builders...)
			if err == nil || err.Error() != tc.want {
				t.Fatalf("Build = %v, %v; want the error %q", x, err, tc.want)
			}
		})
	}
}

// TestBuildClosesTheToolsOfASetItRefuses: a refused set's tools are closed,
// and so are the tools of the sets built before it, once each.
func TestBuildClosesTheToolsOfASetItRefuses(t *testing.T) {
	var closed atomic.Int32
	first := setOf("acme/tools", "1", namedTool("read", &closed))
	second := setOf("other/tools", "1", namedTool("read", &closed), namedTool("ls", &closed))
	if _, err := Build(toolset.Env{}, first, second); err == nil {
		t.Fatal("Build accepted two tools named read")
	}
	if n := closed.Load(); n != 3 {
		t.Errorf("closed %d tools, want 3: the first set's read, and the refused set's read and ls", n)
	}
}

func TestASetsOwnCloseRunsOnceWhenTheExecutorCloses(t *testing.T) {
	var order []string
	mk := func(id string) toolset.Builder {
		return func(toolset.Env) (toolset.Set, error) {
			return toolset.Set{ID: id, Version: "1", Close: func() error { order = append(order, id); return nil }}, nil
		}
	}
	x, err := Build(toolset.Env{}, mk("a"), mk("b"))
	if err != nil {
		t.Fatal(err)
	}
	if len(order) != 0 {
		t.Fatalf("closed early: %v", order)
	}
	if err := x.Close(); err != nil || x.Close() != nil {
		t.Fatalf("close: %v", err)
	}
	if strings.Join(order, "") != "ba" {
		t.Errorf("the sets closed %v; want each once, the last added first", order)
	}
	// A set that is refused is closed, and the build fails.
	var closed bool
	_, err = Build(toolset.Env{}, func(toolset.Env) (toolset.Set, error) {
		return toolset.Set{Version: "1", Close: func() error { closed = true; return nil }}, nil
	})
	if err == nil || !closed {
		t.Errorf("a refused set: %v, closed %v", err, closed)
	}
}

// A harness set is built and closed like any, but an executor serves it only for the sets
// asked for: its tools leave Sets, Records, Inner and Tools, and a call, claim or task of
// one is refused with ErrHidden. The set carries its mark into the offering's SetID.
func TestAHarnessSetIsHiddenUntilAsked(t *testing.T) {
	mk := func(id string, harness bool, name string) toolset.Builder {
		return func(toolset.Env) (toolset.Set, error) {
			tl := agenttool.NewFunc(name, "d", json.RawMessage(`{"type":"object"}`),
				func(context.Context, agenttool.Call) (agenttool.Result, error) { return agenttool.Text("ok"), nil })
			return toolset.Set{ID: id, Version: "1", Harness: harness, Tools: []agenttool.Tool{tl}}, nil
		}
	}
	x, err := Build(toolset.Env{}, mk("a/open", false, "open"), mk("a/closed", true, "closed"))
	if err != nil {
		t.Fatal(err)
	}
	defer x.Close()
	names := func() []string {
		var out []string
		for _, r := range x.Records() {
			out = append(out, r.Name())
		}
		return out
	}
	if got := names(); !slices.Equal(got, []string{"open"}) || len(x.Sets()) != 1 || len(x.Inner()) != 1 || x.Serves("a/closed") || !x.Hidden("closed") || x.Hidden("open") {
		t.Errorf("before an ask: %v %v", got, x.Sets())
	}
	if _, err := x.Call(context.Background(), Call{Tool: "closed", Call: agenttool.Call{ID: "1", Args: json.RawMessage(`{}`)}}); !errors.Is(err, ErrHidden) {
		t.Errorf("a call of a hidden tool: %v", err)
	}
	if _, err := x.Facts(context.Background(), Call{Tool: "closed"}); !errors.Is(err, ErrHidden) {
		t.Errorf("a claim of a hidden tool: %v", err)
	}
	x.Ask("a/closed")
	got := x.Sets()
	if n := names(); !slices.Equal(n, []string{"open", "closed"}) || len(got) != 2 || !got[1].Harness || !x.Serves("a/closed") || len(x.Inner()) != 2 {
		t.Errorf("after an ask: %v %v", n, got)
	}
	if _, err := x.Call(context.Background(), Call{Tool: "closed", Call: agenttool.Call{ID: "1", Args: json.RawMessage(`{}`)}}); err != nil {
		t.Errorf("a call after the ask: %v", err)
	}
}

func TestASetHasSomethingForAnothersTool(t *testing.T) {
	var closed atomic.Int32
	var seen []string
	never := func(context.Context, json.RawMessage) func(context.Context) string {
		t.Error("a set's own tool, or none, was given something beside")
		return nil
	}
	x, err := Build(toolset.Env{}, setOf("a", "1", namedTool("edit", &closed)), func(toolset.Env) (toolset.Set, error) {
		return toolset.Set{ID: "b", Version: "1", Tools: []agenttool.Tool{namedTool("ask", &closed)}, Beside: []toolset.Beside{
			{Tool: "edit", Around: func(_ context.Context, args json.RawMessage) func(context.Context) string {
				seen = append(seen, string(args))
				return func(context.Context) string { return "told after" }
			}},
			{Tool: "edit", Around: func(context.Context, json.RawMessage) func(context.Context) string { return nil }},
			{Tool: "edit"}, // gives nothing
			{Tool: "ask", Around: never},
			{Tool: "none such", Around: never},
		}}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := x.Call(context.Background(), Call{Tool: "ask", Call: agenttool.Call{ID: "0", Args: json.RawMessage(`{}`)}}); err != nil {
		t.Error(err)
	}
	res, err := x.Call(context.Background(), Call{Tool: "edit", Call: agenttool.Call{ID: "1", Args: json.RawMessage(`{"n":1}`)}})
	if err != nil || !strings.HasSuffix(res.Output.Text, "\ntold after") || len(seen) != 1 || seen[0] != `{"n":1}` {
		t.Errorf("the call gave %q, %v, seen %v", res.Output.Text, err, seen)
	}
	if err := x.Close(); err != nil || closed.Load() != 2 {
		t.Errorf("closed %d of 2, %v", closed.Load(), err)
	}
}
