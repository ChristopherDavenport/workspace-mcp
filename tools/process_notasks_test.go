package tools

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/ChristopherDavenport/agenttool"
)

// WithoutTasks the model is offered every action, with the arguments they take.
func TestTheBackgroundToolOffersEveryActionWithoutTasks(t *testing.T) {
	pt := Process(newWS(t, t.TempDir()), 0, WithoutTasks())
	var schema struct {
		Properties map[string]struct {
			Enum []string `json:"enum"`
		} `json:"properties"`
		Required []string `json:"required"`
	}
	if err := json.Unmarshal(pt.Parameters(), &schema); err != nil {
		t.Fatal(err)
	}
	if got, want := schema.Properties["action"].Enum, []string{"start", "list", "output", "wait", "stop"}; !slices.Equal(got, want) {
		t.Errorf("action enum = %v, want %v", got, want)
	}
	for _, name := range []string{"command", "id", "timeout_seconds", "stamp"} {
		if _, ok := schema.Properties[name]; !ok {
			t.Errorf("the model is not offered %s", name)
		}
	}
	if want := []string{"action"}; !slices.Equal(schema.Required, want) {
		t.Errorf("required = %v, want %v", schema.Required, want)
	}
}

// A start is decided the same in both forms: its claim and its stamp are.
func TestAStartsFactsAreTheSameWithoutTasks(t *testing.T) {
	f := newWS(t, t.TempDir())
	with, without := Process(f, 0), Process(f, 0, WithoutTasks())
	for _, args := range []string{
		`{"action":"start","command":"ls -la"}`,
		`{"action":"start","command":"echo x > out.txt; rm -r build"}`,
		`{"action":"start","command":"git push https://me:secret@example.com/r"}`,
	} {
		want, ok, err := agenttool.FactsOf(context.Background(), with, json.RawMessage(args))
		if err != nil || !ok {
			t.Fatalf("facts of %s: %v, %v", args, ok, err)
		}
		got, ok, err := agenttool.FactsOf(context.Background(), without, json.RawMessage(args))
		if err != nil || !ok {
			t.Fatalf("facts of %s without tasks: %v, %v", args, ok, err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("facts of %s without tasks = %+v, want %+v", args, got, want)
		}
	}
	stampedBy(t, without, `{"action":"start","command":"ls -la"}`)
}

// WithoutTasks no task is made, whatever the call's context takes, every action
// answers, and a wait that ends first promises no message.
func TestWithoutTasksEveryActionAnswersAndNoMessageIsPromised(t *testing.T) {
	pt := Process(newWS(t, t.TempDir()), 0, WithoutTasks())
	ctx := agenttool.ContextWithTasks(context.Background(), &agenttool.LocalTasks{})
	res, err := pt.Execute(ctx, agenttool.Call{ID: "c1", Args: json.RawMessage(`{"action":"start","command":"echo one; sleep 30"}`)})
	if err != nil || res.Task != nil || !strings.Contains(Text(res), "[1] running for") {
		t.Fatalf("start = %q, task %v, %v", Text(res), res.Task, err)
	}
	if out, err := call(ctx, pt, `{"action":"list"}`); err != nil || !strings.Contains(out, "[1] running for") {
		t.Errorf("list = %q, %v", out, err)
	}
	if out, err := call(ctx, pt, `{"action":"wait","id":1,"timeout_seconds":1}`); err != nil || !strings.HasSuffix(out, "\n[still running after 1s]") {
		t.Errorf("wait = %q, %v", out, err)
	}
	if out, err := call(ctx, pt, `{"action":"stop","id":1}`); err != nil || !strings.Contains(out, "[1]") {
		t.Errorf("stop = %q, %v", out, err)
	}
	if out, err := call(ctx, pt, `{"action":"list"}`); err != nil || strings.Contains(out, "running") {
		t.Errorf("list once stopped = %q, %v", out, err)
	}
}
