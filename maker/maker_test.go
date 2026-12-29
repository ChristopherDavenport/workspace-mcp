package maker_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agenttool"
	workspace "github.com/ChristopherDavenport/agentworkspace"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/connect"
	"github.com/ChristopherDavenport/workspace-mcp/maker"
	"github.com/ChristopherDavenport/workspace-mcp/offer"
	"github.com/ChristopherDavenport/workspace-mcp/tools"
	"github.com/ChristopherDavenport/workspace-mcp/toolset"
)

// fake is a workspace.Maker that records the calls it is given. A method
// whose function is nil returns its zero value.
type fake struct {
	mu    sync.Mutex
	names []string // the methods called, in order
	last  any      // the arguments of the last call

	make     func(context.Context, workspace.MakeRequest) (workspace.Made, error)
	fetch    func(context.Context, string, workspace.FetchRequest) (workspace.FetchResult, error)
	ret      func(context.Context, string) (workspace.Returned, error)
	discards func(context.Context, string) (workspace.DiscardList, error)
	status   func(context.Context, string) (workspace.PlaceStatus, error)
	abandon  func(context.Context, string) (workspace.Returned, error)
	sweep    func(context.Context) ([]workspace.Swept, error)
}

func (f *fake) note(name string, args any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.names = append(f.names, name)
	f.last = args
}

func (f *fake) Make(ctx context.Context, req workspace.MakeRequest) (workspace.Made, error) {
	f.note("make", req)
	if f.make == nil {
		return workspace.Made{}, nil
	}
	return f.make(ctx, req)
}

type fetchArgs struct {
	ID  string
	Req workspace.FetchRequest
}

func (f *fake) Fetch(ctx context.Context, id string, req workspace.FetchRequest) (workspace.FetchResult, error) {
	f.note("fetch", fetchArgs{id, req})
	if f.fetch == nil {
		return workspace.FetchResult{}, nil
	}
	return f.fetch(ctx, id, req)
}

func (f *fake) Return(ctx context.Context, id string) (workspace.Returned, error) {
	f.note("return", id)
	if f.ret == nil {
		return workspace.Returned{}, nil
	}
	return f.ret(ctx, id)
}

func (f *fake) Discards(ctx context.Context, id string) (workspace.DiscardList, error) {
	f.note("discards", id)
	if f.discards == nil {
		return workspace.DiscardList{}, nil
	}
	return f.discards(ctx, id)
}

func (f *fake) Status(ctx context.Context, id string) (workspace.PlaceStatus, error) {
	f.note("status", id)
	if f.status == nil {
		return workspace.PlaceStatus{}, nil
	}
	return f.status(ctx, id)
}

func (f *fake) Abandon(ctx context.Context, id string) (workspace.Returned, error) {
	f.note("abandon", id)
	if f.abandon == nil {
		return workspace.Returned{}, nil
	}
	return f.abandon(ctx, id)
}

func (f *fake) Sweep(ctx context.Context) ([]workspace.Swept, error) {
	f.note("sweep", nil)
	if f.sweep == nil {
		return nil, nil
	}
	return f.sweep(ctx)
}

// testEnv is the environment the offering's sets are built over: a local
// workspace in a directory of its own.
func testEnv(t *testing.T) toolset.Env {
	t.Helper()
	ws, err := workspace.NewLocal(t.TempDir(), tools.DefaultEnv(nil))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ws.Close() })
	return toolset.Env{Workspace: ws, Files: tools.NewFiles(ws)}
}

// inProcess is connect.Maker over connect.InProcess: no wire.
func inProcess(t *testing.T, set ...toolset.Builder) workspace.Maker {
	t.Helper()
	return connect.Maker(inProcessExecutor(t, set...))
}

// inProcessExecutor is the executor of the set in process, which a call
// with raw arguments goes through.
func inProcessExecutor(t *testing.T, set ...toolset.Builder) connect.Executor {
	t.Helper()
	x, err := connect.InProcessAsking([]string{connect.MakerSetID}, testEnv(t), set...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { x.Close() })
	return x
}

// overMCP is connect.Maker over a real MCP server: offer.NewServer serving
// the set, and connect.Connect over an in-memory transport.
func overMCP(t *testing.T, set ...toolset.Builder) workspace.Maker {
	t.Helper()
	return connect.Maker(overMCPExecutor(t, set...))
}

// overMCPExecutor is the executor of the set over that same MCP server.
func overMCPExecutor(t *testing.T, set ...toolset.Builder) connect.Executor {
	t.Helper()
	ctx := context.Background()
	srv, err := offer.NewServer(offer.ServeOptions{Name: "maker-test", Version: "test"}, testEnv(t), set...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	st, ct := sdk.NewInMemoryTransports()
	ss, err := srv.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ss.Close() })
	r, err := connect.Connect(ctx, ct, connect.ConnectOptions{Name: "maker-test", Version: "test", Sets: []string{connect.MakerSetID}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	return r
}

// transports are the two ways a client reaches the offering, which must
// answer alike.
var transports = []struct {
	name string
	open func(*testing.T, ...toolset.Builder) workspace.Maker
}{
	{"in-process", inProcess},
	{"over-mcp", overMCP},
}

// executors are the same two ways as executors, for a call whose raw
// arguments the typed methods cannot send.
var executors = []struct {
	name string
	open func(*testing.T, ...toolset.Builder) connect.Executor
}{
	{"in-process", inProcessExecutor},
	{"over-mcp", overMCPExecutor},
}

// wrap is a method's two results as one pair, so a case can name any of
// them.
func wrap[T any](v T, err error) (any, error) { return v, err }

func made() workspace.Made {
	return workspace.Made{
		ID:         "p1",
		Workdir:    "svc",
		Descriptor: workspace.Descriptor{Kind: workspace.KindContainer, Ref: "box", Root: "/work/repo"},
		Repos:      []workspace.Repo{{Path: ".", Head: "abc123", Branch: "main", Remote: "https://example.com/repo.git"}},
		DeepDirs:   2,
		FetchHosts: map[string][]string{"go": {"proxy.golang.org"}},
		Notes:      []string{"left out: .env"},
	}
}

func partialReturn() workspace.Returned {
	return workspace.Returned{
		Repos: []workspace.ReturnedRepo{
			{Path: ".", Branch: "workspace/p1/main", Head: "def456", Commits: 2},
			{Path: "tools", Err: "merge refused", Retryable: true},
		},
		Discards: workspace.DiscardList{Items: []workspace.Discard{{Path: "notes.txt", Size: 12, Kind: "file"}}, Total: 1, Bytes: 12},
		Review:   []workspace.ReviewItem{{Path: ".gitmodules", Reason: "a gitlink"}},
	}
}

// The round trip of each method: what the client returns, the error's text
// and whether it is ErrModeUnsupported, and what the fake was called with.
func TestEachMethodRoundTrips(t *testing.T) {
	req := workspace.MakeRequest{Location: "/work/repo", Workdir: "svc", Mode: workspace.ModeClone,
		Limits: workspace.MakeLimits{CPUs: 2.5, PIDs: 64}, Ecosystems: []string{"go"}, From: []workspace.ResumeFrom{{Path: ".", Branch: "feature"}}}
	fetchReq := workspace.FetchRequest{Ecosystem: "go", Dir: "svc", Add: []string{"github.com/x/y"}}
	ctx := context.Background()
	for _, tr := range transports {
		cases := []struct {
			name    string
			setup   func(*fake)
			run     func(workspace.Maker) (any, error)
			want    any
			wantErr string
			mode    bool
			seen    any
			names   []string
		}{
			{
				name: "make returns the made place unchanged",
				setup: func(f *fake) {
					f.make = func(context.Context, workspace.MakeRequest) (workspace.Made, error) { return made(), nil }
				},
				run:  func(m workspace.Maker) (any, error) { return wrap(m.Make(ctx, req)) },
				want: made(), seen: req, names: []string{"make"},
			},
			{
				name: "make's persistent place and its network reach the maker and come back",
				setup: func(f *fake) {
					f.make = func(context.Context, workspace.MakeRequest) (workspace.Made, error) {
						m := made()
						m.Persistent = true
						return m, nil
					}
				},
				run: func(m workspace.Maker) (any, error) {
					r := req
					r.Mode = workspace.ModeRW
					r.Persistent = true
					r.Network = &workspace.PlaceNetwork{Mode: "allow", Hosts: []string{"proxy.golang.org", "*.example.com:8443"}}
					return wrap(m.Make(ctx, r))
				},
				want: func() workspace.Made { m := made(); m.Persistent = true; return m }(),
				seen: workspace.MakeRequest{Location: "/work/repo", Workdir: "svc", Mode: workspace.ModeRW,
					Limits: req.Limits, Ecosystems: req.Ecosystems, From: req.From, Persistent: true,
					Network: &workspace.PlaceNetwork{Mode: "allow", Hosts: []string{"proxy.golang.org", "*.example.com:8443"}}},
				names: []string{"make"},
			},
			{
				name: "make's group reaches the maker",
				setup: func(f *fake) {
					f.make = func(context.Context, workspace.MakeRequest) (workspace.Made, error) { return made(), nil }
				},
				run: func(m workspace.Maker) (any, error) {
					r := req
					r.Group = &workspace.PlaceGroup{Name: "site", Member: "web"}
					return wrap(m.Make(ctx, r))
				},
				want: made(),
				seen: func() workspace.MakeRequest {
					r := req
					r.Group = &workspace.PlaceGroup{Name: "site", Member: "web"}
					return r
				}(),
				names: []string{"make"},
			},
			{
				name: "fetch returns its result and names the id and request",
				setup: func(f *fake) {
					f.fetch = func(context.Context, string, workspace.FetchRequest) (workspace.FetchResult, error) {
						return workspace.FetchResult{Ran: true, Exit: 0, Output: "ok", Files: []string{"go.sum"}}, nil
					}
				},
				run:  func(m workspace.Maker) (any, error) { return wrap(m.Fetch(ctx, "p1", fetchReq)) },
				want: workspace.FetchResult{Ran: true, Output: "ok", Files: []string{"go.sum"}},
				seen: fetchArgs{"p1", fetchReq}, names: []string{"fetch"},
			},
			{
				name: "return's partial result comes back beside its error",
				setup: func(f *fake) {
					f.ret = func(context.Context, string) (workspace.Returned, error) {
						return partialReturn(), errors.New("repository \"tools\" did not land: merge refused")
					}
				},
				run:     func(m workspace.Maker) (any, error) { return wrap(m.Return(ctx, "p1")) },
				want:    partialReturn(),
				wantErr: `repository "tools" did not land: merge refused`,
				seen:    "p1", names: []string{"return"},
			},
			{
				name: "abandon's partial result comes back beside its error",
				setup: func(f *fake) {
					f.abandon = func(context.Context, string) (workspace.Returned, error) {
						return partialReturn(), errors.New("clone kept")
					}
				},
				run:     func(m workspace.Maker) (any, error) { return wrap(m.Abandon(ctx, "p1")) },
				want:    partialReturn(),
				wantErr: "clone kept",
				seen:    "p1", names: []string{"abandon"},
			},
			{
				name: "make's made place comes back beside its error",
				setup: func(f *fake) {
					f.make = func(context.Context, workspace.MakeRequest) (workspace.Made, error) {
						return made(), errors.New("ecosystem go did not set up")
					}
				},
				run:     func(m workspace.Maker) (any, error) { return wrap(m.Make(ctx, req)) },
				want:    made(),
				wantErr: "ecosystem go did not set up",
				seen:    req, names: []string{"make"},
			},
			{
				name: "fetch's result comes back beside its error",
				setup: func(f *fake) {
					f.fetch = func(context.Context, string, workspace.FetchRequest) (workspace.FetchResult, error) {
						return workspace.FetchResult{Ran: true, Exit: 1, Failed: "no space left", Output: "write failed"}, errors.New("fetch did not land: no space left")
					}
				},
				run:     func(m workspace.Maker) (any, error) { return wrap(m.Fetch(ctx, "p1", fetchReq)) },
				want:    workspace.FetchResult{Ran: true, Exit: 1, Failed: "no space left", Output: "write failed"},
				wantErr: "fetch did not land: no space left",
				seen:    fetchArgs{"p1", fetchReq}, names: []string{"fetch"},
			},
			{
				name: "status's value comes back beside its error",
				setup: func(f *fake) {
					f.status = func(context.Context, string) (workspace.PlaceStatus, error) {
						return workspace.PlaceStatus{Repos: []workspace.RepoStatus{{Path: ".", Head: "abc", Dirty: 1}}}, errors.New("repository \".\" is busy")
					}
				},
				run:     func(m workspace.Maker) (any, error) { return wrap(m.Status(ctx, "p1")) },
				want:    workspace.PlaceStatus{Repos: []workspace.RepoStatus{{Path: ".", Head: "abc", Dirty: 1}}},
				wantErr: "repository \".\" is busy",
				seen:    "p1", names: []string{"status"},
			},
			{
				name: "sweep's list comes back beside its error",
				setup: func(f *fake) {
					f.sweep = func(context.Context) ([]workspace.Swept, error) {
						return []workspace.Swept{{ID: "p0", Action: "removed"}}, errors.New("p9: busy")
					}
				},
				run:     func(m workspace.Maker) (any, error) { return wrap(m.Sweep(ctx)) },
				want:    []workspace.Swept{{ID: "p0", Action: "removed"}},
				wantErr: "p9: busy",
				names:   []string{"sweep"},
			},
			{
				name: "an error without a partial result is the error alone",
				setup: func(f *fake) {
					f.make = func(context.Context, workspace.MakeRequest) (workspace.Made, error) {
						return workspace.Made{}, errors.New("no such location")
					}
				},
				run:     func(m workspace.Maker) (any, error) { return wrap(m.Make(ctx, req)) },
				want:    workspace.Made{},
				wantErr: "no such location",
				seen:    req, names: []string{"make"},
			},
			{
				name: "a mode the maker does not support keeps ErrModeUnsupported",
				setup: func(f *fake) {
					f.make = func(context.Context, workspace.MakeRequest) (workspace.Made, error) {
						return workspace.Made{}, errors.Join(workspace.ErrModeUnsupported, errors.New("mode \"rw\" is not offered here"))
					}
				},
				run:     func(m workspace.Maker) (any, error) { return wrap(m.Make(ctx, req)) },
				want:    workspace.Made{},
				wantErr: "agentworkspace: mode not supported\nmode \"rw\" is not offered here",
				mode:    true,
				seen:    req, names: []string{"make"},
			},
			{
				name: "discards lists the place's discards",
				setup: func(f *fake) {
					f.discards = func(context.Context, string) (workspace.DiscardList, error) {
						return workspace.DiscardList{Items: []workspace.Discard{{Path: "a", Size: 1, Kind: "file"}}, Total: 1, Bytes: 1}, nil
					}
				},
				run:  func(m workspace.Maker) (any, error) { return wrap(m.Discards(ctx, "p1")) },
				want: workspace.DiscardList{Items: []workspace.Discard{{Path: "a", Size: 1, Kind: "file"}}, Total: 1, Bytes: 1},
				seen: "p1", names: []string{"discards"},
			},
			{
				name: "status reports the place's repositories",
				setup: func(f *fake) {
					f.status = func(context.Context, string) (workspace.PlaceStatus, error) {
						return workspace.PlaceStatus{Repos: []workspace.RepoStatus{{Path: ".", Head: "abc", Branch: "main", Dirty: 2, Ahead: 1}}}, nil
					}
				},
				run:  func(m workspace.Maker) (any, error) { return wrap(m.Status(ctx, "p1")) },
				want: workspace.PlaceStatus{Repos: []workspace.RepoStatus{{Path: ".", Head: "abc", Branch: "main", Dirty: 2, Ahead: 1}}},
				seen: "p1", names: []string{"status"},
			},
			{
				name: "sweep reports what it did with each place",
				setup: func(f *fake) {
					f.sweep = func(context.Context) ([]workspace.Swept, error) {
						return []workspace.Swept{{ID: "p0", Action: "removed"}, {ID: "p9", Action: "kept", Err: "busy"}}, nil
					}
				},
				run:   func(m workspace.Maker) (any, error) { return wrap(m.Sweep(ctx)) },
				want:  []workspace.Swept{{ID: "p0", Action: "removed"}, {ID: "p9", Action: "kept", Err: "busy"}},
				names: []string{"sweep"},
			},
			{
				name:  "sweep with nothing to do is an empty list",
				run:   func(m workspace.Maker) (any, error) { return wrap(m.Sweep(ctx)) },
				want:  []workspace.Swept{},
				names: []string{"sweep"},
			},
		}
		for _, c := range cases {
			t.Run(tr.name+"/"+c.name, func(t *testing.T) {
				f := &fake{}
				if c.setup != nil {
					c.setup(f)
				}
				m := tr.open(t, maker.Set(f), maker.FetchSet(f))
				got, err := c.run(m)
				switch {
				case c.wantErr == "" && err != nil:
					t.Fatalf("error %v", err)
				case c.wantErr != "" && (err == nil || err.Error() != c.wantErr):
					t.Fatalf("error %v, want %q", err, c.wantErr)
				}
				if errors.Is(err, workspace.ErrModeUnsupported) != c.mode {
					t.Errorf("errors.Is ErrModeUnsupported = %v, want %v", !c.mode, c.mode)
				}
				if !reflect.DeepEqual(got, c.want) {
					t.Errorf("value\n got %#v\nwant %#v", got, c.want)
				}
				if c.seen != nil && !reflect.DeepEqual(f.last, c.seen) {
					t.Errorf("the maker was called with\n got %#v\nwant %#v", f.last, c.seen)
				}
				if !slices.Equal(f.names, c.names) {
					t.Errorf("methods called %v, want %v", f.names, c.names)
				}
			})
		}
	}
}

// A request that fails its checks never reaches the maker, over either
// transport, and the mode it refuses says so.
func TestARequestThatFailsItsChecksNeverReachesTheMaker(t *testing.T) {
	for _, tr := range transports {
		for _, c := range []struct {
			name    string
			run     func(workspace.Maker) error
			wantErr string
			mode    bool
		}{
			{"relative location", func(m workspace.Maker) error {
				_, err := m.Make(context.Background(), workspace.MakeRequest{Location: "repo"})
				return err
			}, "location", false},
			{"unknown mode", func(m workspace.Maker) error {
				_, err := m.Make(context.Background(), workspace.MakeRequest{Location: "/work/repo", Mode: "shared"})
				return err
			}, "not clone or rw", false},
			{"network mode neither none nor allow", func(m workspace.Maker) error {
				_, err := m.Make(context.Background(), workspace.MakeRequest{Location: "/work/repo", Network: &workspace.PlaceNetwork{Mode: "host"}})
				return err
			}, "not none or allow", false},
			{"network allow with no hosts", func(m workspace.Maker) error {
				_, err := m.Make(context.Background(), workspace.MakeRequest{Location: "/work/repo", Network: &workspace.PlaceNetwork{Mode: "allow"}})
				return err
			}, "names no hosts", false},
			{"unknown runtime", func(m workspace.Maker) error {
				_, err := m.Make(context.Background(), workspace.MakeRequest{Location: "/work/repo", Runtime: "crun"})
				return err
			}, "runtime", false},
			{"fetch with no ecosystem", func(m workspace.Maker) error {
				_, err := m.Fetch(context.Background(), "p1", workspace.FetchRequest{Add: []string{"x"}})
				return err
			}, "no ecosystem", false},
			{"fetch package with a space", func(m workspace.Maker) error {
				_, err := m.Fetch(context.Background(), "p1", workspace.FetchRequest{Ecosystem: "go", Add: []string{"a b"}})
				return err
			}, "whitespace", false},
		} {
			t.Run(tr.name+"/"+c.name, func(t *testing.T) {
				f := &fake{}
				m := tr.open(t, maker.Set(f), maker.FetchSet(f))
				err := c.run(m)
				if err == nil || !strings.Contains(err.Error(), c.wantErr) {
					t.Fatalf("error %v, want one naming %q", err, c.wantErr)
				}
				if errors.Is(err, workspace.ErrModeUnsupported) != c.mode {
					t.Errorf("errors.Is ErrModeUnsupported = %v, want %v", !c.mode, c.mode)
				}
				if len(f.names) != 0 {
					t.Errorf("the maker was called: %v", f.names)
				}
			})
		}
	}
}

// A place's id is required, and an empty one never reaches the maker.
func TestAnEmptyIDNeverReachesTheMaker(t *testing.T) {
	ctx := context.Background()
	for _, tr := range transports {
		f := &fake{}
		m := tr.open(t, maker.Set(f), maker.FetchSet(f))
		for _, call := range []func() error{
			func() error { _, err := m.Fetch(ctx, "", workspace.FetchRequest{Ecosystem: "go"}); return err },
			func() error { _, err := m.Return(ctx, ""); return err },
			func() error { _, err := m.Abandon(ctx, ""); return err },
			func() error { _, err := m.Discards(ctx, ""); return err },
			func() error { _, err := m.Status(ctx, ""); return err },
		} {
			if err := call(); err == nil || !strings.Contains(err.Error(), "id is required") {
				t.Errorf("%s: error %v, want the id to be required", tr.name, err)
			}
		}
		if len(f.names) != 0 {
			t.Errorf("%s: the maker was called: %v", tr.name, f.names)
		}
	}
}

// The six harness tools, in order, with discards and status the only read-only ones and
// every tool but sweep making a facts claim; the set is marked for the harness. fetch is a
// set of its own, which is not.
func TestTheSetHoldsSixToolsInOrderAndFetchIsASetOfItsOwn(t *testing.T) {
	set, err := maker.Set(&fake{})(toolset.Env{})
	if err != nil {
		t.Fatal(err)
	}
	if set.ID != "workspace-mcp/maker" || set.Version != "2" || !set.Harness {
		t.Errorf("set %s %s, harness %v", set.ID, set.Version, set.Harness)
	}
	var names []string
	for _, tl := range set.Tools {
		names = append(names, tl.Name())
	}
	want := []string{"make", "return", "abandon", "discards", "status", "sweep"}
	if !slices.Equal(names, want) {
		t.Errorf("tools %v, want %v", names, want)
	}
	if !slices.Equal(set.ReadOnly, []string{"discards", "status"}) {
		t.Errorf("read-only %v", set.ReadOnly)
	}
	for _, tl := range set.Tools {
		if got, want := agenttool.IsFactual(tl), tl.Name() != "sweep"; got != want {
			t.Errorf("%s: factual %v, want %v", tl.Name(), got, want)
		}
	}
	fs, err := maker.FetchSet(&fake{})(toolset.Env{})
	if err != nil {
		t.Fatal(err)
	}
	if fs.ID != maker.FetchSetID || fs.Version != maker.FetchSetVersion || fs.Harness || len(fs.Tools) != 1 || fs.Tools[0].Name() != "fetch" || !agenttool.IsFactual(fs.Tools[0]) {
		t.Errorf("the fetch set: %+v", fs)
	}
}

// Over MCP and in process alike, a session that asked for nothing is served fetch and no
// other tool of the offering, and Maker says why it cannot work; one that asked for the set
// by ID is served all seven.
func TestTheMakerSetIsServedOnlyToASessionThatAskedForIt(t *testing.T) {
	for _, ex := range executors {
		t.Run(ex.name, func(t *testing.T) {
			f := &fake{}
			// The executors ask for the maker set (the kits above); a plain one does not.
			plain := plainExecutor(t, ex.name, maker.Set(f), maker.FetchSet(f))
			tl, err := plain.Tools(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if len(tl) != 1 || tl[0].Name() != "fetch" {
				t.Errorf("a session that asked for nothing is served %d tools: %v", len(tl), tl)
			}
			if _, err := connect.Maker(plain).Sweep(context.Background()); err == nil || !strings.Contains(err.Error(), connect.MakerSetID) {
				t.Errorf("Maker over such an executor: %v", err)
			}
			if got := len(f.names); got != 0 {
				t.Errorf("the maker saw %d calls", got)
			}
			asked := ex.open(t, maker.Set(f), maker.FetchSet(f))
			tl, _ = asked.Tools(context.Background())
			if len(tl) != 7 {
				t.Errorf("a session that asked is served %d tools, want 7", len(tl))
			}
		})
	}
}

// plainExecutor is the executor of the sets for a session that asks for no harness set.
func plainExecutor(t *testing.T, kind string, sets ...toolset.Builder) connect.Executor {
	t.Helper()
	if kind == "in-process" {
		x, err := connect.InProcess(testEnv(t), sets...)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { x.Close() })
		return x
	}
	ctx := context.Background()
	srv, err := offer.NewServer(offer.ServeOptions{Name: "maker-test", Version: "test"}, testEnv(t), sets...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	st, ct := sdk.NewInMemoryTransports()
	ss, err := srv.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ss.Close() })
	r, err := connect.Connect(ctx, ct, connect.ConnectOptions{Name: "maker-test", Version: "test"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	return r
}

// make's schema carries the persistent and network arguments, and describes
// rw as the person's own tree written in place, not as reserved.
func TestMakeSchemaDescribesRWAndTheNewArguments(t *testing.T) {
	raw, err := agenttool.SchemaFor[maker.MakeArgs]()
	if err != nil {
		t.Fatal(err)
	}
	var sch struct {
		Properties map[string]struct {
			Description string `json:"description"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(raw, &sch); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"persistent", "network", "mode"} {
		if _, ok := sch.Properties[name]; !ok {
			t.Errorf("make's schema has no %q", name)
		}
	}
	if strings.Contains(string(raw), "reserved") {
		t.Errorf("make's schema still calls a mode reserved: %s", raw)
	}
	if d := sch.Properties["mode"].Description; !strings.Contains(d, "rw") || !strings.Contains(d, "own repositories") || !strings.Contains(d, "not isolated") {
		t.Errorf("mode's description %q does not say rw is the person's own tree, not isolated", d)
	}
}

// The facts claims name only the tool's own subjects: the place of a fetch
// and of each place tool, the ecosystem, the directory and each package of a
// fetch; the location of a make. A call whose id is refused names nothing.
func TestFactsNameTheirOwnSubjects(t *testing.T) {
	x, err := connect.InProcessAsking([]string{connect.MakerSetID}, testEnv(t), maker.Set(&fake{}), maker.FetchSet(&fake{}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { x.Close() })
	for _, c := range []struct {
		tool string
		args string
		want []string
	}{
		{"fetch", `{"id":"p1","ecosystem":"go","dir":"svc","add":["github.com/x/y","z"]}`,
			[]string{"place:p1", "ecosystem:go", "dir:svc", "package:github.com/x/y", "package:z"}},
		{"fetch", `{"id":"p1","ecosystem":"npm"}`, []string{"place:p1", "ecosystem:npm", "dir:."}},
		{"make", `{"location":"/work/repo"}`, []string{"location:/work/repo"}},
		{"return", `{"id":"p1"}`, []string{"place:p1"}},
		{"status", `{"id":"p2"}`, []string{"place:p2"}},
		{"fetch", `{"ecosystem":"go"}`, []string{}},
		{"fetch", `{"id":"../p1","ecosystem":"go"}`, []string{}},
		{"return", `{"id":"a/b"}`, []string{}},
	} {
		facts, err := x.Facts(context.Background(), connect.Call{Tool: c.tool, Call: agenttool.Call{Args: json.RawMessage(c.args)}})
		if err != nil {
			t.Fatalf("%s %s: %v", c.tool, c.args, err)
		}
		var got []string
		for _, fc := range facts.Calls {
			var m map[string]string
			if err := json.Unmarshal(fc.Args, &m); err != nil {
				t.Fatal(err)
			}
			got = append(got, m["subject"])
		}
		if !slices.Equal(got, c.want) && !(len(got) == 0 && len(c.want) == 0) {
			t.Errorf("%s %s: subjects %v, want %v", c.tool, c.args, got, c.want)
		}
	}
}

// Every place tool checks its id the same way, over either transport: a bad
// id is refused before the maker is called and its call claims no subject,
// and a good id reaches the maker and claims its place.
func TestAPlaceIDIsChecked(t *testing.T) {
	ctx := context.Background()
	run := map[string]func(workspace.Maker, string) error{
		"fetch": func(m workspace.Maker, id string) error {
			_, err := m.Fetch(ctx, id, workspace.FetchRequest{Ecosystem: "go"})
			return err
		},
		"return": func(m workspace.Maker, id string) error {
			_, err := m.Return(ctx, id)
			return err
		},
		"abandon": func(m workspace.Maker, id string) error {
			_, err := m.Abandon(ctx, id)
			return err
		},
		"discards": func(m workspace.Maker, id string) error {
			_, err := m.Discards(ctx, id)
			return err
		},
		"status": func(m workspace.Maker, id string) error {
			_, err := m.Status(ctx, id)
			return err
		},
	}
	names := []string{"fetch", "return", "abandon", "discards", "status"}
	bad := []string{"", "a/b", "../x", ".", "..", "p 1", "p\n", "p:1", "é", strings.Repeat("a", 129)}
	good := []string{"p1", "a.b_c-d", strings.Repeat("a", 128)}
	for _, tr := range transports {
		for _, name := range names {
			for _, id := range append(slices.Clone(bad), good...) {
				want := slices.Contains(good, id)
				t.Run(fmt.Sprintf("%s/%s/%q", tr.name, name, id), func(t *testing.T) {
					f := &fake{}
					m := tr.open(t, maker.Set(f), maker.FetchSet(f))
					err := run[name](m, id)
					if (err == nil) != want {
						t.Errorf("error %v, want an accepted id: %v", err, want)
					}
					if got := len(f.names) == 1; got != want {
						t.Errorf("the maker was called %v, want %v", f.names, want)
					}
					args, _ := json.Marshal(map[string]string{"id": id, "ecosystem": "go"})
					x, err := connect.InProcessAsking([]string{connect.MakerSetID}, testEnv(t), maker.Set(&fake{}), maker.FetchSet(&fake{}))
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { x.Close() })
					facts, err := x.Facts(ctx, connect.Call{Tool: name, Call: agenttool.Call{Args: args}})
					if err != nil {
						t.Fatal(err)
					}
					if (len(facts.Calls) > 0) != want {
						t.Errorf("facts claim %d subjects, want %v", len(facts.Calls), want)
					}
				})
			}
		}
	}
}

// A fetch's dir is clean over either transport: "" and "." are the location
// itself. Any other dir that is not filepath.Clean of itself, is not local,
// or holds a control character or a newline is refused before the maker is
// called, and its call claims no subject.
func TestAFetchDirIsClean(t *testing.T) {
	ctx := context.Background()
	for _, tr := range transports {
		for _, c := range []struct {
			dir  string
			want bool
		}{
			{"", true}, {".", true}, {"secret", true}, {"a/b", true},
			{"x/../secret", false}, {"./secret", false}, {"secret/", false}, {"a//b", false},
			{"a/./b", false}, {"../up", false}, {"/abs", false},
			{"a\nb", false}, {"a\tb", false}, {"a\x00b", false},
		} {
			t.Run(fmt.Sprintf("%s/%q", tr.name, c.dir), func(t *testing.T) {
				f := &fake{}
				m := tr.open(t, maker.Set(f), maker.FetchSet(f))
				_, err := m.Fetch(ctx, "p1", workspace.FetchRequest{Ecosystem: "go", Dir: c.dir})
				if (err == nil) != c.want {
					t.Errorf("error %v, want the dir accepted: %v", err, c.want)
				}
				if (len(f.names) == 1) != c.want {
					t.Errorf("the maker was called %v, want %v", f.names, c.want)
				}
				args, _ := json.Marshal(map[string]string{"id": "p1", "ecosystem": "go", "dir": c.dir})
				x, err := connect.InProcessAsking([]string{connect.MakerSetID}, testEnv(t), maker.Set(&fake{}), maker.FetchSet(&fake{}))
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { x.Close() })
				facts, err := x.Facts(ctx, connect.Call{Tool: "fetch", Call: agenttool.Call{Args: args}})
				if err != nil {
					t.Fatal(err)
				}
				if (len(facts.Calls) > 0) != c.want {
					t.Errorf("facts claim %d subjects, want %v", len(facts.Calls), c.want)
				}
			})
		}
	}
}

// A cancelled call reaches the maker over either transport: while the
// maker's Return runs, the client's cancel ends the maker's context within 5
// seconds.
func TestACancelledCallReachesTheMaker(t *testing.T) {
	for _, tr := range transports {
		t.Run(tr.name, func(t *testing.T) {
			entered := make(chan struct{})
			ended := make(chan struct{})
			f := &fake{ret: func(ctx context.Context, _ string) (workspace.Returned, error) {
				close(entered)
				<-ctx.Done()
				close(ended)
				return workspace.Returned{}, ctx.Err()
			}}
			m := tr.open(t, maker.Set(f), maker.FetchSet(f))
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			go func() { _, _ = m.Return(ctx, "p1") }()
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("the maker's Return was not called")
			}
			cancel()
			select {
			case <-ended:
			case <-time.After(5 * time.Second):
				t.Fatal("the maker's context was not cancelled within 5 s of the client's cancel")
			}
		})
	}
}

// The argument guard, over either transport. A key that is another case of
// a field is refused and the maker is not called. Over MCP the server's
// schema check runs first, so a call with "ID" and no "id" is refused for
// the missing "id" before the guard sees it; either refusal is accepted.
// An unknown key never reaches the maker: the call runs with the known
// fields alone, and the FetchRequest it gets has no field for hosts,
// commands or env, so the maker is called with the known fields only.
func TestTheArgumentGuard(t *testing.T) {
	ctx := context.Background()
	for _, ex := range executors {
		for _, c := range []struct {
			name    string
			args    string
			refused bool
			why     []string // one of these must be in a refusal's text
			seen    any
		}{
			{"ID in another case", `{"ID":"p1","ecosystem":"go"}`, true, []string{"another case", `missing properties: ["id"]`}, nil},
			{"id given twice", `{"id":"p1","ID":"p2","ecosystem":"go"}`, true, []string{"another case"}, nil},
			{"Dir in another case", `{"id":"p1","ecosystem":"go","Dir":"svc"}`, true, []string{"another case"}, nil},
			{"ADD in another case", `{"id":"p1","ecosystem":"go","ADD":["github.com/x/y"]}`, true, []string{"another case"}, nil},
			{"unknown keys", `{"id":"p1","ecosystem":"go","hosts":["evil.example"],"commands":["curl x"],"env":{"A":"b"}}`, false, nil,
				fetchArgs{"p1", workspace.FetchRequest{Ecosystem: "go"}}},
		} {
			t.Run(ex.name+"/"+c.name, func(t *testing.T) {
				f := &fake{}
				x := ex.open(t, maker.Set(f), maker.FetchSet(f))
				_, err := x.Call(ctx, connect.Call{Tool: "fetch", Call: agenttool.Call{Args: json.RawMessage(c.args)}})
				if c.refused {
					ok := false
					for _, w := range c.why {
						ok = ok || (err != nil && strings.Contains(err.Error(), w))
					}
					if !ok {
						t.Errorf("error %v, want the key refused (one of %q)", err, c.why)
					}
					if len(f.names) != 0 {
						t.Errorf("the maker was called: %v", f.names)
					}
					return
				}
				if err != nil {
					t.Fatalf("error %v", err)
				}
				if !slices.Equal(f.names, []string{"fetch"}) || !reflect.DeepEqual(f.last, c.seen) {
					t.Errorf("the maker was called %v with\n got %#v\nwant %#v", f.names, f.last, c.seen)
				}
			})
		}
	}
}

// awaitTask waits for task to end, bounded, and returns its state.
func awaitTask(t *testing.T, task agenttool.Task) agenttool.TaskState {
	t.Helper()
	select {
	case <-task.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("the task did not end")
	}
	st, err := task.State(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// The task path: under a task store, fetch and return start as tasks, and
// each ends with the maker's result. A return that gives a partial beside its
// error ends completed, with the error's text as its result and the record
// carrying the partial beside it.
func TestTheTaskPath(t *testing.T) {
	ctx := context.Background()
	f := &fake{
		fetch: func(context.Context, string, workspace.FetchRequest) (workspace.FetchResult, error) {
			return workspace.FetchResult{Ran: true, Output: "ok", Files: []string{"go.sum"}}, nil
		},
		ret: func(context.Context, string) (workspace.Returned, error) {
			return partialReturn(), errors.New("repository \"tools\" did not land: merge refused")
		},
	}
	x := inProcessExecutor(t, maker.Set(f), maker.FetchSet(f))
	tctx := agenttool.ContextWithTasks(ctx, &agenttool.LocalTasks{})

	res, err := x.Call(tctx, connect.Call{Tool: "fetch", Call: agenttool.Call{Args: json.RawMessage(`{"id":"p1","ecosystem":"go","add":["github.com/x/y"]}`)}})
	if err != nil || res.Task == nil || !strings.Contains(res.Output.Text, "running as task "+res.Task.ID()) {
		t.Fatalf("fetch immediate %+v, error %v", res, err)
	}
	st := awaitTask(t, res.Task)
	if st.Status != agenttool.TaskCompleted || st.Result == nil || !strings.Contains(st.Result.Output.Text, `"ran":true`) {
		t.Fatalf("fetch end %+v", st)
	}

	res, err = x.Call(tctx, connect.Call{Tool: "return", Call: agenttool.Call{Args: json.RawMessage(`{"id":"p1"}`)}})
	if err != nil || res.Task == nil || !strings.Contains(res.Output.Text, "running as task "+res.Task.ID()) {
		t.Fatalf("return immediate %+v, error %v", res, err)
	}
	st = awaitTask(t, res.Task)
	if st.Status != agenttool.TaskCompleted || st.Result == nil {
		t.Fatalf("return end %+v", st)
	}
	if want := `Error: repository "tools" did not land: merge refused`; st.Result.Output.Text != want {
		t.Errorf("return result %q, want %q", st.Result.Output.Text, want)
	}
	rec, err := agenttool.RecordOf(st.Result.Details)
	if err != nil || rec == nil || rec.NS != maker.RecordNS {
		t.Fatalf("return record %+v, error %v", rec, err)
	}
	var got struct {
		Partial workspace.Returned `json:"partial"`
	}
	if err := json.Unmarshal(rec.Data, &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.Partial, partialReturn()) {
		t.Errorf("partial\n got %#v\nwant %#v", got.Partial, partialReturn())
	}
	if !slices.Equal(f.names, []string{"fetch", "return"}) {
		t.Errorf("methods called %v", f.names)
	}
}

// Over MCP, a failed task is an error with its partial: a client that takes
// tasks calls fetch and return on a maker whose method returns a partial
// beside an error, and each task ends completed with its error (Err, which
// the server sent as isError) and its record carrying the partial. An inline
// call of connect.Maker, which takes no task, gets the same partial and the
// error back.
func TestAFailedTaskOverMCPIsAnErrorWithItsPartial(t *testing.T) {
	ctx := context.Background()
	fetchPartial := workspace.FetchResult{Ran: true, Output: "installed two of three", Files: []string{"go.sum"}}
	f := &fake{
		fetch: func(context.Context, string, workspace.FetchRequest) (workspace.FetchResult, error) {
			return fetchPartial, errors.New("package \"github.com/x/z\" did not resolve")
		},
		ret: func(context.Context, string) (workspace.Returned, error) {
			return partialReturn(), errors.New("repository \"tools\" did not land: merge refused")
		},
	}
	x := overMCPExecutor(t, maker.Set(f), maker.FetchSet(f))
	tctx := agenttool.ContextWithTasks(ctx, &agenttool.LocalTasks{})

	for _, c := range []struct {
		tool, args, want string
		partial          any
	}{
		{"fetch", `{"id":"p1","ecosystem":"go","add":["github.com/x/z"]}`, "did not resolve", fetchPartial},
		{"return", `{"id":"p1"}`, "merge refused", partialReturn()},
	} {
		t.Run(c.tool, func(t *testing.T) {
			res, err := x.Call(tctx, connect.Call{Tool: c.tool, Call: agenttool.Call{Args: json.RawMessage(c.args)}})
			if err != nil || res.Task == nil {
				t.Fatalf("immediate %+v, error %v", res, err)
			}
			st := awaitTask(t, res.Task)
			if st.Status != agenttool.TaskCompleted || st.Err == nil || !strings.Contains(st.Err.Error(), c.want) {
				t.Fatalf("end %+v: want completed with an error naming %q", st, c.want)
			}
			if st.Result == nil || !strings.Contains(st.Result.Output.Text, c.want) {
				t.Fatalf("result %+v does not carry the error's text", st.Result)
			}
			rec, err := agenttool.RecordOf(st.Result.Details)
			if err != nil || rec == nil || rec.NS != maker.RecordNS {
				t.Fatalf("record %+v, error %v", rec, err)
			}
			var got struct {
				Partial json.RawMessage `json:"partial"`
			}
			if err := json.Unmarshal(rec.Data, &got); err != nil {
				t.Fatal(err)
			}
			wantJSON, err := json.Marshal(c.partial)
			if err != nil {
				t.Fatal(err)
			}
			var gotV, wantV any
			if err := json.Unmarshal(got.Partial, &gotV); err != nil {
				t.Fatalf("partial %s: %v", got.Partial, err)
			}
			if err := json.Unmarshal(wantJSON, &wantV); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(gotV, wantV) {
				t.Errorf("partial\n got %v\nwant %v", gotV, wantV)
			}
		})
	}

	// The inline call, over the same server: the partial and the error.
	m := connect.Maker(x)
	got, err := m.Return(ctx, "p1")
	if err == nil || !strings.Contains(err.Error(), "merge refused") {
		t.Fatalf("inline return error %v", err)
	}
	if !reflect.DeepEqual(got, partialReturn()) {
		t.Errorf("inline return partial\n got %#v\nwant %#v", got, partialReturn())
	}
}
