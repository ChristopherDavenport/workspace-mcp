package command

// The parity test: the in-process offering and a serve reached over a pipe, for the same options,
// give the same offering, tool list, statement, instructions and results; and the lifetime of the
// in-process one.

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agenttool"
	workspace "github.com/ChristopherDavenport/agentworkspace"

	"github.com/ChristopherDavenport/workspace-mcp/check"
	"github.com/ChristopherDavenport/workspace-mcp/connect"
	"github.com/ChristopherDavenport/workspace-mcp/handshake"
	"github.com/ChristopherDavenport/workspace-mcp/tools"
	"github.com/ChristopherDavenport/workspace-mcp/toolset"
)

// callOn is one call made through x as a decision makes it: the claim first, its rewrite, then the call.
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

const harnessSetID = "test/harness"

// harnessOptions is a program whose sets add a small set marked for the harness, which serve never
// offers by itself: a client gets it only by asking for its ID.
func harnessOptions() Options {
	return Options{Sets: func(workspace.Workspace, *tools.Files) ([]toolset.Builder, error) {
		return []toolset.Builder{toolset.Standard(), func(toolset.Env) (toolset.Set, error) {
			tl := agenttool.NewFunc("harness_tool", "A tool for the harness.", json.RawMessage(`{"type":"object","properties":{}}`),
				func(context.Context, agenttool.Call) (agenttool.Result, error) {
					return agenttool.Text("harness ran"), nil
				})
			return toolset.Set{ID: harnessSetID, Version: "1", Harness: true, Tools: []agenttool.Tool{tl}}, nil
		}}, nil
	}}
}

func TestInProcessIsExactlyWhatServeOffers(t *testing.T) {
	const checksJSON = `{"checks":{"mine":{"plan":{"run":[{"argv":["true"]}]},"description":"a check"}}}`
	const workspaceMD = "---\nchecks:\n  proj:\n    run: [\"true\"]\n---\nPROJECT-BODY\n"
	const serversJSON = `{"servers":[{"name":"echoer","description":"says","command":"echo","args":["x"]}]}`
	mine := map[string]check.Check{"mine": {Plan: workspace.Plan{Run: []workspace.PlanCommand{{Argv: []string{"true"}}}}, Description: "a check"}}
	madePart := &workspace.Place{Notes: []workspace.Note{{Source: workspace.SourceMade, Text: "a note of the made part"}}}
	for _, tc := range []struct {
		name    string
		files   map[string]string
		flags   func(dir, outside string) []string
		opts    func(dir string) ServeOptions
		program Options
		ask     []string // the harness sets the client asks for
		co      func(*connect.ConnectOptions)
		sets    []string // set IDs that must be offered beyond the standard one
	}{
		{name: "plain", flags: func(d, _ string) []string { return []string{"--dir", d} }, opts: func(d string) ServeOptions { return ServeOptions{Dir: d} }},
		{name: "processes", flags: func(d, _ string) []string { return []string{"--dir", d, "--processes"} }, opts: func(d string) ServeOptions { return ServeOptions{Dir: d, Processes: true} }},
		{name: "checks configured", flags: func(d, o string) []string { return []string{"--dir", d, "--checks", filepath.Join(o, "checks.json")} },
			opts: func(d string) ServeOptions { return ServeOptions{Dir: d, Checks: mine} }, sets: []string{"workspace-mcp/check"}},
		{name: "ecosystem checks", files: map[string]string{"go.mod": "module m\n"}, flags: func(d, _ string) []string { return []string{"--dir", d, "--ecosystem-checks", "go"} },
			opts: func(d string) ServeOptions { return ServeOptions{Dir: d, EcosystemChecks: []string{"go"}} }, sets: []string{"workspace-mcp/check"}},
		{name: "language servers", flags: func(d, _ string) []string { return []string{"--dir", d, "--processes", "--language-servers", "go"} },
			opts: func(d string) ServeOptions { return ServeOptions{Dir: d, Processes: true, Language: []string{"go"}} }, sets: []string{"workspace-mcp/language"}},
		{name: "a project workspace.md", files: map[string]string{"workspace.md": workspaceMD}, flags: func(d, _ string) []string { return []string{"--dir", d, "--project-file", "on"} },
			opts: func(d string) ServeOptions { return ServeOptions{Dir: d, ProjectFile: true} }, sets: []string{"workspace-mcp/check"}},
		{name: "a made part and a read limit asked by the client",
			flags: func(d, _ string) []string {
				return []string{"--dir", d, "--max-read", "4096", "--place-json", `{"notes":[{"source":"made","text":"a note of the made part"}]}`}
			},
			opts: func(d string) ServeOptions { return ServeOptions{Dir: d, MaxRead: 4096, Place: madePart} },
			co:   func(c *connect.ConnectOptions) { c.MaxReadBytes = 100 }},
		{name: "declared servers", flags: func(d, o string) []string {
			return []string{"--dir", d, "--processes", "--servers", filepath.Join(o, "servers.json")}
		},
			opts: func(d string) ServeOptions {
				return ServeOptions{Dir: d, Processes: true, Servers: []handshake.DeclaredServer{{Name: "echoer", Description: "says", Command: "echo", Args: []string{"x"}}}}
			}},
		{name: "a harness set, not asked for", flags: func(d, _ string) []string { return []string{"--dir", d} }, opts: func(d string) ServeOptions { return ServeOptions{Dir: d} }, program: harnessOptions()},
		{name: "a harness set, asked for", flags: func(d, _ string) []string { return []string{"--dir", d} }, opts: func(d string) ServeOptions { return ServeOptions{Dir: d} },
			program: harnessOptions(), ask: []string{harnessSetID}, sets: []string{harnessSetID}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			outside, dir := t.TempDir(), t.TempDir()
			for n, c := range map[string]string{"checks.json": checksJSON, "servers.json": serversJSON} {
				if err := os.WriteFile(filepath.Join(outside, n), []byte(c), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			for n, c := range tc.files {
				if err := os.WriteFile(filepath.Join(dir, n), []byte(c), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			co := connect.ConnectOptions{Name: "test", Version: "1", Sets: tc.ask}
			if tc.co != nil {
				tc.co(&co)
			}
			local, err := InProcess(ctx, withEnv(tc.opts(dir)), tc.program, co)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { local.Close() })
			wire := startServerAsking(t, tc.program, co, tc.flags(dir, outside)...).r

			if a, b := asJSON(t, local.Sets()), asJSON(t, wire.Sets()); a != b {
				t.Errorf("sets differ:\n in process %s\n over a pipe %s", a, b)
			}
			for _, id := range append([]string{"workspace-mcp/standard", "workspace-mcp/nothing", harnessSetID}, tc.sets...) {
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
			if local.Instructions() != wire.Instructions() {
				t.Errorf("instructions differ:\n %q\n %q", local.Instructions(), wire.Instructions())
			}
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
			if tc.opts(dir).Servers != nil {
				ls, lerr := local.Servers(ctx)
				ws, werr := wire.Servers(ctx)
				if lerr != nil || werr != nil || asJSON(t, ls) != asJSON(t, ws) || len(ls) != 1 {
					t.Errorf("declared servers: %v %v / %v %v", ls, lerr, ws, werr)
				}
			}
			if out := callOn(t, ctx, local, "write", `{"path":"f.txt","content":"hello\n"}`); strings.HasPrefix(out, "error") || strings.HasPrefix(out, "facts") {
				t.Fatalf("write: %s", out)
			}
			big := strings.Repeat("0123456789", 50) + "\n"
			if err := os.WriteFile(filepath.Join(dir, "big.txt"), []byte(big), 0o644); err != nil {
				t.Fatal(err)
			}
			calls := []struct{ tool, args string }{
				{"read", `{"path":"f.txt"}`}, {"read", `{"path":"missing.txt"}`}, {"read", `{"path":"big.txt"}`}, {"ls", `{}`},
				{"glob", `{"pattern":"*.txt"}`}, {"grep", `{"pattern":"hel+o"}`}, {"bash", `{"command":"echo hi"}`},
				// A background task started and run to its end, and its wait.
				{"background", `{"action":"start","command":"echo done-marker"}`},
				{"harness_tool", `{}`}, {"check_status", `{}`},
			}
			for _, c := range calls {
				if !hasTool(lt, c.tool) && c.tool != "read" && c.tool != "ls" && c.tool != "glob" && c.tool != "grep" && c.tool != "bash" && c.tool != "background" {
					continue
				}
				a, b := callOn(t, ctx, local, c.tool, c.args), callOn(t, ctx, wire, c.tool, c.args)
				if c.tool == "background" && (!strings.Contains(a, "done-marker") || !strings.Contains(b, "done-marker")) {
					t.Errorf("a background task did not run to its end: %q vs %q", a, b)
				}
				if a != b && c.tool != "background" {
					t.Errorf("%s %s:\n in process %q\n over a pipe %q", c.tool, c.args, a, b)
				}
			}
			// A process started through the executor, as its file reads and writes are.
			if tc.opts(dir).Processes {
				for name, x := range map[string]*connect.Remote{"in process": local.Remote, "over a pipe": wire} {
					out, err := x.Exec(ctx, workspace.Command{Args: []string{"echo", "started"}})
					if err != nil || !strings.Contains(string(out.Stdout), "started") {
						t.Errorf("%s: Exec: %v %+v", name, err, out)
					}
				}
			}
			if a, b := readFile(t, local.Remote, "f.txt"), readFile(t, wire, "f.txt"); a != b || a != "hello\n" {
				t.Errorf("FS: %q vs %q", a, b)
			}
		})
	}
}

func hasTool(list []connect.Tool, name string) bool {
	for _, x := range list {
		if x.Name() == name {
			return true
		}
	}
	return false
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

func goroutinesSettle(t *testing.T, before int) {
	t.Helper()
	for range 200 {
		if runtime.NumGoroutine() <= before {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	buf := make([]byte, 1<<16)
	n := runtime.Stack(buf, true)
	t.Errorf("%d goroutines after Close, %d before:\n%s", runtime.NumGoroutine(), before, buf[:n])
}

// Close ends what InProcess started and leaves no goroutine; a second Close is the first's answer.
func TestInProcessCloseEndsWhatItStarted(t *testing.T) {
	ctx := context.Background()
	before := runtime.NumGoroutine()
	local, err := InProcess(ctx, ServeOptions{Env: tools.DefaultEnv(nil), Dir: t.TempDir(), Processes: true, Language: []string{"go"}}, Options{}, connect.ConnectOptions{Name: "t", Version: "1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := local.Close(); err != nil {
		t.Errorf("close: %v", err)
	}
	if err := local.Close(); err != nil {
		t.Errorf("a second close: %v", err)
	}
	if _, err := local.Facts(ctx, connect.Call{Tool: "read"}); err == nil {
		t.Error("the executor works after its close")
	}
	goroutinesSettle(t, before)
}

// A call in flight ends when the context ends, and when Close is called; no goroutine is left.
func TestInProcessCancelsARunningCallWithItsContextAndItsClose(t *testing.T) {
	for _, how := range []string{"the context ends", "Close"} {
		t.Run(how, func(t *testing.T) {
			before := runtime.NumGoroutine()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			dir := t.TempDir()
			local, err := InProcess(ctx, ServeOptions{Env: tools.DefaultEnv(nil), Dir: dir, Processes: true}, Options{}, connect.ConnectOptions{Name: "t", Version: "1"})
			if err != nil {
				t.Fatal(err)
			}
			marker := filepath.Join(dir, "still-running")
			done := make(chan string, 1)
			go func() {
				done <- callOn(t, context.Background(), local, "bash", `{"command":"touch `+marker+`; sleep 120","timeout_seconds":120}`)
			}()
			for range 400 {
				if _, err := os.Stat(marker); err == nil {
					break
				}
				time.Sleep(25 * time.Millisecond)
			}
			start := time.Now()
			if how == "Close" {
				if err := local.Close(); err != nil {
					t.Errorf("close: %v", err)
				}
			} else {
				cancel()
			}
			select {
			case out := <-done:
				if !strings.Contains(out, "error") && !strings.Contains(out, "cancel") && !strings.Contains(out, "exit") {
					t.Logf("the call ended with %q", out)
				}
			case <-time.After(30 * time.Second):
				t.Fatal("the running call was not ended")
			}
			if time.Since(start) > 20*time.Second {
				t.Error("it took the command's own timeout")
			}
			local.Close()
			goroutinesSettle(t, before)
		})
	}
}

// What the caller gives as the environment is what the tools' processes start with: a variable
// the process holds and the caller left out never reaches bash; read roots and followed links
// are honoured.
func TestInProcessHonoursTheCallersEnvAndWorkspaceOptions(t *testing.T) {
	t.Setenv("X", "canary-secret-value")
	ctx := context.Background()
	dir, outside := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "o.txt"), []byte("outside\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// With the default environment the heuristic misses X (its name looks like nothing).
	def, err := InProcess(ctx, ServeOptions{Env: tools.DefaultEnv(nil), Dir: dir, Processes: true}, Options{}, connect.ConnectOptions{Name: "t", Version: "1"})
	if err != nil {
		t.Fatal(err)
	}
	if out := callOn(t, ctx, def, "bash", `{"command":"env"}`); !strings.Contains(out, "canary-secret-value") {
		t.Skipf("the default environment already strips X: %q", out)
	}
	def.Close()
	// With the caller's environment, which has no X, it does not reach bash.
	env := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir}
	local, err := InProcess(ctx, ServeOptions{Dir: dir, Processes: true, Env: env, Local: []workspace.LocalOption{workspace.WithReadRoots(outside)}}, Options{}, connect.ConnectOptions{Name: "t", Version: "1"})
	if err != nil {
		t.Fatal(err)
	}
	defer local.Close()
	if out := callOn(t, ctx, local, "bash", `{"command":"env"}`); strings.Contains(out, "canary-secret-value") || strings.Contains(out, "X=") {
		t.Errorf("the canary reached bash: %q", out)
	}
	if out := callOn(t, ctx, local, "read", `{"path":"`+filepath.Join(outside, "o.txt")+`"}`); !strings.Contains(out, "outside") {
		t.Errorf("a read root is not honoured: %q", out)
	}
	// Without the read root the same read is refused.
	plain, err := InProcess(ctx, ServeOptions{Dir: dir, Processes: true, Env: env}, Options{}, connect.ConnectOptions{Name: "t", Version: "1"})
	if err != nil {
		t.Fatal(err)
	}
	defer plain.Close()
	if out := callOn(t, ctx, plain, "read", `{"path":"`+filepath.Join(outside, "o.txt")+`"}`); strings.Contains(out, "outside\n") {
		t.Errorf("a read outside the directory was served without a read root: %q", out)
	}
}

// The options are validated as serve's flags are, and a nil Stderr does not panic.
func TestInProcessRefusesWhatServeRefusesWithItsMessage(t *testing.T) {
	dir := t.TempDir()
	for name, so := range map[string]ServeOptions{
		"a negative read limit":      {Dir: dir, MaxRead: -1},
		"a local ref":                {Dir: dir, Ref: "x"},
		"a container with no digest": {Dir: dir, Kind: "container"},
		"servers without processes":  {Dir: dir, Servers: []handshake.DeclaredServer{{Name: "a", Command: "echo"}}},
		"an unknown ecosystem":       {Dir: dir, EcosystemChecks: []string{"cobol"}},
		"an unknown language":        {Dir: dir, Language: []string{"cobol"}},
		"a negative language max":    {Dir: dir, LanguageMax: -1},
		"a host with an @":           {Dir: dir, Host: "me@host"},
	} {
		so.Env = tools.DefaultEnv(nil)
		_, err := InProcess(context.Background(), so, Options{}, connect.ConnectOptions{})
		if err == nil || !strings.HasPrefix(err.Error(), "serve options: ") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func withEnv(so ServeOptions) ServeOptions { so.Env = tools.DefaultEnv(nil); return so }

// A nil Env is refused with its fixed words; an empty one is accepted and means nothing.
func TestInProcessRefusesANilEnv(t *testing.T) {
	_, err := InProcess(context.Background(), ServeOptions{Dir: t.TempDir()}, Options{}, connect.ConnectOptions{})
	if err == nil || err.Error() != "serve options: Env: give the tools' environment, e.g. tools.DefaultEnv(pass...)" {
		t.Fatalf("%v", err)
	}
	x, err := InProcess(context.Background(), ServeOptions{Dir: t.TempDir(), Env: []string{}}, Options{}, connect.ConnectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	x.Close()
}
