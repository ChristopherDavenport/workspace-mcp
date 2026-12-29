package connect

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agenttool"
	workspace "github.com/ChristopherDavenport/agentworkspace"

	"github.com/ChristopherDavenport/workspace-mcp/handshake"
)

var _ Caller = (*Remote)(nil)

// fakeCaller answers every call with res and err, and records the call and the
// context it was made with. The context's state is read while the call is in
// flight: the client cancels its own timeout once the call returns.
type fakeCaller struct {
	res  agenttool.Result
	err  error
	call Call
	ctx  context.Context

	ctxErr      error
	deadline    time.Time
	hasDeadline bool
}

func (f *fakeCaller) Call(ctx context.Context, c Call) (agenttool.Result, error) {
	f.ctx, f.call = ctx, c
	f.ctxErr = ctx.Err()
	f.deadline, f.hasDeadline = ctx.Deadline()
	return f.res, f.err
}

// fakeTask is a task answer. The client only checks that one is there.
type fakeTask struct{ agenttool.Task }

// recordedFailure is the failure record a box's error result carries, in
// maker's namespace.
type recordedFailure failure

func (recordedFailure) RecordNS() string { return handshake.MakerRecordNS }

// answer is the text result of v as JSON, the way the box answers.
func answer(t *testing.T, v any) agenttool.Result {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return agenttool.Text(string(b))
}

// failedWith is an error result whose record carries partial.
func failedWith(t *testing.T, partial any) agenttool.Result {
	t.Helper()
	b, err := json.Marshal(partial)
	if err != nil {
		t.Fatal(err)
	}
	res := agenttool.Text("the tool failed")
	res.Details = recordedFailure{Partial: b}
	return res
}

// expectInline fails the test when the call's context carries a task store:
// the client runs its calls inline.
func expectInline(t *testing.T, f *fakeCaller) {
	t.Helper()
	if _, ok := agenttool.TasksFrom(f.ctx); ok {
		t.Error("the call's context carries a task store; a box call must run inline")
	}
}

func TestBoxMake(t *testing.T) {
	made := workspace.Made{ID: "place-1", Workdir: "/work", Persistent: true}
	for _, tc := range []struct {
		name      string
		opts      BoxMake
		res       agenttool.Result
		err       error
		wantArgs  string
		want      workspace.Made
		wantFound bool
		wantErr   string
	}{
		{
			name:     "the answer's made",
			opts:     BoxMake{Mode: workspace.ModeRW, Persistent: true},
			res:      answer(t, map[string]any{"made": made}),
			wantArgs: fmt.Sprintf(`{"mode":%q,"persistent":true}`, workspace.ModeRW),
			want:     made,
		},
		{
			name:     "the defaults are not sent",
			res:      answer(t, map[string]any{"made": made}),
			wantArgs: `{}`,
			want:     made,
		},
		{
			name:      "a found place is found",
			opts:      BoxMake{Persistent: true},
			res:       answer(t, map[string]any{"made": made, "found": true}),
			want:      made,
			wantFound: true,
		},
		{
			name: "found false is made",
			opts: BoxMake{Persistent: true},
			res:  answer(t, map[string]any{"made": made, "found": false}),
			want: made,
		},
		{
			name: "the box's whole statement is the place's",
			res:  answer(t, map[string]any{"made": made, "place": workspace.Place{Notes: []workspace.Note{{Text: "a check"}}}}),
			want: workspace.Made{ID: "place-1", Workdir: "/work", Persistent: true, Place: workspace.Place{Notes: []workspace.Note{{Text: "a check"}}}},
		},
		{
			name:    "a failure's partial is the place it left behind",
			res:     failedWith(t, made),
			err:     errors.New("docker run failed"),
			want:    made,
			wantErr: "docker run failed",
		},
		{
			name:    "a failure with no record has no partial",
			res:     agenttool.Text("make refused"),
			err:     errors.New("make refused"),
			wantErr: "make refused",
		},
		{
			name:    "a task answer is an error",
			res:     agenttool.Result{Task: fakeTask{}},
			wantErr: "ran as a task",
		},
		{
			name:    "an answer that is not the result",
			res:     agenttool.Text("not json"),
			wantErr: "is not its result",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeCaller{res: tc.res, err: tc.err}
			got, err := NewBox(f).Make(context.Background(), tc.opts)
			expectInline(t, f)
			if f.call.Tool != "make" {
				t.Errorf("tool = %q, want make", f.call.Tool)
			}
			if tc.wantArgs != "" && string(f.call.Args) != tc.wantArgs {
				t.Errorf("args = %s, want %s", f.call.Args, tc.wantArgs)
			}
			checkErr(t, err, tc.wantErr)
			if want := (BoxPlace{Made: tc.want, Found: tc.wantFound}); !reflect.DeepEqual(got, want) {
				t.Errorf("Make = %+v, want %+v", got, want)
			}
		})
	}
}

func TestBoxReturnAndAbandon(t *testing.T) {
	back := BoxReturned{
		Returned: workspace.Returned{Repos: []workspace.ReturnedRepo{{Path: "app", Branch: "workspace/x/main", Head: "abc", Commits: 2}}},
		Checks:   []BoxCheck{{Check: "test", State: "passed", LastRun: 1, TreeIsRun: "true"}},
	}
	for _, tc := range []struct {
		name    string
		end     func(*Box, context.Context) (BoxReturned, error)
		tool    string
		res     agenttool.Result
		err     error
		want    BoxReturned
		wantErr string
	}{
		{
			name: "return's answer",
			end:  (*Box).Return,
			tool: "return",
			res:  answer(t, back),
			want: back,
		},
		{
			name: "abandon's answer",
			end:  (*Box).Abandon,
			tool: "abandon",
			res:  answer(t, back),
			want: back,
		},
		{
			name:    "return's partial beside its error",
			end:     (*Box).Return,
			tool:    "return",
			res:     failedWith(t, workspace.Returned{Notes: []string{"kept"}}),
			err:     errors.New("app not landed"),
			want:    BoxReturned{Returned: workspace.Returned{Notes: []string{"kept"}}},
			wantErr: "app not landed",
		},
		{
			name:    "return as a task is an error",
			end:     (*Box).Return,
			tool:    "return",
			res:     agenttool.Result{Task: fakeTask{}},
			wantErr: "ran as a task",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeCaller{res: tc.res, err: tc.err}
			got, err := tc.end(NewBox(f), context.Background())
			expectInline(t, f)
			if f.call.Tool != tc.tool {
				t.Errorf("tool = %q, want %q", f.call.Tool, tc.tool)
			}
			checkErr(t, err, tc.wantErr)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("result = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// TestABoxsEndIsNotCutByTheCallersCancel: what ends a place or moves its work, called with
// the harness's turn cancelled, still runs, under BoxEndTimeout.
func TestABoxsEndIsNotCutByTheCallersCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for name, call := range map[string]func(*Box) error{
		"return": func(l *Box) error { _, err := l.Return(ctx); return err },
		"bring":  func(l *Box) error { _, err := l.Bring(ctx, "0123456789ab", "x"); return err },
		"land":   func(l *Box) error { _, err := l.Land(ctx, "0123456789ab"); return err },
		"drop":   func(l *Box) error { _, err := l.Drop(ctx, "0123456789ab"); return err },
	} {
		t.Run(name, func(t *testing.T) {
			f := &fakeCaller{res: answer(t, struct{}{})}
			if err := call(NewBox(f)); err != nil {
				t.Fatal(err)
			}
			if f.ctxErr != nil {
				t.Errorf("the call's context was done (%v); the caller's cancel reached it", f.ctxErr)
			}
			if !f.hasDeadline {
				t.Fatal("the call has no deadline")
			}
			if left := time.Until(f.deadline); left > BoxEndTimeout || left < BoxEndTimeout-time.Minute {
				t.Errorf("the call's deadline is %v away, want about %v", left, BoxEndTimeout)
			}
		})
	}
}

func TestBoxSweep(t *testing.T) {
	swept := []workspace.Swept{{ID: "place-0"}}
	f := &fakeCaller{res: answer(t, swept)}
	got, err := NewBox(f).Sweep(context.Background())
	expectInline(t, f)
	if err != nil {
		t.Fatal(err)
	}
	if f.call.Tool != "sweep" {
		t.Errorf("tool = %q, want sweep", f.call.Tool)
	}
	if len(got) != 1 || got[0].ID != "place-0" {
		t.Errorf("Sweep = %+v, want the place-0 swept", got)
	}
}

// The places set's calls send the ids they are given, and read the maker's
// answers.
func TestBoxPlacesCalls(t *testing.T) {
	const id = "0123456789ab"
	made := map[string]any{"made": workspace.Made{ID: id}, "found": true}
	place := BoxPlace{Made: workspace.Made{ID: id}, Found: true}
	brought := workspace.Brought{Repos: []workspace.BroughtRepo{{Path: "."}}}
	landed := BoxReturned{Returned: workspace.Returned{Notes: []string{"landed"}}}
	children := []workspace.DerivedChild{{ID: id}}
	ctx := context.Background()
	for _, tc := range []struct {
		tool, args string
		res        any
		call       func(*Box) (any, error)
		want       any
	}{
		{"derive", `{"from":"ffffffffffff"}`, made,
			func(b *Box) (any, error) { return b.Derive(ctx, BoxDerive{From: "ffffffffffff"}) }, place},
		{"derive", `{"from":"ffffffffffff","group":"site","member":"web"}`, made,
			func(b *Box) (any, error) {
				return b.Derive(ctx, BoxDerive{From: "ffffffffffff", Group: "site", Member: "web"})
			}, place},
		{"reopen", `{"place":"0123456789ab"}`, made,
			func(b *Box) (any, error) { return b.Reopen(ctx, id) }, place},
		{"bring", `{"from":"0123456789ab","as":"x"}`, brought,
			func(b *Box) (any, error) { return b.Bring(ctx, id, "x") }, brought},
		{"land", `{"place":"0123456789ab"}`, landed,
			func(b *Box) (any, error) { return b.Land(ctx, id) }, landed},
		{"drop", `{"place":"0123456789ab"}`, workspace.Dropped{},
			func(b *Box) (any, error) { return b.Drop(ctx, id) }, workspace.Dropped{}},
		{"derived", `{"of":"0123456789ab"}`, map[string]any{"derived": children},
			func(b *Box) (any, error) { return b.Derived(ctx, id) }, children},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			f := &fakeCaller{res: answer(t, tc.res)}
			got, err := tc.call(NewBox(f))
			expectInline(t, f)
			if err != nil {
				t.Fatal(err)
			}
			if f.call.Tool != tc.tool || string(f.call.Args) != tc.args {
				t.Errorf("sent %s %s, want %s %s", f.call.Tool, f.call.Args, tc.tool, tc.args)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("answer %+v, want %+v", got, tc.want)
			}
		})
	}
}

// A refusal keeps its code beside the mode it names, and its text is the box's.
func TestABoxsRefusalHasItsReason(t *testing.T) {
	res := agenttool.Text("refused")
	res.Details = recordedFailure{ModeUnsupported: true, Reason: "cap"}
	_, err := NewBox(&fakeCaller{res: res, err: errors.New("refused")}).Make(context.Background(), BoxMake{})
	if err == nil || err.Error() != "refused" || Reason(err) != "cap" || !errors.Is(err, workspace.ErrModeUnsupported) {
		t.Errorf("err = %v, reason %q", err, Reason(err))
	}
}

// checkErr fails the test unless err is nil when want is "", and otherwise an
// error whose text contains want.
func checkErr(t *testing.T, err error, want string) {
	t.Helper()
	switch {
	case want == "" && err != nil:
		t.Fatalf("unexpected error: %v", err)
	case want != "" && (err == nil || !strings.Contains(err.Error(), want)):
		t.Fatalf("error = %v, want one containing %q", err, want)
	}
}
