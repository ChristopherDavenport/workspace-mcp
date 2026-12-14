package offer

import (
	"testing"
	"time"

	"github.com/ChristopherDavenport/agenttool/mcpserver"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/toolset"
)

// A served task keeps for its session's life: the TTL the server gives
// its tasks counts from creation, and a task that runs an hour, the
// default, would be forgotten, its end lost.
func TestTheServedTasksKeepForTheirSession(t *testing.T) {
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
	if len(got) != 1 || got[0].TTL != sessionTaskTTL {
		t.Errorf("the server's tasks options = %+v, want a TTL of %v", got, sessionTaskTTL)
	}
	if sessionTaskTTL < 365*24*time.Hour {
		t.Errorf("the session TTL is %v, under a year", sessionTaskTTL)
	}
}
