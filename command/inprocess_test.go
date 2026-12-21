package command

// The parity test: the in-process offering and a serve reached over a pipe, for the same flags,
// give the same offering, tool list, statement and results.

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agenttool"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/connect"
	"github.com/ChristopherDavenport/workspace-mcp/tools"
)

// callBoth is one call made through x as a decision makes it: the claim first, its rewrite, then the call.
func callOn(t *testing.T, ctx context.Context, x connect.Executor, tool, args string) string {
	t.Helper()
	c := connect.Call{Tool: tool, Call: agenttool.Call{ID: tool, Args: json.RawMessage(args)}}
	f, err := x.Facts(ctx, c)
	if err != nil {
		return "facts: " + err.Error()
	}
	if f.Rewrite != nil {
		c.Args = f.Rewrite
	}
	res, err := x.Call(agenttool.ContextWithTasks(ctx, nil), c)
	if err != nil {
		return "error: " + err.Error()
	}
	return tools.Text(res)
}

func asJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestInProcessIsExactlyWhatServeOffers(t *testing.T) {
	const checksJSON = `{"checks":{"mine":{"plan":{"run":[{"argv":["true"]}]},"description":"a check"}}}`
	const workspaceMD = "---\nchecks:\n  proj:\n    run: [\"true\"]\n---\nPROJECT-BODY\n"
	for _, tc := range []struct {
		name  string
		files map[string]string
		flags func(dir, outside string) []string
		sets  []string // set IDs that must be offered beyond the standard one
	}{
		{"plain", nil, func(d, _ string) []string { return []string{"--dir", d} }, nil},
		{"processes", nil, func(d, _ string) []string { return []string{"--dir", d, "--processes"} }, nil},
		{"checks configured", nil, func(d, o string) []string { return []string{"--dir", d, "--checks", filepath.Join(o, "checks.json")} }, []string{"workspace-mcp/check"}},
		{"ecosystem checks", map[string]string{"go.mod": "module m\n"}, func(d, _ string) []string { return []string{"--dir", d, "--ecosystem-checks", "go"} }, []string{"workspace-mcp/check"}},
		{"language servers", nil, func(d, _ string) []string { return []string{"--dir", d, "--processes", "--language-servers", "go"} }, []string{"workspace-mcp/language"}},
		{"a project workspace.md", map[string]string{"workspace.md": workspaceMD}, func(d, _ string) []string { return []string{"--dir", d, "--project-file", "on"} }, []string{"workspace-mcp/check"}},
		{"a read limit and a made part", nil, func(d, _ string) []string {
			return []string{"--dir", d, "--max-read", "4096", "--place-json", `{"notes":[{"source":"made","text":"a note of the made part"}]}`}
		}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			outside, dir := t.TempDir(), t.TempDir()
			if err := os.WriteFile(filepath.Join(outside, "checks.json"), []byte(checksJSON), 0o600); err != nil {
				t.Fatal(err)
			}
			for n, c := range tc.files {
				if err := os.WriteFile(filepath.Join(dir, n), []byte(c), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			flags := tc.flags(dir, outside)
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			co := connect.ConnectOptions{Name: "test", Version: "1", Sets: askHarness}
			var stderr bytes.Buffer
			local, err := InProcess(ctx, flags, Stdio{Err: &stderr}, Options{}, co)
			if err != nil {
				t.Fatalf("%v: %s", err, stderr.String())
			}
			t.Cleanup(func() { local.Close() })
			wire := startServer(t, flags...).r

			// The offering: sets (ID, version, harness mark), the descriptor, project and digest.
			if a, b := asJSON(t, local.Sets()), asJSON(t, wire.Sets()); a != b {
				t.Errorf("sets differ:\n in process %s\n over a pipe %s", a, b)
			}
			for _, id := range append([]string{"workspace-mcp/standard", "workspace-mcp/nothing"}, tc.sets...) {
				if local.Serves(id) != wire.Serves(id) {
					t.Errorf("Serves(%s): %v in process, %v over a pipe", id, local.Serves(id), wire.Serves(id))
				}
			}
			for _, id := range tc.sets {
				if !local.Serves(id) {
					t.Errorf("the set %s is not offered", id)
				}
			}
			if a, b := asJSON(t, local.Descriptor()), asJSON(t, wire.Descriptor()); a != b {
				t.Errorf("descriptor: %s vs %s", a, b)
			}
			if local.Project() != wire.Project() || local.ServersDigest() != wire.ServersDigest() {
				t.Error("project or servers digest differ")
			}
			// The tools: names, set of each, schemas, claims and read-only marks, in order.
			lt, _ := local.Tools(ctx)
			wt, _ := wire.Tools(ctx)
			if len(lt) != len(wt) {
				t.Fatalf("%d tools in process, %d over a pipe", len(lt), len(wt))
			}
			for i := range lt {
				if !reflect.DeepEqual(lt[i], wt[i]) {
					t.Errorf("tool %d (%s) differs:\n %+v\n %+v", i, lt[i].Name(), lt[i], wt[i])
				}
			}
			// The statement.
			lp, err := local.Place(ctx)
			if err != nil {
				t.Fatal(err)
			}
			wp, err := wire.Place(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if a, b := asJSON(t, lp), asJSON(t, wp); a != b {
				t.Errorf("statements differ:\n in process %s\n over a pipe %s", a, b)
			}
			// One call of each tool that runs offline, in the same directory.
			if out := callOn(t, ctx, local, "write", `{"path":"f.txt","content":"hello\n"}`); strings.HasPrefix(out, "error") || strings.HasPrefix(out, "facts") {
				t.Fatalf("write: %s", out)
			}
			calls := []struct{ tool, args string }{
				{"read", `{"path":"f.txt"}`}, {"read", `{"path":"missing.txt"}`}, {"ls", `{}`},
				{"glob", `{"pattern":"*.txt"}`}, {"grep", `{"pattern":"hel+o"}`}, {"bash", `{"command":"echo hi"}`},
			}
			for _, name := range []string{"check_status"} {
				if slices.ContainsFunc(lt, func(x connect.Tool) bool { return x.Name() == name }) {
					calls = append(calls, struct{ tool, args string }{name, `{}`})
				}
			}
			for _, c := range calls {
				a, b := callOn(t, ctx, local, c.tool, c.args), callOn(t, ctx, wire, c.tool, c.args)
				if a != b {
					t.Errorf("%s %s:\n in process %q\n over a pipe %q", c.tool, c.args, a, b)
				}
			}
			// The files the offering serves, as the wire executor reads them.
			if a, b := readFile(t, local.Remote, "f.txt"), readFile(t, wire, "f.txt"); a != b || a != "hello\n" {
				t.Errorf("FS: %q vs %q", a, b)
			}
		})
	}
}

func readFile(t *testing.T, r *connect.Remote, name string) string {
	t.Helper()
	b, err := r.FS().(interface {
		ReadFile(string) ([]byte, error)
	}).ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// Close ends what InProcess started: the connection, the language servers and the workspace, and a
// second Close of a closed one does no harm to what it ended.
func TestInProcessCloseEndsWhatItStarted(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	local, err := InProcess(ctx, []string{"--dir", dir, "--processes", "--language-servers", "go"}, Stdio{Err: io.Discard}, Options{}, connect.ConnectOptions{Name: "t", Version: "1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := local.Close(); err != nil {
		t.Errorf("close: %v", err)
	}
	if _, err := local.Facts(ctx, connect.Call{Tool: "read"}); err == nil {
		t.Error("the executor works after its close")
	}
}

// A flag serve refuses is refused here, with its message on std.Err.
func TestInProcessRefusesWhatServeRefuses(t *testing.T) {
	var stderr bytes.Buffer
	_, err := InProcess(context.Background(), []string{"--dir", t.TempDir(), "--project-file", "maybe"}, Stdio{Err: &stderr}, Options{}, connect.ConnectOptions{})
	if err == nil || !strings.Contains(stderr.String(), "--project-file") {
		t.Errorf("%v, %q", err, stderr.String())
	}
	var _ sdk.Transport
}
