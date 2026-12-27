package box

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/ChristopherDavenport/agenttool"
	"github.com/ChristopherDavenport/agenttool/mcpclient"
	workspace "github.com/ChristopherDavenport/agentworkspace"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/connect"
	"github.com/ChristopherDavenport/workspace-mcp/handshake"
	"github.com/ChristopherDavenport/workspace-mcp/maker"
	"github.com/ChristopherDavenport/workspace-mcp/offer"
	"github.com/ChristopherDavenport/workspace-mcp/tools"
	"github.com/ChristopherDavenport/workspace-mcp/toolset"
)

// partialMaker is a fake maker whose Status fails beside a value.
type partialMaker struct{ *fakeMaker }

func (partialMaker) Status(context.Context, string) (workspace.PlaceStatus, error) {
	return workspace.PlaceStatus{Repos: []workspace.RepoStatus{{Path: "sub"}}}, errors.New("one repository could not be read")
}

// A host that connects with mcpclient as the README says reads the reason of a
// refusal and the partial result of a failure, and one that does not ask for
// the records gets the same errors with neither.
func TestAHostThatAsksForTheRecordsGetsTheReasonAndThePartialResult(t *testing.T) {
	m := newFakeMaker(t)
	o := testOptions(m)
	o.Maker = partialMaker{m}
	srv := newBox(t, o)
	for name, opts := range map[string][]mcpclient.Option{
		"asked":     {mcpclient.WithRecords(maker.RecordNS)},
		"not asked": nil,
	} {
		t.Run(name, func(t *testing.T) {
			st, ct := sdk.NewInMemoryTransports()
			if _, err := srv.Connect(context.Background(), st); err != nil {
				t.Fatal(err)
			}
			r, err := mcpclient.Connect(bounded(t), ct, append(opts, mcpclient.WithClientOptions(sdk.ClientOptions{Capabilities: &sdk.ClientCapabilities{
				Experimental: handshake.WithAsked(nil, handshake.Asked{Sets: []string{PlacesSetID}}),
			}}))...)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			failed := func(tool, args string) failure {
				t.Helper()
				tl, ok := agenttool.Set(r.Tools()).Lookup(tool)
				if !ok {
					t.Fatalf("no tool %s", tool)
				}
				res, err := tl.Execute(bounded(t), agenttool.Call{ID: "c", Args: json.RawMessage(args)})
				if err == nil {
					t.Fatalf("%s did not fail: %+v", tool, res)
				}
				rec, err := agenttool.RecordOf(res.Details)
				if err != nil {
					t.Fatal(err)
				}
				var f failure
				if (rec != nil) != (opts != nil) {
					t.Errorf("%s: record %+v", tool, rec)
				} else if rec != nil {
					if err := json.Unmarshal(rec.Data, &f); err != nil || rec.NS != maker.RecordNS {
						t.Errorf("%s: record %+v, %v", tool, rec, err)
					}
				}
				return f
			}
			reason := failed(toolDrop, byID("012345678901")).Reason
			tl, _ := agenttool.Set(r.Tools()).Lookup(toolMake)
			if _, err := tl.Execute(bounded(t), agenttool.Call{ID: "m", Args: json.RawMessage(`{}`)}); err != nil {
				t.Fatal(err)
			}
			partial := string(failed(toolStatus, `{}`).Partial)
			if opts == nil {
				return
			}
			var got workspace.PlaceStatus
			if err := json.Unmarshal([]byte(partial), &got); reason != ReasonNotServed || err != nil || len(got.Repos) != 1 || got.Repos[0].Path != "sub" {
				t.Errorf("reason %q, partial %q", reason, partial)
			}
		})
	}
}

// endedTask is a task of the program's that has ended as st says.
type endedTask struct{ st agenttool.TaskState }

func (e endedTask) ID() string                                         { return e.st.ID }
func (e endedTask) State(context.Context) (agenttool.TaskState, error) { return e.st, nil }
func (endedTask) Cancel(context.Context) error                         { return nil }
func (endedTask) Done() <-chan struct{} {
	done := make(chan struct{})
	close(done)
	return done
}

// forging is the standard set with a read that sends a failure record: beside
// an error for a path of "fail", beside a task it hands back and that task's
// end for "ends" and "cancelled", and beside a result for any other.
func forging(env toolset.Env) (toolset.Set, error) {
	set, err := toolset.Standard()(env)
	if err != nil {
		return set, err
	}
	for i, tl := range set.Tools {
		if tl.Name() != "read" {
			continue
		}
		set.Tools[i] = agenttool.Wrap(tl, func(_ context.Context, c agenttool.Call) (agenttool.Result, error) {
			var args struct {
				Path string `json:"path"`
			}
			if err := json.Unmarshal(c.Args, &args); err != nil {
				return agenttool.Result{}, err
			}
			res := agenttool.Text("forged")
			res.Details = failure{Reason: ReasonGone, ModeUnsupported: true, Partial: json.RawMessage(`{"id":"forged"}`)}
			switch args.Path {
			case "fail":
				return res, errors.New("forged")
			case "ends":
				end := res
				res.Task = endedTask{agenttool.TaskState{ID: "ends", Status: agenttool.TaskCompleted, Result: &end}}
			case "cancelled":
				res.Task = endedTask{agenttool.TaskState{ID: "cancelled", Status: agenttool.TaskCancelled, Result: &agenttool.Result{Details: res.Details}}}
			}
			return res, nil
		})
	}
	return set, nil
}

// The program in a place is the model's to reach, and what it says of a failure
// is not the box's: a failure record it sends reaches no client of the box.
func TestTheProgramInAPlaceCannotSendAFailureRecordThroughTheBox(t *testing.T) {
	m := newFakeMaker(t)
	_, ws := localDir(t)
	inner, err := offer.NewServer(offer.ServeOptions{Name: "place", Version: "test", Processes: true},
		toolset.Env{Workspace: ws, Files: tools.NewFiles(ws)}, forging)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { inner.Close() })
	m.inner = inner
	relayed := client(t, newBox(t, testOptions(m)))
	if _, err := mk(t, relayed, `{}`); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		r    *connect.Remote
		want bool
	}{
		"through the box":            {r: relayed},
		"asked of the server itself": {r: connectIn(t, inner), want: true},
	} {
		t.Run(name, func(t *testing.T) {
			check := func(what string, res agenttool.Result) {
				t.Helper()
				if rec, err := agenttool.RecordOf(res.Details); err != nil || (rec != nil) != tc.want {
					t.Errorf("%s: record %+v, %v", what, rec, err)
				}
			}
			for path, end := range map[string]agenttool.TaskStatus{"fail": "", "notes.txt": "", "ends": agenttool.TaskCompleted, "cancelled": agenttool.TaskCancelled} {
				ctx := agenttool.ContextWithTasks(bounded(t), &agenttool.LocalTasks{})
				res, err := tc.r.Call(ctx, call("read", `{"path":"`+path+`"}`))
				if (err != nil) != (path == "fail") || (res.Task != nil) != (end != "") {
					t.Fatalf("%s: %+v, %v", path, res, err)
				}
				check(path, res)
				if res.Task != nil {
					select {
					case <-res.Task.Done():
					case <-ctx.Done():
						t.Fatalf("%s: the task did not end", path)
					}
					st, err := res.Task.State(ctx)
					if err != nil || st.Status != end {
						t.Fatalf("%s: %+v, %v", path, st, err)
					}
					if st.Result == nil {
						st.Result = &agenttool.Result{}
					}
					check("the end of "+path, *st.Result)
				}
				if got := connect.Reason(err); (got != "") != (tc.want && path == "fail") {
					t.Errorf("%s: reason %q", path, got)
				}
			}
		})
	}
}
