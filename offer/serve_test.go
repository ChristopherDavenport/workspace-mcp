package offer

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agenttool"
	"github.com/ChristopherDavenport/agenttool/mcpserver"
	workspace "github.com/ChristopherDavenport/agentworkspace"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/connect"
	"github.com/ChristopherDavenport/workspace-mcp/handshake"
	"github.com/ChristopherDavenport/workspace-mcp/tools"
	"github.com/ChristopherDavenport/workspace-mcp/toolset"
)

// These tests reach the server's own state, so they are here and not in
// connect's tests. The helpers are copies of connect's test helpers.

// bigFile is the size of big.txt, which limitServer writes.
const bigFile = 20000

// acmeSet is the ID of the set a test's tool belongs to.
const acmeSet = "acme/tools"

// toolEnv is a local workspace in a fresh directory, and the tools'
// view of it.
func toolEnv(t *testing.T) toolset.Env {
	t.Helper()
	ws, err := workspace.NewLocal(t.TempDir(), tools.DefaultEnv(nil))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ws.Close() })
	return toolset.Env{Workspace: ws, Files: tools.NewFiles(ws)}
}

// plain is a tool that claims nothing.
func plain(name string, opts ...agenttool.Option) agenttool.Tool {
	return agenttool.NewFunc(name, "A plain tool.", json.RawMessage(`{"type":"object"}`),
		func(_ context.Context, c agenttool.Call) (agenttool.Result, error) {
			return agenttool.Text(name + " ran " + string(c.Args)), nil
		}, opts...)
}

// testDescriptor is the workspace descriptor the tests serve.
func testDescriptor(root string) workspace.Descriptor {
	return workspace.Descriptor{Kind: workspace.KindContainer, Ref: "box", Host: "build-host", Instance: "c0ffee", Root: root}
}

// warned collects a client's warnings.
type warned struct {
	mu    sync.Mutex
	lines []string
}

func (w *warned) warn(line string) {
	w.mu.Lock()
	w.lines = append(w.lines, line)
	w.mu.Unlock()
}

func (w *warned) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return strings.Join(w.lines, "\n")
}

// fake is an MCP server that says what it is told: exp as its
// experimental capabilities (nil for none), and tools served by
// mcpserver (which answers the facts method) or, with plainSDK, by the
// SDK alone (which does not).
func fake(t *testing.T, exp map[string]any, plainSDK bool, tools ...agenttool.Tool) *sdk.Server {
	t.Helper()
	srv := sdk.NewServer(&sdk.Implementation{Name: "fake", Version: "1"}, &sdk.ServerOptions{
		Capabilities: &sdk.ServerCapabilities{Experimental: exp, Tools: &sdk.ToolCapabilities{}},
	})
	if plainSDK {
		for _, tl := range tools {
			sdk.AddTool(srv, &sdk.Tool{Name: tl.Name(), InputSchema: map[string]any{"type": "object"}},
				func(context.Context, *sdk.CallToolRequest, struct{}) (*sdk.CallToolResult, struct{}, error) {
					return &sdk.CallToolResult{}, struct{}{}, nil
				})
		}
		return srv
	}
	if err := mcpserver.AddTools(srv, tools...); err != nil {
		t.Fatal(err)
	}
	return srv
}

// limitServer is NewServer with the standard set and sets, at each
// session's read limit under ceiling, over a fresh directory holding
// big.txt.
func limitServer(t *testing.T, ceiling int64, sets ...toolset.Builder) (*Server, string) {
	t.Helper()
	dir := t.TempDir()
	line := strings.Repeat("x", 99) + "\n"
	if err := os.WriteFile(filepath.Join(dir, "big.txt"), []byte(strings.Repeat(line, bigFile/len(line))), 0o644); err != nil {
		t.Fatal(err)
	}
	ws, err := workspace.NewLocal(dir, tools.DefaultEnv(nil))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ws.Close() })
	srv, err := NewServer(ServeOptions{Name: "workspace-mcp", Version: "test", Descriptor: testDescriptor(ws.Root()), MaxReadBytes: ceiling, Processes: true},
		toolset.Env{Workspace: ws, Files: tools.NewFiles(ws)}, append([]toolset.Builder{toolset.Standard()}, sets...)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	return srv, dir
}

// connectAsking is connect.Connect to srv in memory, asking for asked.
func connectAsking(t *testing.T, srv *Server, asked int64) (*connect.Remote, *warned) {
	t.Helper()
	ctx := context.Background()
	st, ct := sdk.NewInMemoryTransports()
	ss, err := srv.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ss.Close() })
	var w warned
	r, err := connect.Connect(ctx, ct, connect.ConnectOptions{Name: "workspace-mcp", Version: "test", Warn: w.warn, MaxReadBytes: asked})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	return r, &w
}

// TestReadLimit pins readLimit: a session reads at what it asked, up to
// the ceiling, and at the default when it asked nothing.
func TestReadLimit(t *testing.T) {
	for _, tc := range []struct {
		ceiling, asked int64
		ok             bool
		want           int64
	}{
		{4096, 0, false, 4096},
		{4096, 1024, true, 1024},
		{4096, 8192, true, 4096},
		{4096, 0, true, 4096},
		{tools.DefaultMaxRead, 0, true, tools.DefaultMaxRead},
		{8 << 20, 0, true, tools.DefaultMaxRead},
		{8 << 20, -5, true, tools.DefaultMaxRead},
		{8 << 20, 0, false, 8 << 20},
	} {
		if got := readLimit(tc.ceiling, tc.asked, tc.ok); got != tc.want {
			t.Errorf("readLimit(%d, %d, %v) = %d, want %d", tc.ceiling, tc.asked, tc.ok, got, tc.want)
		}
	}
}

// An executor older than the read limit says none: a session that set
// one is told that it does not reach the executor's tools, and one that
// left the default is told nothing.
func TestAnOlderExecutorIsWarnedOfWhenTheSessionSetALimit(t *testing.T) {
	for _, tc := range []struct {
		name  string
		asked int64
		warns bool
	}{
		{"a limit", 4096, true},
		{"the default", 0, false},
		{"the default, set", tools.DefaultMaxRead, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := toolEnv(t)
			srv, err := NewServer(ServeOptions{Name: "fake", Version: "1"}, env, toolset.Standard())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { srv.Close() })
			x, c, err := srv.build(srv.ceiling, false, nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { x.Close() })
			// What an executor said before the field.
			c.MaxReadBytes = 0
			old := fake(t, map[string]any{handshake.Key: c}, false, x.Inner()...)
			ctx := context.Background()
			st, ct := sdk.NewInMemoryTransports()
			ss, err := old.Connect(ctx, st, nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { ss.Close() })
			var w warned
			r, err := connect.Connect(ctx, ct, connect.ConnectOptions{Name: "workspace-mcp", Version: "test", Warn: w.warn, MaxReadBytes: tc.asked})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { r.Close() })
			got := w.String()
			if warns := strings.Contains(got, "older than the read limit") && strings.Contains(got, "fake 1"); warns != tc.warns || (!tc.warns && got != "") {
				t.Errorf("warned %q, want a warning: %v", got, tc.warns)
			}
		})
	}
}

// A client that ends its session before the server is closed leaves the
// close of its tools to the server, whose Close says what failed in it.
func TestCloseGivesTheErrorOfAnEndedSessionsTools(t *testing.T) {
	left := errors.New("a command may still run")
	var built atomic.Int32
	srv, _ := limitServer(t, 0, func(toolset.Env) (toolset.Set, error) {
		// The first is NewServer's own check.
		first := built.Add(1) == 1
		return toolset.Set{ID: acmeSet, Version: "1", Tools: []agenttool.Tool{plain("held", agenttool.WithCloser(func() error {
			if first {
				return nil
			}
			return left
		}))}}, nil
	})
	ctx := context.Background()
	st, ct := sdk.NewInMemoryTransports()
	ss, err := srv.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	r, err := connect.Connect(ctx, ct, connect.ConnectOptions{Name: "workspace-mcp", Version: "test"})
	if err != nil {
		t.Fatal(err)
	}
	r.Close()
	ss.Close()
	ss.Wait()
	for range 2 {
		if err := srv.Close(); !errors.Is(err, left) {
			t.Errorf("Close: %v, want %v", err, left)
		}
	}
}

// Each session's tools are built for it and closed when it ends, so
// that many sessions leave none behind; Close closes the tools of the
// sessions still open.
func TestASessionsToolsAreClosedWithIt(t *testing.T) {
	var built, closed atomic.Int32
	closing := func(toolset.Env) (toolset.Set, error) {
		built.Add(1)
		return toolset.Set{ID: acmeSet, Version: "1", Tools: []agenttool.Tool{plain("held", agenttool.WithCloser(func() error { closed.Add(1); return nil }))}}, nil
	}
	srv, _ := limitServer(t, 0, closing)
	const sessions = 25
	for i := range sessions {
		ctx := context.Background()
		st, ct := sdk.NewInMemoryTransports()
		ss, err := srv.Connect(ctx, st, nil)
		if err != nil {
			t.Fatal(err)
		}
		r, err := connect.Connect(ctx, ct, connect.ConnectOptions{Name: "workspace-mcp", Version: "test", MaxReadBytes: int64(4096 * (i + 1))})
		if err != nil {
			t.Fatal(err)
		}
		r.Close()
		ss.Close()
	}
	deadline := time.Now().Add(10 * time.Second)
	for closed.Load() != built.Load() || len(srv.Sessions()) != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("built %d, closed %d, %d sessions open", built.Load(), closed.Load(), len(srv.Sessions()))
		}
		time.Sleep(10 * time.Millisecond)
	}
	// NewServer's check, and one build per session.
	if n := built.Load(); n != sessions+1 {
		t.Errorf("built %d times, want %d", n, sessions+1)
	}

	connectAsking(t, srv, 0)
	before := closed.Load()
	if err := srv.Close(); err != nil {
		t.Fatal(err)
	}
	if closed.Load() != before+1 {
		t.Errorf("Close closed %d tools, want the open session's 1", closed.Load()-before)
	}
	st, _ := sdk.NewInMemoryTransports()
	if _, err := srv.Connect(context.Background(), st, nil); !errors.Is(err, errServerClosed) {
		t.Errorf("a session after Close: %v", err)
	}
}
