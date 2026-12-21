package connect

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/ChristopherDavenport/agenttool"
	workspace "github.com/ChristopherDavenport/agentworkspace"

	"github.com/ChristopherDavenport/workspace-mcp/handshake"
)

// argsRecorder is an executor that keeps the raw arguments of its call and
// answers with a made place that is persistent.
type argsRecorder struct {
	Executor
	args json.RawMessage
}

func (r *argsRecorder) Call(_ context.Context, c Call) (agenttool.Result, error) {
	r.args = c.Call.Args
	return agenttool.Text(`{"id":"p1","persistent":true}`), nil
}

// TestMakeSendsPersistentAndNetwork checks that connect.Maker sends a
// request's persistent flag, its rw mode and its network to the maker's make
// tool as the offering names them, and returns the persistent flag the place
// answers with.
func TestMakeSendsPersistentAndNetwork(t *testing.T) {
	x := &argsRecorder{}
	req := workspace.MakeRequest{Location: "/work/repo", Mode: workspace.ModeRW, Persistent: true,
		Network: &workspace.PlaceNetwork{Mode: "allow", Hosts: []string{"github.com"}}}
	made, err := Maker(x).Make(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if !made.Persistent {
		t.Errorf("made.Persistent = false, want the place's persistent flag")
	}
	var sent struct {
		Mode       string                  `json:"mode"`
		Persistent bool                    `json:"persistent"`
		Network    *workspace.PlaceNetwork `json:"network"`
	}
	if err := json.Unmarshal(x.args, &sent); err != nil {
		t.Fatalf("arguments %s: %v", x.args, err)
	}
	if sent.Mode != "rw" || !sent.Persistent || !reflect.DeepEqual(sent.Network, req.Network) {
		t.Errorf("sent %s, want mode rw, persistent, and the network %+v", x.args, req.Network)
	}
}

// recorder is an executor that counts its calls and answers each with an
// empty list, which is what Sweep reads. Its other methods are the embedded
// executor's, which a test never reaches.
type recorder struct {
	Executor
	calls int
}

func (r *recorder) Call(context.Context, Call) (agenttool.Result, error) {
	r.calls++
	return agenttool.Text("[]"), nil
}

// withSets is a recorder that reports sets, as Local and Remote do.
type withSets struct {
	recorder
	sets []handshake.SetID
}

func (w *withSets) Sets() []handshake.SetID { return w.sets }

// TestTheMakerSetVersionIsChecked refuses an executor whose sets offer the
// maker set at another version, or not at all, before any call is made, and
// lets through one that offers it at version 2, or that reports no sets.
func TestTheMakerSetVersionIsChecked(t *testing.T) {
	standard := handshake.SetID{ID: "workspace-mcp/standard", Version: "1"}
	for _, c := range []struct {
		name    string
		x       Executor
		wantErr string
		calls   func(Executor) int
	}{
		{
			name:  "the maker set at the version this client knows",
			x:     &withSets{sets: []handshake.SetID{standard, {ID: makerSetID, Version: makerVersion}}},
			calls: func(x Executor) int { return x.(*withSets).calls },
		},
		{
			name:    "the maker set at version 1, before it was marked for the harness",
			x:       &withSets{sets: []handshake.SetID{standard, {ID: makerSetID, Version: "1"}}},
			wantErr: "connect: the maker offering is version 1, this client knows 2",
			calls:   func(x Executor) int { return x.(*withSets).calls },
		},
		{
			name:    "no maker set",
			x:       &withSets{sets: []handshake.SetID{standard}},
			wantErr: "connect: the executor offers no maker set (it is a harness set: ask for it by its ID, workspace-mcp/maker)",
			calls:   func(x Executor) int { return x.(*withSets).calls },
		},
		{
			name:  "an executor that reports no sets is not checked",
			x:     &recorder{},
			calls: func(x Executor) int { return x.(*recorder).calls },
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, err := Maker(c.x).Sweep(context.Background())
			switch {
			case c.wantErr == "" && err != nil:
				t.Fatalf("error %v", err)
			case c.wantErr != "" && (err == nil || err.Error() != c.wantErr):
				t.Fatalf("error %v, want %q", err, c.wantErr)
			}
			want := 1
			if c.wantErr != "" {
				want = 0
			}
			if got := c.calls(c.x); got != want {
				t.Errorf("the executor was called %d times, want %d", got, want)
			}
		})
	}
}

// A set under another ID is no maker set, whatever its version, so the
// call is refused as one that offers none.
func TestTheMakerSetIDIsChecked(t *testing.T) {
	x := &withSets{sets: []handshake.SetID{{ID: "workspace-mcp/maker-old", Version: makerVersion}}}
	_, err := Maker(x).Sweep(context.Background())
	if err == nil || !strings.Contains(err.Error(), "no maker set") || x.calls != 0 {
		t.Fatalf("error %v, calls %d: want the other ID refused before the call", err, x.calls)
	}
}
