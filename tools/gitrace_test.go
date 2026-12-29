package tools

import (
	"context"
	"sync"
	"testing"
)

// Two agents' commands are checked at once: checking git stash list, which is
// git log without a revision, changes nothing another check reads.
func TestGitChecksRunSideBySide(t *testing.T) {
	a := &Analyzer{Files: newWS(t, t.TempDir())}
	reason := func(cmd string) string {
		c := a.Check(context.Background(), cmd)
		if len(c.Stages) != 1 {
			t.Errorf("%s: %d stages, want 1", cmd, len(c.Stages))
			return ""
		}
		return c.Stages[0].Why
	}
	cmds := []string{"git stash list", "git stash list main", "git log main"}
	want := map[string]string{}
	for _, cmd := range cmds {
		want[cmd] = reason(cmd)
	}
	if want["git stash list main"] == want["git log main"] {
		t.Fatalf("both answer %q: the test tells nothing apart", want["git log main"])
	}
	var wg sync.WaitGroup
	for range 2 {
		for _, cmd := range cmds {
			wg.Go(func() {
				for range 5 {
					if got := reason(cmd); got != want[cmd] {
						t.Errorf("%s: %q beside other checks, want %q", cmd, got, want[cmd])
						return
					}
				}
			})
		}
	}
	wg.Wait()
}
