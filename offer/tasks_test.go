package offer

import (
	"reflect"
	"testing"

	"github.com/ChristopherDavenport/agenttool/mcpserver"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/toolset"
)

// A session's tasks have their output served, to read while they run, and
// the server's own TTL: it counts from a task's end, so no task is
// forgotten while it runs, however long that is.
func TestTheServedTasksKeepTheirOutputWhileTheyRun(t *testing.T) {
	var got []mcpserver.TasksOptions
	prev := addTasks
	addTasks = func(s *sdk.Server, o mcpserver.TasksOptions) (*mcpserver.TaskServer, error) {
		got = append(got, o)
		return prev(s, o)
	}
	t.Cleanup(func() { addTasks = prev })
	srv, err := NewServer(ServeOptions{Name: "workspace-mcp", Version: "test", Processes: true}, toolEnv(t), toolset.Standard())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	if _, err := srv.session(); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("tasks were added %d times, want once", len(got))
	}
	// FindTask is there, so that a relayed task keeps its id, and finds nothing.
	if got[0].FindTask == nil {
		t.Error("the server's tasks options have no FindTask")
	} else if task, err := got[0].FindTask(t.Context(), "an id"); task != nil || err != nil {
		t.Errorf("FindTask = %v, %v; want nothing", task, err)
	}
	got[0].FindTask = nil
	if want := (mcpserver.TasksOptions{KeepOutput: true}); !reflect.DeepEqual(got[0], want) {
		t.Errorf("the server's tasks options = %+v, want %+v", got[0], want)
	}
}
