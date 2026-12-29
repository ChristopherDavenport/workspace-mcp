package servers_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	workspace "github.com/ChristopherDavenport/agentworkspace"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/command"
	"github.com/ChristopherDavenport/workspace-mcp/connect"
	"github.com/ChristopherDavenport/workspace-mcp/servers"
)

const secret = "the-offered-value-7e1a"

// serverEnv makes the test binary an MCP server with one tool, whoami, which
// answers with $S, writes it to standard error, and leaves when told to.
const serverEnv = "WORKSPACE_MCP_TEST_SERVER"

func TestMain(m *testing.M) {
	if os.Getenv(serverEnv) == "" {
		os.Exit(m.Run())
	}
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	mcp.AddTool(srv, &mcp.Tool{Name: "whoami"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, struct{}, error) {
		os.Stderr.WriteString("asked\x1b by " + os.Getenv("S"))
		dir, _ := os.Getwd()
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: dir + " [" + os.Getenv("S") + "]"}}}, struct{}{}, nil
	})
	if err := srv.Run(context.Background(), &mcp.StdioTransport{}); err != nil && !errors.Is(err, io.EOF) {
		os.Exit(1)
	}
	os.Exit(0)
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func local(t *testing.T) *workspace.Local {
	t.Helper()
	l, err := workspace.NewLocal(t.TempDir(), []string{"PATH=" + os.Getenv("PATH"), serverEnv + "=1"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	return l
}

// elsewhere is the workspace of a connection to a server of the workspace.
func elsewhere(t *testing.T) *connect.Workspace {
	t.Helper()
	r, err := command.InProcess(t.Context(), command.ServeOptions{
		Dir: t.TempDir(), Processes: true, Env: []string{"PATH=" + os.Getenv("PATH"), serverEnv + "=1"},
	}, command.Options{}, connect.ConnectOptions{Name: "t", Version: "1"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	return r.Workspace()
}

func lookup(env map[string]string) func(string) (string, bool) {
	return func(name string) (string, bool) {
		v, ok := env[name]
		return v, ok
	}
}

// ask connects over tr, calls whoami, closes, and gives what it answered.
func ask(t *testing.T, tr mcp.Transport) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	s, err := mcp.NewClient(&mcp.Implementation{Name: "t", Version: "1"}, nil).Connect(ctx, tr, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	res, err := s.CallTool(ctx, &mcp.CallToolParams{Name: "whoami"})
	if err != nil {
		t.Fatal(err)
	}
	return res.Content[0].(*mcp.TextContent).Text
}

// One call starts a server here and elsewhere, at the workspace's root, anew
// at each connect, its standard error cleaned and, by the connection's close,
// all there.
func TestTransportStartsAServerWhereverTheWorkspaceIs(t *testing.T) {
	for name, ws := range map[string]workspace.Starter{"here": local(t), "elsewhere": elsewhere(t)} {
		t.Run(name, func(t *testing.T) {
			var stderr lockedBuffer
			tr, err := servers.Transport(ws, servers.Server{Args: []string{os.Args[0]}}, &stderr)
			if err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if got, want := ask(t, tr), ws.Root()+" []"; got != want {
					t.Errorf("answered %q, want %q", got, want)
				}
			}
			if got, want := stderr.String(), "asked by asked by "; got != want {
				t.Errorf("standard error %q, want %q", got, want)
			}
		})
	}
}

func TestTransportGivesASecretAndRedactsIt(t *testing.T) {
	var stderr lockedBuffer
	ws := local(t)
	tr, err := servers.Transport(ws, servers.Server{Args: []string{os.Args[0]}, Secrets: []string{"S"}, Lookup: lookup(map[string]string{"S": secret})}, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := ask(t, tr), ws.Root()+" [[REDACTED S]]"; got != want {
		t.Errorf("answered %q, want %q", got, want)
	}
	if got, want := stderr.String(), "asked by [REDACTED S]"; got != want {
		t.Errorf("standard error %q, want %q", got, want)
	}
}

// A program that is not there is the connect's error, not Transport's: the
// caller goes on without that server.
func TestAServerThatCannotStartFailsItsConnect(t *testing.T) {
	for name, ws := range map[string]workspace.Starter{"here": local(t), "elsewhere": elsewhere(t)} {
		tr, err := servers.Transport(ws, servers.Server{Args: []string{"no-such-server"}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tr.Connect(t.Context()); err == nil || !strings.Contains(err.Error(), "no-such-server") {
			t.Errorf("%s: %v, want an error naming the program", name, err)
		}
	}
}

// wrapped is a wrapper of a workspace here; opaque one that does not say so.
type (
	wrapped struct{ *workspace.Local }
	opaque  struct{ *workspace.Local }
)

func (w wrapped) Unwrap() workspace.Workspace { return w.Local }

func TestASecretDoesNotLeaveThisMachine(t *testing.T) {
	s := servers.Server{Name: "p", Args: []string{"x"}, Secrets: []string{"S"}, Lookup: func(string) (string, bool) {
		return secret, true
	}}
	for name, tc := range map[string]struct {
		ws    workspace.Starter
		taken bool
	}{
		"here":              {local(t), true},
		"a wrapper":         {wrapped{local(t)}, true},
		"an opaque wrapper": {opaque{local(t)}, false},
		"elsewhere":         {elsewhere(t), false},
	} {
		_, terr := servers.Transport(tc.ws, s, nil)
		_, oerr := servers.Offer(tc.ws, []servers.Server{s})
		for _, err := range []error{terr, oerr} {
			switch {
			case tc.taken && err != nil:
				t.Errorf("%s: %v", name, err)
			case !tc.taken && (err == nil || !strings.Contains(err.Error(), "does not leave this machine")):
				t.Errorf("%s: %v, want the secret refused", name, err)
			}
		}
	}
}

// start starts the server called name and gives what it wrote, once it has
// ended.
func start(t *testing.T, o *servers.Offering, name string) (stdout, stderr string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	var errBuf lockedBuffer
	p, err := o.StartServer(ctx, name, &errBuf)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	p.Stdin().Close()
	out, err := io.ReadAll(p.Stdout())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Wait(); err != nil {
		t.Fatal(err)
	}
	return string(out), errBuf.String()
}

// A server's secrets are redacted from both its outputs, its standard error's
// after it is cleaned, so a control character inside a value does not carry it
// through. No other server is given them.
func TestOfferRedactsWhatAServerWrites(t *testing.T) {
	o, err := servers.Offer(local(t), []servers.Server{
		{Name: "held", Args: []string{"sh", "-c", `printf "out %s\n" "$S"; printf "err %s\n" "$S" >&2; printf "split the-o\a\033ffered-value-7e1a\n" >&2; printf "tail %s" "$S" >&2`}, Secrets: []string{"S"}, Lookup: lookup(map[string]string{"S": secret})},
		{Name: "plain", Args: []string{"sh", "-c", `printf "plain [%s]\n" "$S"; printf "plain\033 err\n" >&2`}},
	})
	if err != nil {
		t.Fatal(err)
	}
	out, errOut := start(t, o, "held")
	if out != "out [REDACTED S]\n" {
		t.Errorf("standard output %q", out)
	}
	if want := "err [REDACTED S]\nsplit [REDACTED S]\ntail [REDACTED S]"; errOut != want {
		t.Errorf("standard error %q, want %q", errOut, want)
	}
	if out, errOut = start(t, o, "plain"); out != "plain []\n" || errOut != "plain err\n" {
		t.Errorf("a server without secrets: %q %q", out, errOut)
	}
	list, err := o.Servers(t.Context())
	if err != nil || len(list) != 2 || !list[0].Secrets || list[1].Secrets {
		t.Errorf("servers %+v, %v", list, err)
	}
}

// A value of several lines, such as a key file, is redacted whatever part of it a
// line of output holds, on both outputs, but for a PEM block's BEGIN and END lines
// by themselves.
func TestAValueOfSeveralLinesIsRedacted(t *testing.T) {
	const key = "-----BEGIN KEY-----\nMIIEvQIBADANBgkqhkiG\n9w0BAQEFAASCBKcwggSj\n-----END KEY-----\n"
	o, err := servers.Offer(local(t), []servers.Server{{
		Name: "held", Args: []string{"sh", "-c", `printf "%s" "$S"; printf "%s" "$S" >&2; echo "$S" | sed -n 2p >&2`},
		Secrets: []string{"S"}, Lookup: lookup(map[string]string{"S": key}),
	}})
	if err != nil {
		t.Fatal(err)
	}
	out, errOut := start(t, o, "held")
	if want := "-----BEGIN KEY-----\n[REDACTED S]\n[REDACTED S]\n-----END KEY-----\n"; out != want {
		t.Errorf("standard output %q, want %q", out, want)
	}
	if want := "[REDACTED S][REDACTED S]\n"; errOut != want {
		t.Errorf("standard error %q, want %q", errOut, want)
	}
}

// stalled is a standard error nobody reads.
type stalled struct {
	once         sync.Once
	entered, let chan struct{}
}

func (s *stalled) Write(p []byte) (int, error) {
	s.once.Do(func() { close(s.entered) })
	<-s.let
	return len(p), nil
}

// A server's end does not wait for whoever reads its standard error.
func TestAServerEndsThoughItsStandardErrorStalls(t *testing.T) {
	o, err := servers.Offer(local(t), []servers.Server{
		{Name: "held", Args: []string{"sh", "-c", `printf "hello\n" >&2; sleep 1; printf "more\n" >&2; cat`}, Secrets: []string{"S"}, Lookup: lookup(map[string]string{"S": secret})},
		{Name: "plain", Args: []string{"sh", "-c", `printf "hello\n" >&2; sleep 1; printf "more\n" >&2; cat`}},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"held", "plain"} {
		t.Run(name, func(t *testing.T) {
			sink := &stalled{entered: make(chan struct{}), let: make(chan struct{})}
			defer close(sink.let)
			p, err := o.StartServer(t.Context(), name, sink)
			if err != nil {
				t.Fatal(err)
			}
			<-sink.entered
			time.Sleep(1200 * time.Millisecond) // the second write is under way
			ended := make(chan struct{})
			go func() { defer close(ended); p.Close(); p.Wait() }()
			select {
			case <-ended:
			case <-time.After(15 * time.Second):
				t.Fatal("Close or Wait has not returned")
			}
		})
	}
}

// An error of a start says nothing of the environment the server was given.
func TestAFailedStartSaysNoValue(t *testing.T) {
	for name, s := range map[string]struct{ program, value string }{
		"no such program":        {"no-such-server", secret},
		"a value with a NUL":     {"sh", secret + "\x00"},
		"a value past the limit": {"sh", strings.Repeat(secret, 1<<17)},
	} {
		tr, err := servers.Transport(local(t), servers.Server{Args: []string{s.program}, Secrets: []string{"S"}, Lookup: lookup(map[string]string{"S": s.value})}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tr.Connect(t.Context()); err == nil || strings.Contains(err.Error(), secret) {
			t.Errorf("%s: the start gave %.200v, want an error without the value", name, err)
		}
	}
}

func TestOfferRefuses(t *testing.T) {
	for _, tc := range []struct {
		name   string
		server servers.Server
		env    map[string]string
		want   string
	}{
		{"unset", servers.Server{Name: "p", Args: []string{"x"}, Secrets: []string{"S"}}, nil, "server p: secret S is not set"},
		{"empty", servers.Server{Name: "p", Args: []string{"x"}, Secrets: []string{"S"}}, map[string]string{"S": ""}, "secret S is not set"},
		{"short", servers.Server{Name: "p", Args: []string{"x"}, Secrets: []string{"S"}}, map[string]string{"S": "1234567"}, "secret S is shorter than 8 bytes"},
		{"only short lines", servers.Server{Name: "p", Args: []string{"x"}, Secrets: []string{"S"}}, map[string]string{"S": "1234567\nabc\n1234567"}, "secret S is shorter than 8 bytes, or has no line"},
		{"short but for its spaces", servers.Server{Name: "p", Args: []string{"x"}, Secrets: []string{"S"}}, map[string]string{"S": "  1234567  "}, "secret S is shorter than 8 bytes"},
		{"no command", servers.Server{Name: "p"}, nil, "no command"},
		{"a bad name", servers.Server{Name: "P_1", Args: []string{"x"}}, nil, "server name"},
	} {
		tc.server.Lookup = lookup(tc.env)
		_, err := servers.Offer(local(t), []servers.Server{tc.server})
		if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "1234567") {
			t.Errorf("%s: %v, want %q and no value", tc.name, err, tc.want)
		}
	}
	if _, err := servers.Transport(local(t), servers.Server{}, nil); err == nil || errors.Is(err, servers.ErrSecret) {
		t.Errorf("Transport of no command: %v", err)
	}
	if _, err := servers.Transport(local(t), servers.Server{Args: []string{"x"}, Secrets: []string{"S"}, Lookup: lookup(nil)}, nil); !errors.Is(err, servers.ErrSecret) {
		t.Errorf("Transport of a secret that is not set: %v, want ErrSecret", err)
	}
}
