package command

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ChristopherDavenport/agenttool"
	workspace "github.com/ChristopherDavenport/agentworkspace"

	"github.com/ChristopherDavenport/workspace-mcp/check"
	"github.com/ChristopherDavenport/workspace-mcp/connect"
	"github.com/ChristopherDavenport/workspace-mcp/tools"
)

const okChecks = `{"checks":{"ok":{"plan":{"run":[{"argv":["sh","-c","echo hello"]}]},"description":"says hello"}},"check_kept_runs":3,"check_clip_bytes":100}`

func callTool(t *testing.T, s *serving, tool, args string) string {
	t.Helper()
	res, err := s.r.Call(s.ctx, connect.Call{Tool: tool, Call: agenttool.Call{ID: tool, Args: json.RawMessage(args)}})
	if err != nil {
		t.Fatalf("%s %s: %v", tool, args, err)
	}
	return tools.Text(res)
}

// TestServeOffersNoCheckToolsByDefault: with no checks there is no check set.
func TestServeOffersNoCheckToolsByDefault(t *testing.T) {
	s := startServer(t, "--dir", t.TempDir())
	if hasSet(s.r, check.SetID) {
		t.Errorf("the check set is offered by default: %v", s.r.Sets())
	}
}

// TestServeChecksFileOffersTheCheckSetAndRunsInPlace: --checks offers the set, the
// statement lists the checks, and a check runs in the served directory with a result
// that says it is not definitive.
func TestServeChecksFileOffersTheCheckSetAndRunsInPlace(t *testing.T) {
	dir := t.TempDir()
	file := writeFile(t, t.TempDir(), "checks.json", okChecks)
	state := t.TempDir()
	s := startServerWith(t, Options{CheckStateDir: filepath.Join(state, "s")}, "--dir", dir, "--checks", file)
	if !hasSet(s.r, check.SetID) {
		t.Fatalf("the check set is not offered: %v", s.r.Sets())
	}
	p, err := s.r.Place(s.ctx)
	if err != nil || p == nil {
		t.Fatalf("place: %+v, %v", p, err)
	}
	var texts []string
	for _, n := range p.Notes {
		texts = append(texts, n.Text)
	}
	if joined := strings.Join(texts, "\n"); !strings.Contains(joined, "check ok: says hello") || !strings.Contains(joined, "not definitive") {
		t.Errorf("the statement: %s", joined)
	}
	var rep check.Report
	text := callTool(t, s, "check", `{"name":"ok"}`)
	if err := json.Unmarshal([]byte(text), &rep); err != nil {
		t.Fatalf("%q: %v", text, err)
	}
	if rep.State != check.StatePassed || rep.Definitive || rep.NotDefinitive == "" || rep.KeptRuns != 3 || rep.Steps.Run.Commands[0].Output != "hello\n" {
		t.Errorf("a check in place: %+v", rep)
	}
	if strings.Contains(text, state) || strings.Contains(text, dir) {
		t.Errorf("a host path in the result: %s", text)
	}
	if _, err := os.Stat(filepath.Join(state, "s", "runs", "1")); err != nil {
		t.Errorf("the run's output is not in the state dir: %v", err)
	}
}

// TestServeTakesChecksFromItsOptions: a Go program passes the checks without a file.
func TestServeTakesChecksFromItsOptions(t *testing.T) {
	cs := map[string]check.Check{"ok": {Plan: workspace.Plan{Run: []workspace.PlanCommand{{Argv: []string{"sh", "-c", "echo hi"}}}}}}
	s := startServerWith(t, Options{Checks: cs, CheckStateDir: filepath.Join(t.TempDir(), "s")}, "--dir", t.TempDir())
	if text := callTool(t, s, "check", `{"name":"ok"}`); !strings.Contains(text, `"state":"passed"`) {
		t.Errorf("check: %s", text)
	}
}

func TestServeRefusesChecksItCannotHonourOrCannotTrust(t *testing.T) {
	dir := t.TempDir()
	outside := t.TempDir()
	for _, tc := range []struct {
		name, file string
		inside     bool
		want       string
	}{
		{"a restore", `{"checks":{"t":{"plan":{"run":[{"argv":["true"]}],"restore":["**/*_test.go"]}}}}`, false, "restore"},
		{"refuse_writes", `{"checks":{"t":{"plan":{"run":[{"argv":["true"]}],"restore":["a/**"]},"refuse_writes":true}}}`, false, "restore"},
		{"a baseline", `{"checks":{"t":{"plan":{"run":[{"argv":["true"]}],"baseline":{"build":[{"argv":["true"]}]}}}}}`, false, "baseline"},
		{"an unknown member", `{"checks":{"t":{"plan":{"run":[{"argv":["true"]}]},"nope":1}}}`, false, "nope"},
		{"no check", `{"checks":{}}`, false, "no check"},
		{"data after", okChecks + ` {}`, false, "after the object"},
		{"inside the served directory", okChecks, true, "outside the served directory"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			where := outside
			if tc.inside {
				where = dir
			}
			file := writeFile(t, where, "checks.json", tc.file)
			var out strings.Builder
			code := Serve(context.Background(), []string{"--dir", dir, "--checks", file}, Stdio{In: strings.NewReader(""), Out: &out, Err: &out}, Options{})
			if code != 2 || !strings.Contains(out.String(), tc.want) {
				t.Errorf("exit %d, output %q; want a usage error naming %q", code, out.String(), tc.want)
			}
		})
	}
	// A name given by the file and by the program's options.
	file := writeFile(t, outside, "dup.json", okChecks)
	var out strings.Builder
	cs := map[string]check.Check{"ok": {Plan: workspace.Plan{Run: []workspace.PlanCommand{{Argv: []string{"true"}}}}}}
	if code := Serve(context.Background(), []string{"--dir", dir, "--checks", file}, Stdio{In: strings.NewReader(""), Out: &out, Err: &out}, Options{Checks: cs}); code != 2 || !strings.Contains(out.String(), `"ok"`) {
		t.Errorf("a repeated name: %d, %q", code, out.String())
	}
}
