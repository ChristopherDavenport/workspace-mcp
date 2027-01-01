package command

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	workspace "github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/mcpworkspace"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/handshake"
)

// asServerEnv, set in a declared server's variables, makes the test binary an
// MCP server over its standard input and output rather than run its tests.
const asServerEnv = "WORKSPACE_MCP_TEST_SERVER"

func TestMain(m *testing.M) {
	switch os.Getenv(asServerEnv) {
	case "":
	case "bridge":
		os.Exit(Bridge(context.Background(), os.Args[1:], Stdio{In: os.Stdin, Out: os.Stdout, Err: os.Stderr}, Options{}))
	case "proxied":
		os.Exit(proxiedServer())
	case "many":
		os.Exit(manyTools())
	case "silent":
		_, _ = io.Copy(io.Discard, os.Stdin) // it never answers
		os.Exit(0)
	default:
		os.Exit(testServer())
	}
	os.Exit(m.Run())
}

// testServer is an MCP server with one tool, where, which answers where it
// runs: its directory, its arguments and its MODE, WSMCP_PASSED_TOKEN and
// WSMCP_HELD variables. One that holds WSMCP_HELD writes it to standard error
// too.
func testServer() int {
	if v := os.Getenv("WSMCP_HELD"); v != "" {
		fmt.Fprintln(os.Stderr, "holding", v)
	}
	srv := sdk.NewServer(&sdk.Implementation{Name: "where", Version: "1"}, nil)
	sdk.AddTool(srv, &sdk.Tool{Name: "where", Description: "Where the server runs."},
		func(context.Context, *sdk.CallToolRequest, struct{}) (*sdk.CallToolResult, any, error) {
			wd, err := os.Getwd()
			if err != nil {
				return nil, nil, err
			}
			text := fmt.Sprintf("dir=%s args=%q mode=%s passed=%s held=%s", wd, os.Args[1:], os.Getenv("MODE"), os.Getenv("WSMCP_PASSED_TOKEN"), os.Getenv("WSMCP_HELD"))
			return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: text}}}, nil, nil
		})
	if err := srv.Run(context.Background(), &sdk.StdioTransport{}); err != nil {
		return 1
	}
	return 0
}

// writeServers writes a declaration to a file of its own, outside any served
// directory, and returns its path.
func writeServers(t *testing.T, body string) string {
	t.Helper()
	return writeFile(t, t.TempDir(), "servers.json", body)
}

// TestADeclaredServerIsStartedThroughTheConnection: a client lists the
// declared server, starts it over the served connection and calls its tool,
// which runs in the served directory with the declared arguments, the
// workspace's environment and the declared variables over it. The client is
// told the declaration's digest.
func TestADeclaredServerIsStartedThroughTheConnection(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("WSMCP_PASSED_TOKEN", "seen")
	declared := handshake.DeclaredServer{Name: "db", Description: "A database.", Command: self, Args: []string{"--ro"}, Env: map[string]string{asServerEnv: "1", "MODE": "ro"}}
	body, err := json.Marshal(map[string]any{"servers": []map[string]any{{
		"name": declared.Name, "description": declared.Description, "command": declared.Command, "args": declared.Args, "env": declared.Env,
	}}})
	if err != nil {
		t.Fatal(err)
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s := startServer(t, "--dir", dir, "--processes", "--pass-env", "WSMCP_PASSED_TOKEN", "--servers", writeServers(t, string(body)))

	list, err := s.r.Servers(s.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if want := []workspace.Server{{Name: "db", Description: "A database."}}; !slices.Equal(list, want) {
		t.Errorf("servers %+v, want %+v", list, want)
	}
	if got, want := s.r.ServersDigest(), handshake.ServersDigest([]handshake.DeclaredServer{declared}); got != want {
		t.Errorf("digest %q, want %q", got, want)
	}

	c := sdk.NewClient(&sdk.Implementation{Name: "test", Version: "1"}, nil)
	cs, err := c.Connect(s.ctx, mcpworkspace.ServerTransport(s.r, "db", nil), nil)
	if err != nil {
		t.Fatalf("connecting to the declared server: %v", err)
	}
	defer cs.Close()
	res, err := cs.CallTool(s.ctx, &sdk.CallToolParams{Name: "where"})
	if err != nil {
		t.Fatal(err)
	}
	text := ""
	if len(res.Content) == 1 {
		if tc, ok := res.Content[0].(*sdk.TextContent); ok {
			text = tc.Text
		}
	}
	if want := fmt.Sprintf("dir=%s args=%q mode=ro passed=seen held=", dir, []string{"--ro"}); text != want {
		t.Errorf("the tool answered %q, want %q", text, want)
	}
}

// TestAServerWithNoDeclarationGivesNoDigest: without --servers the offering
// names no servers and no digest.
func TestAServerWithNoDeclarationGivesNoDigest(t *testing.T) {
	s := startServer(t, "--dir", t.TempDir(), "--processes")
	if d := s.r.ServersDigest(); d != "" {
		t.Errorf("digest %q, want none", d)
	}
	list, err := s.r.Servers(s.ctx)
	if err != nil || len(list) != 0 {
		t.Errorf("servers %+v, %v; want none", list, err)
	}
}

// TestDeclaredServersKeepTheWorkspace: the workspace with declared servers is
// still everything the local one is to the tools and the server, and the
// observed statement still has the project's declared ecosystems.
func TestDeclaredServersKeepTheWorkspace(t *testing.T) {
	local, err := workspace.NewLocal(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer local.Close()
	w, err := declare(local, []handshake.DeclaredServer{{Name: "a", Command: "a"}}, []string{"/usr/bin/a"}, [][]string{nil}, []error{nil})
	if err != nil {
		t.Fatal(err)
	}
	var ws workspace.Workspace = w
	for name, ok := range map[string]bool{
		"Starter":        is[workspace.Starter](ws),
		"ServerProvider": is[workspace.ServerProvider](ws),
		"ReadRooted":     is[workspace.ReadRooted](ws),
		"Real":           is[interface{ Real() string }](ws),
		"FollowLinks":    is[interface{ FollowLinks() []string }](ws),
		"Connector":      is[workspace.Connector](ws),
	} {
		if !ok {
			t.Errorf("the workspace with servers is not a %s", name)
		}
	}
	if w.Real() != local.Real() || w.Descriptor() != local.Descriptor() {
		t.Errorf("real %q and descriptor %+v, want the local's", w.Real(), w.Descriptor())
	}

	dir := t.TempDir()
	writeFile(t, dir, "go.mod", "module example.com/x\n\ngo 1.26\n")
	s := startServer(t, "--dir", dir, "--processes", "--observe", "--servers", writeServers(t, `{"servers":[]}`))
	p, err := s.r.Place(s.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if p == nil || len(p.Ecosystems) == 0 {
		t.Errorf("place %+v, want the go.mod's declared ecosystem", p)
	}
}

// is reports whether v is a T.
func is[T any](v any) bool {
	_, ok := v.(T)
	return ok
}

// TestServeRefusesAServersDeclaration: each is a usage error with its reason.
func TestServeRefusesAServersDeclaration(t *testing.T) {
	const good = `{"servers":[{"name":"db","command":"db-mcp"}]}`
	dir := t.TempDir()
	inside := writeFile(t, dir, "servers.json", good)
	outside := writeServers(t, good)
	linked := t.TempDir()
	link := func(name, target string) string {
		path := filepath.Join(linked, name)
		if err := os.Symlink(target, path); err != nil {
			t.Fatal(err)
		}
		return path
	}
	intoDir := link("into.json", inside)
	aLink := link("link.json", outside)
	innerLink := filepath.Join(dir, "inner.json")
	if err := os.Symlink(outside, innerLink); err != nil {
		t.Fatal(err)
	}
	fifo := filepath.Join(t.TempDir(), "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	writable := func(mode os.FileMode) string {
		path := writeServers(t, good)
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
		return path
	}
	type refusal struct {
		name   string
		args   []string
		stderr string
	}
	cases := []refusal{
		{"without --processes", []string{"--servers", outside}, "--servers needs --processes"},
		{"--serve-servers without --servers", []string{"--serve-servers"}, "(--serve-servers) needs Servers (--servers)"},
		{"inside the served directory", []string{"--processes", "--servers", inside}, "outside the served directory"},
		{"a link into it", []string{"--processes", "--servers", intoDir}, "outside the served directory"},
		{"a link inside it", []string{"--processes", "--servers", innerLink}, "outside the served directory"},
		{"a link", []string{"--processes", "--servers", aLink}, "it is a link"},
		{"a directory", []string{"--processes", "--servers", t.TempDir()}, "it is not a regular file"},
		{"a FIFO", []string{"--processes", "--servers", fifo}, "it is not a regular file"},
		{"writable by its group", []string{"--processes", "--servers", writable(0o620)}, "writable by group or others"},
		{"writable by others", []string{"--processes", "--servers", writable(0o602)}, "writable by group or others"},
		{"a missing file", []string{"--processes", "--servers", filepath.Join(linked, "missing")}, "no such file"},
	}
	for name, body := range map[string][2]string{
		"not JSON":                  {`{`, "not a servers declaration"},
		"not an object":             {`null`, "want an object"},
		"an unknown field":          {`{"servers":[],"x":1}`, `unknown field "x"`},
		"an unknown server field":   {`{"servers":[{"name":"a","command":"a","cwd":"/"}]}`, `unknown field "cwd"`},
		"data after the object":     {good + ` {}`, "data after the object"},
		"a name with an underscore": {`{"servers":[{"name":"a_b","command":"a"}]}`, `server name "a_b"`},
		"no name":                   {`{"servers":[{"command":"a"}]}`, `server name ""`},
		"a name declared twice":     {`{"servers":[{"name":"a","command":"a"},{"name":"a","command":"b"}]}`, `"a" is declared twice`},
		"no command":                {`{"servers":[{"name":"a","command":""}]}`, `"a" has no command`},
		"secrets that are no list":  {`{"servers":[{"name":"a","command":"a","secrets":{"T":"v"}}]}`, "not a servers declaration"},
		"a variable with an =":      {`{"servers":[{"name":"a","command":"a","env":{"A=B":"c"}}]}`, `env "A=B" is not a variable name`},
	} {
		cases = append(cases, refusal{name, []string{"--processes", "--servers", writeServers(t, body[0])}, body[1]})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var stderr bytes.Buffer
			args := append([]string{"--dir", dir}, tc.args...)
			code := Serve(context.Background(), args, Stdio{In: strings.NewReader(""), Out: &bytes.Buffer{}, Err: &stderr}, Options{})
			if code != 2 {
				t.Errorf("exit %d, want 2 (stderr %q)", code, stderr.String())
			}
			if !strings.Contains(stderr.String(), tc.stderr) {
				t.Errorf("stderr %q, want it to hold %q", stderr.String(), tc.stderr)
			}
		})
	}
}

// writeProgram writes a shell script that does nothing to name in dir, which
// this user may run, and returns its path.
func writeProgram(t *testing.T, dir, name string) string {
	t.Helper()
	path := writeFile(t, dir, name, "#!/bin/sh\n")
	if err := os.Chmod(path, 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestServeRefusesAServersCommand: a command that is a relative path, is not
// found or could be rewritten by the served directory's tools is a usage error
// naming the server.
func TestServeRefusesAServersCommand(t *testing.T) {
	dir, outside := t.TempDir(), t.TempDir()
	symlink := func(target, path string) string {
		if err := os.Symlink(target, path); err != nil {
			t.Fatal(err)
		}
		return path
	}
	inside := writeProgram(t, dir, "srv")
	elsewhere := writeProgram(t, outside, "elsewhere")
	intoDir := symlink(inside, filepath.Join(outside, "into"))
	outOfDir := symlink(elsewhere, filepath.Join(dir, "out"))
	// The served directory by another name.
	alias := symlink(dir, filepath.Join(outside, "alias"))
	plain := writeFile(t, outside, "plain", "#!/bin/sh\n")
	// What a server that declares no PATH of its own is looked up on.
	t.Setenv("PATH", dir)

	path := func(v string) map[string]string { return map[string]string{"PATH": v} }
	for _, tc := range []struct {
		name    string
		command string
		env     map[string]string
		stderr  string
	}{
		{"a relative path", "bin/srv", nil, `command "bin/srv" is a relative path`},
		{"a path from the directory", "./srv", nil, `command "./srv" is a relative path`},
		{"in the served directory", inside, nil, "command " + inside + " is inside the served directory"},
		{"a link into it", intoDir, nil, "inside the served directory"},
		{"a link inside it", outOfDir, nil, "inside the served directory"},
		{"a link inside it, by another name", filepath.Join(alias, "out"), nil, "inside the served directory"},
		{"a name found in it", "srv", path(dir), "command " + inside + " is inside the served directory"},
		{"a name found in it, on the served PATH", "srv", nil, "command " + inside + " is inside the served directory"},
		{"a name not found", "absent", path(outside), `command "absent" is not found`},
		{"a name with a relative PATH", "srv", path("."), `command "srv" is not found`},
		{"a name with an empty PATH", "srv", path(""), `command "srv" is not found`},
		{"a missing file", filepath.Join(outside, "absent"), nil, "is not an executable file"},
		{"a file that may not run", plain, nil, "is not an executable file"},
		{"a directory", outside, nil, "is not an executable file"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body, err := json.Marshal(map[string]any{"servers": []map[string]any{{"name": "db", "command": tc.command, "env": tc.env}}})
			if err != nil {
				t.Fatal(err)
			}
			var stderr bytes.Buffer
			args := []string{"--dir", dir, "--processes", "--servers", writeServers(t, string(body))}
			code := Serve(context.Background(), args, Stdio{In: strings.NewReader(""), Out: &bytes.Buffer{}, Err: &stderr}, Options{})
			if code != 2 {
				t.Errorf("exit %d, want 2 (stderr %q)", code, stderr.String())
			}
			for _, want := range []string{`server "db": `, tc.stderr} {
				if !strings.Contains(stderr.String(), want) {
					t.Errorf("stderr %q, want it to hold %q", stderr.String(), want)
				}
			}
		})
	}
}

// TestADeclaredCommandIsResolvedOnce: a bare name is the program found when
// serve starts, so one of that name written later into an earlier PATH entry is
// not the one run.
func TestADeclaredCommandIsResolvedOnce(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	earlier, later := t.TempDir(), t.TempDir()
	if err := os.Symlink(self, filepath.Join(later, "where-mcp")); err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(map[string]any{"servers": []map[string]any{{
		"name": "db", "command": "where-mcp",
		"env": map[string]string{"PATH": earlier + string(os.PathListSeparator) + later, asServerEnv: "1"},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	s := startServer(t, "--dir", t.TempDir(), "--processes", "--servers", writeServers(t, string(body)))
	// The client is connected, so serve has read the declaration.
	writeProgram(t, earlier, "where-mcp") // it exits without speaking MCP

	c := sdk.NewClient(&sdk.Implementation{Name: "test", Version: "1"}, nil)
	cs, err := c.Connect(s.ctx, mcpworkspace.ServerTransport(s.r, "db", nil), nil)
	if err != nil {
		t.Fatalf("connecting to the declared server: %v", err)
	}
	defer cs.Close()
	if _, err := cs.CallTool(s.ctx, &sdk.CallToolParams{Name: "where"}); err != nil {
		t.Fatal(err)
	}
}

// otherOwner is a file's information with another user as its owner.
type otherOwner struct{ fs.FileInfo }

func (o otherOwner) Sys() any {
	return &syscall.Stat_t{Uid: uint32(os.Geteuid()) + 1}
}

// TestADeclarationAnotherUserOwnsIsRefused: a file cannot be given to another
// user without privilege, so the check is made of its information.
func TestADeclarationAnotherUserOwnsIsRefused(t *testing.T) {
	info, err := os.Stat(writeServers(t, `{}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := checkOwn(info); err != nil {
		t.Fatalf("this user's file is refused: %v", err)
	}
	if err := checkOwn(otherOwner{info}); err == nil || !strings.Contains(err.Error(), "not by this user") {
		t.Errorf("another user's file: %v", err)
	}
}

// TestAFileWithASecondHardLinkIsRefused: its other name may lie where the tools write.
func TestAFileWithASecondHardLinkIsRefused(t *testing.T) {
	for name, body := range map[string]string{
		"servers":     `{"image": "i", "servers": [{"name": "a", "image": "x", "command": ["c"]}]}`,
		"fetch_allow": `{"image": "i", "fetch_allow": {"go": ["a.example.com"]}}`,
	} {
		path := writeFile(t, t.TempDir(), "box.json", body)
		if _, err := loadBoxConfig(path); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if err := os.Link(path, filepath.Join(t.TempDir(), "other")); err != nil {
			t.Skipf("no hard links here: %v", err)
		}
		if _, err := loadBoxConfig(path); err == nil || !strings.Contains(err.Error(), "it has 2 hard links") || !strings.Contains(err.Error(), "cp f f.new && mv f.new f") {
			t.Errorf("%s: error %v, want a refusal that names the hard links", name, err)
		}
	}
}
