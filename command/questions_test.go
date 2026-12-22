package command

import (
	"context"
	"strings"
	"testing"

	"github.com/ChristopherDavenport/workspace-mcp/connect"
	"github.com/ChristopherDavenport/workspace-mcp/tools"
)

// InProcess passes its ConnectOptions on: with QuestionsAsResults every tool
// it lists takes mcp_continue.
func TestInProcessTakesQuestionsAsResults(t *testing.T) {
	for _, tc := range []struct {
		name string
		on   bool
	}{{"off", false}, {"on", true}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			x, err := InProcess(ctx, ServeOptions{Dir: t.TempDir(), Processes: true, Env: tools.DefaultEnv(nil)}, Options{},
				connect.ConnectOptions{QuestionsAsResults: tc.on})
			if err != nil {
				t.Fatal(err)
			}
			defer x.Close()
			listed, err := x.Tools(ctx)
			if err != nil || len(listed) == 0 {
				t.Fatalf("%d tools, %v", len(listed), err)
			}
			for _, tl := range listed {
				if got := strings.Contains(string(tl.Definition.Parameters), `"mcp_continue"`); got != tc.on {
					t.Errorf("%s: mcp_continue listed %v, want %v", tl.Name(), got, tc.on)
				}
			}
		})
	}
}
