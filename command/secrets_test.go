package command

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agenttool"
	workspace "github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/mcpworkspace"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/connect"
	"github.com/ChristopherDavenport/workspace-mcp/handshake"
	"github.com/ChristopherDavenport/workspace-mcp/tools"
)

// held is the value of WSMCP_HELD, a secret whose name does not look like one.
const held = "held-value-0123456789"

// declaredJSON is a declaration of servers as --servers reads one.
func declaredJSON(t *testing.T, servers ...map[string]any) string {
	t.Helper()
	body, err := json.Marshal(map[string]any{"servers": servers})
	if err != nil {
		t.Fatal(err)
	}
	return writeServers(t, string(body))
}

// bashOutput is what command writes when bash runs it in the offering.
func bashOutput(ctx context.Context, t *testing.T, r *connect.Remote, command string) string {
	t.Helper()
	args, err := json.Marshal(map[string]string{"command": command})
	if err != nil {
		t.Fatal(err)
	}
	res, err := r.Call(ctx, connect.Call{Tool: "bash", Call: agenttool.Call{ID: "b", Args: args}})
	if err != nil {
		t.Fatal(err)
	}
	return res.Output.String()
}

// TestASecretIsGivenToItsServerAlone: the server that names a variable of
// serve's environment as a secret is given it, and what it writes is redacted of
// it; no command the tools run, no process a client starts and no other server
// has it, though its name does not look like a credential's.
func TestASecretIsGivenToItsServerAlone(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("WSMCP_HELD", held)
	env := map[string]string{asServerEnv: "1"}
	s := startServer(t, "--dir", t.TempDir(), "--processes", "--servers", declaredJSON(t,
		map[string]any{"name": "holder", "command": self, "env": env, "secrets": []string{"WSMCP_HELD"}},
		map[string]any{"name": "other", "command": self, "env": env},
	))

	want := []workspace.Server{{Name: "holder", Secrets: true}, {Name: "other"}}
	if list, err := s.r.Servers(s.ctx); err != nil || !slices.Equal(list, want) {
		t.Errorf("servers %+v, %v; want %+v", list, err, want)
	}
	declared := []handshake.DeclaredServer{
		{Name: "holder", Command: self, Env: env, Secrets: []string{"WSMCP_HELD"}},
		{Name: "other", Command: self, Env: env},
	}
	if got, want := s.r.ServersDigest(), handshake.ServersDigest(declared); got != want {
		t.Errorf("digest %q, want %q", got, want)
	}

	for name, want := range map[string]string{"holder": "held=[REDACTED WSMCP_HELD]", "other": "held="} {
		var log, wire lockedBuffer
		c := sdk.NewClient(&sdk.Implementation{Name: "test", Version: "1"}, nil)
		cs, err := c.Connect(s.ctx, &sdk.LoggingTransport{Transport: mcpworkspace.ServerTransport(s.r, name, &log), Writer: &wire}, nil)
		if err != nil {
			t.Fatalf("%s: %v (%s)", name, err, log.String())
		}
		got, err := callText(s.ctx, cs, "where", nil)
		if err != nil || !strings.HasSuffix(got, want) {
			t.Errorf("%s: %q, %v; want it to end %q", name, got, err, want)
		}
		if name == "holder" {
			waitFor(t, "the redacted standard error", func() bool { return strings.Contains(log.String(), "holding [REDACTED WSMCP_HELD]") })
		}
		_ = cs.Close()
		if all := log.String() + wire.String(); strings.Contains(all, held) {
			t.Errorf("%s: the value reached the client: %q", name, all)
		}
	}

	if out := bashOutput(s.ctx, t, s.r, "env"); !strings.Contains(out, "PATH=") || strings.Contains(out, held) || strings.Contains(out, "WSMCP_HELD") {
		t.Errorf("a command's environment: %q", out)
	}
	res, err := s.r.Exec(s.ctx, workspace.Command{Args: []string{"env"}})
	if err != nil {
		t.Fatal(err)
	}
	if out := string(res.Stdout); !strings.Contains(out, "PATH=") || strings.Contains(out, "WSMCP_HELD") {
		t.Errorf("a process's environment: %q", out)
	}
}

// TestTheBridgeTakesItsTokenAsASecret: serve --servers declares the bridge with
// --token-env and that variable as its secret. The bridge gets the token and
// reaches the far server; a command in the workspace has no such variable.
func TestTheBridgeTakesItsTokenAsASecret(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	f := startFar(t, nil)
	t.Setenv("WSMCP_FAR", farToken)
	for name, flags := range map[string][]string{
		"started by the client": {"--processes"},
		"served":                {"--processes", "--serve-servers"},
	} {
		t.Run(name, func(t *testing.T) {
			file := declaredJSON(t, map[string]any{
				"name": "far", "command": self, "args": []string{"--token-env", "WSMCP_FAR", f.url},
				"env": map[string]string{asServerEnv: "bridge"}, "secrets": []string{"WSMCP_FAR"},
			})
			s := startServer(t, append([]string{"--dir", t.TempDir(), "--servers", file}, flags...)...)
			if slices.Contains(flags, "--serve-servers") {
				res, err := s.r.Call(s.ctx, connect.Call{Tool: "far__echo", Call: agenttool.Call{ID: "e", Args: json.RawMessage(`{"text":"from far"}`)}})
				if err != nil || res.Output.String() != "echo: from far" {
					t.Errorf("echo: %q, %v", res.Output.String(), err)
				}
			} else {
				var log lockedBuffer
				c := sdk.NewClient(&sdk.Implementation{Name: "test", Version: "1"}, nil)
				cs, err := c.Connect(s.ctx, mcpworkspace.ServerTransport(s.r, "far", &log), nil)
				if err != nil {
					t.Fatalf("connecting to the bridge: %v (%s)", err, log.String())
				}
				defer cs.Close()
				if got, err := callText(s.ctx, cs, "echo", map[string]any{"text": "from far"}); err != nil || got != "echo: from far" {
					t.Errorf("echo: %q, %v (%s)", got, err, log.String())
				}
			}
			if out := bashOutput(s.ctx, t, s.r, "env"); !strings.Contains(out, "PATH=") || strings.Contains(out, farToken) || strings.Contains(out, "WSMCP_FAR") {
				t.Errorf("a command's environment: %q", out)
			}
		})
	}
}

// TestInProcessTakesASecretOutOfTheEnvironmentItIsGiven: a Go caller's Env that
// holds a server's secret does not give it to the tools' processes.
func TestInProcessTakesASecretOutOfTheEnvironmentItIsGiven(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("WSMCP_HELD", held)
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	given := append(tools.DefaultEnv(nil), "WSMCP_KEPT=kept")
	f, err := InProcess(ctx, ServeOptions{Dir: t.TempDir(), Processes: true, Env: given, Servers: []handshake.DeclaredServer{
		{Name: "holder", Command: self, Env: map[string]string{asServerEnv: "1"}, Secrets: []string{"WSMCP_HELD"}},
	}}, Options{}, connect.ConnectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if out := bashOutput(ctx, t, f.Remote, "env"); !strings.Contains(out, "WSMCP_KEPT=kept") || strings.Contains(out, "WSMCP_HELD") {
		t.Errorf("a command's environment: %q", out)
	}
	if !slices.Contains(given, "WSMCP_HELD="+held) {
		t.Error("the caller's environment was changed")
	}
}

// TestServeRefusesAServersSecrets: a secret that is named wrongly in the file
// is a usage error that names the server and the variable, and no value.
func TestServeRefusesAServersSecrets(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("WSMCP_HELD", held)
	t.Setenv("A-B", held)
	for _, tc := range []struct {
		name    string
		secrets []string
		env     map[string]string
		flags   []string
		stderr  string
	}{
		{name: "not a variable name", secrets: []string{"A-B"}, stderr: `secret "A-B" is not a variable name`},
		{name: "named twice", secrets: []string{"WSMCP_HELD", "WSMCP_HELD"}, stderr: "names the secret WSMCP_HELD twice"},
		{name: "in env too", secrets: []string{"WSMCP_HELD"}, env: map[string]string{"WSMCP_HELD": "x"}, stderr: "WSMCP_HELD is a secret and is in env too"},
		{name: "passed to every command", secrets: []string{"WSMCP_HELD"}, flags: []string{"--pass-env", "WSMCP_HELD"}, stderr: "--pass-env names it"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file := declaredJSON(t, map[string]any{"name": "db", "command": self, "env": tc.env, "secrets": tc.secrets})
			args := append([]string{"--dir", t.TempDir(), "--processes", "--servers", file}, tc.flags...)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			var stderr bytes.Buffer
			code := Serve(ctx, args, Stdio{In: strings.NewReader(""), Out: &bytes.Buffer{}, Err: &stderr}, Options{})
			if code != 2 {
				t.Errorf("exit %d, want 2 (stderr %q)", code, stderr.String())
			}
			for _, want := range []string{"--servers " + file, `server "db"`, tc.stderr} {
				if !strings.Contains(stderr.String(), want) {
					t.Errorf("stderr %q, want it to hold %q", stderr.String(), want)
				}
			}
			if strings.Contains(stderr.String(), held) {
				t.Errorf("stderr holds a value: %q", stderr.String())
			}
		})
	}

	// A Go caller is refused the same.
	_, err = InProcess(context.Background(), ServeOptions{Dir: t.TempDir(), Processes: true, Env: []string{}, Servers: []handshake.DeclaredServer{
		{Name: "db", Command: self, Secrets: []string{"A-B"}},
	}}, Options{}, connect.ConnectOptions{})
	if err == nil || !strings.Contains(err.Error(), `server "db": secret "A-B" is not a variable name`) {
		t.Errorf("InProcess: %v", err)
	}
}

// TestASecretThatCannotBeGivenStopsItsServerAlone: serve starts; the server
// whose secret is not set or cannot be redacted stays declared and does not
// start; serve says which variable, once, on standard error, since a refusal
// crosses the connection without its text; the other servers work.
func TestASecretThatCannotBeGivenStopsItsServerAlone(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("WSMCP_EMPTY", "")
	t.Setenv("WSMCP_SHORT", "s3cr3t")
	env := map[string]string{asServerEnv: "1"}
	for name, tc := range map[string]struct {
		secrets []string
		why     string
		flags   []string
	}{
		"not set":           {secrets: []string{"WSMCP_ABSENT"}, why: "secret WSMCP_ABSENT is not set"},
		"empty":             {secrets: []string{"WSMCP_HELD", "WSMCP_EMPTY"}, why: "secret WSMCP_EMPTY is not set"},
		"too short":         {secrets: []string{"WSMCP_SHORT"}, why: "secret WSMCP_SHORT "},
		"not set, served":   {secrets: []string{"WSMCP_ABSENT"}, why: "secret WSMCP_ABSENT is not set", flags: []string{"--serve-servers"}},
		"too short, served": {secrets: []string{"WSMCP_SHORT"}, why: "secret WSMCP_SHORT ", flags: []string{"--serve-servers"}},
	} {
		t.Run(name, func(t *testing.T) {
			if slices.Contains(tc.secrets, "WSMCP_HELD") {
				t.Setenv("WSMCP_HELD", held)
			}
			file := declaredJSON(t,
				map[string]any{"name": "db", "command": self, "env": env, "secrets": tc.secrets},
				map[string]any{"name": "other", "command": self, "env": env},
			)
			s := startServer(t, append([]string{"--dir", t.TempDir(), "--processes", "--servers", file}, tc.flags...)...)

			want := []workspace.Server{{Name: "db", Secrets: true}, {Name: "other"}}
			if list, err := s.r.Servers(s.ctx); err != nil || !slices.Equal(list, want) {
				t.Errorf("servers %+v, %v; want %+v", list, err, want)
			}
			p, err := s.r.StartServer(s.ctx, "db", io.Discard)
			if err == nil {
				_ = p.Close()
				t.Fatal("db started")
			}
			if !strings.Contains(err.Error(), "start server db: the workspace refused") {
				t.Errorf("start: %v", err)
			}
			if tc.flags != nil {
				made, err := s.r.Place(s.ctx)
				if err != nil || made == nil || !strings.Contains(strings.Join(noteTexts(made), "\n"), "MCP server db: it did not start, so its tools are not here") {
					t.Errorf("the statement: %+v, %v", made, err)
				}
				res, err := s.r.Call(s.ctx, connect.Call{Tool: "other__where", Call: agenttool.Call{ID: "w", Args: json.RawMessage(`{}`)}})
				if err != nil || !strings.HasPrefix(res.Output.String(), "dir=") {
					t.Errorf("other: %q, %v", res.Output.String(), err)
				}
			} else {
				c := sdk.NewClient(&sdk.Implementation{Name: "test", Version: "1"}, nil)
				cs, cerr := c.Connect(s.ctx, mcpworkspace.ServerTransport(s.r, "other", nil), nil)
				if cerr != nil {
					t.Fatalf("other: %v", cerr)
				}
				if got, cerr := callText(s.ctx, cs, "where", nil); cerr != nil || !strings.HasPrefix(got, "dir=") {
					t.Errorf("other: %q, %v", got, cerr)
				}
				_ = cs.Close()
			}

			// The secrets the server does have are still no command's.
			if out := bashOutput(s.ctx, t, s.r, "env"); !strings.Contains(out, "PATH=") || strings.Contains(out, held) {
				t.Errorf("a command's environment: %q", out)
			}

			s.r.Close()
			s.hangUp()
			<-s.done
			said := s.stderr.String()
			if strings.Count(said, tc.why) != 1 || !strings.Contains(said, "db") {
				t.Errorf("stderr %q, want %q once", said, tc.why)
			}
			if strings.Contains(said+err.Error(), held) || strings.Contains(said+err.Error(), "s3cr3t") {
				t.Errorf("a value was said: %q, %v", said, err)
			}
		})
	}
}
