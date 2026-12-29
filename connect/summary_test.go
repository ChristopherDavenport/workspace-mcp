package connect

import (
	"strings"
	"testing"

	workspace "github.com/ChristopherDavenport/agentworkspace"
)

// TestSummary is what a return carried back, in the lines a session shows.
func TestSummary(t *testing.T) {
	const head = "0123456789abcdef0123"
	for _, tc := range []struct {
		name string
		r    workspace.Returned
		want string
	}{
		{name: "nothing", want: "nothing to return"},
		{
			name: "a repository landed",
			r:    workspace.Returned{Repos: []workspace.ReturnedRepo{{Path: "app", Branch: "workspace/abc/main", Head: head, Commits: 3}}},
			want: "app: landed on workspace/abc/main at 0123456789ab (3 commits)",
		},
		{
			name: "a short head is shown whole",
			r:    workspace.Returned{Repos: []workspace.ReturnedRepo{{Path: ".", Branch: "b", Head: "abc", Commits: 1}}},
			want: ".: landed on b at abc (1 commit)",
		},
		{
			name: "a repository with no new work",
			r:    workspace.Returned{Repos: []workspace.ReturnedRepo{{Path: ".", Head: head}}},
			want: ".: no new work (at 0123456789ab)",
		},
		{
			name: "a repository not landed, retryable, its bundle kept",
			r:    workspace.Returned{Repos: []workspace.ReturnedRepo{{Path: "app", Err: "ref moved", Retryable: true, Bundle: "/state/app.bundle"}}},
			want: "app: not landed: ref moved (retryable) bundle kept at /state/app.bundle",
		},
		{
			name: "a repository not landed, its clone kept",
			r:    workspace.Returned{Repos: []workspace.ReturnedRepo{{Path: "app", Err: "pack failed", Clone: "/state/app"}}},
			want: "app: not landed: pack failed clone kept at /state/app",
		},
		{
			name: "discards",
			r:    workspace.Returned{Discards: workspace.DiscardList{Total: 2, Bytes: 4096}},
			want: "discarded 2 files outside the repositories (4096 bytes)",
		},
		{
			name: "no discards is not said",
			r:    workspace.Returned{Discards: workspace.DiscardList{Items: []workspace.Discard{{Path: "x"}}}},
			want: "nothing to return",
		},
		{
			name: "lost worktrees, review and notes in order",
			r: workspace.Returned{
				LostWorktrees: []string{"a", "b"},
				Review:        []workspace.ReviewItem{{Path: ".gitmodules", Reason: "a gitlink"}},
				Notes:         []string{"the resume branch is gone"},
			},
			want: "lost worktrees: a, b\nreview: .gitmodules: a gitlink\nthe resume branch is gone",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := (BoxReturned{Returned: tc.r}).Summary(); got != tc.want {
				t.Errorf("Summary = %q, want %q", got, tc.want)
			}
		})
	}
	// The checks' lines are the last, after the notes.
	r := BoxReturned{Returned: workspace.Returned{Notes: []string{"a note"}}, Checks: []BoxCheck{{Check: "lint", State: "none"}}}
	if got, want := r.Summary(), "a note\ncheck lint: not run, so the returned work is not verified by it"; got != want {
		t.Errorf("Summary = %q, want %q", got, want)
	}
}

// What a return says of a check that was never run, one that failed and one
// whose tree it cannot compare, and of heads no check covers.
func TestCheckLines(t *testing.T) {
	cs := []BoxCheck{
		{Check: "lint", State: "none", TreeIsRun: "unknown"},
		{Check: "test", State: "failed", LastRun: 2, TreeIsRun: "true"},
		{Check: "vet", State: "passed", LastRun: 3, TreeIsRun: "unknown", Uncovered: []BoxHead{{Path: "sub\x1b[2J", Refs: []string{"refs/x"}}}},
	}
	got := strings.Join(checkLines(cs), "\n")
	for _, want := range []string{
		"check lint: not run, so the returned work is not verified by it",
		"check test: failed (run 2) on the tree returned",
		"check vet: passed (run 3); whether the tree returned is the tree it ran on is not known",
		"carried but not covered by any check: sub [2J",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("lines %q lack %q", got, want)
		}
	}
	if strings.ContainsRune(got, 0x1b) {
		t.Errorf("a control character reached the lines: %q", got)
	}
	more := strings.Join(checkLines([]BoxCheck{
		{Check: "go-test", State: "passed", LastRun: 2, TreeIsRun: "true", Manifests: []string{"go.mod", "go.sum"}},
	}), "\n")
	if want := "check go-test: passed (run 2) on the tree returned; go.mod, go.sum changed since the session started, so a pass may rest on that"; more != want {
		t.Errorf("lines = %q, want %q", more, want)
	}
	if checkLines(nil) != nil {
		t.Error("no checks, no lines")
	}
}
