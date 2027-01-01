package command

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/ChristopherDavenport/agenttool"
	workspace "github.com/ChristopherDavenport/agentworkspace"

	"github.com/ChristopherDavenport/workspace-mcp/connect"
)

// digest is an image's digest as --ref takes one for a container.
const digest = "sha256:0000000000000000000000000000000000000000000000000000000000000000"

// TestServeDescribesItsWorkspace: the descriptor and project a client is told
// are those the flags say. A local workspace keeps the machine's host name
// where --host names none, a remote with no --ref takes it as its ref, and a
// container has only what the flags say.
func TestServeDescribesItsWorkspace(t *testing.T) {
	hostname, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		args    []string
		want    workspace.Descriptor // Root is the served directory
		project string
	}{
		{"no flags", nil, workspace.Descriptor{Kind: workspace.KindLocal, Host: hostname}, ""},
		{"a local alias", []string{"--host", "box1"}, workspace.Descriptor{Kind: workspace.KindLocal, Host: "box1"}, ""},
		{"a remote with no ref", []string{"--kind", "remote"}, workspace.Descriptor{Kind: workspace.KindRemote, Ref: hostname}, ""},
		{"a remote", []string{"--kind", "remote", "--ref", "r1", "--host", "h1", "--instance", "i1", "--project", "p1"}, workspace.Descriptor{Kind: workspace.KindRemote, Ref: "r1", Host: "h1", Instance: "i1"}, "p1"},
		{"a container", []string{"--kind", "container", "--ref", digest, "--instance", "c0ffee"}, workspace.Descriptor{Kind: workspace.KindContainer, Ref: digest, Instance: "c0ffee"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			s := startServer(t, append([]string{"--dir", dir}, tc.args...)...)
			want := tc.want
			want.Root = dir
			if d := s.r.Descriptor(); d != want {
				t.Errorf("descriptor %+v, want %+v", d, want)
			}
			if p := s.r.Project(); p != tc.project {
				t.Errorf("project %q, want %q", p, tc.project)
			}
		})
	}
}

// TestServeRefusesBadWorkspaceFlags: each is a usage error naming its flag.
func TestServeRefusesBadWorkspaceFlags(t *testing.T) {
	made := `{"network":{"source":"made","mode":"none"}}`
	for _, tc := range []struct {
		name   string
		args   []string
		stderr string
	}{
		{"an unknown kind", []string{"--kind", "vm"}, `--kind "vm": want one of local, container, remote`},
		{"a container with no ref", []string{"--kind", "container"}, "--kind container needs --ref"},
		{"a container with a tag as ref", []string{"--kind", "container", "--ref", "img:latest"}, `not "img:latest"`},
		{"a container with a short digest", []string{"--kind", "container", "--ref", "sha256:00"}, "--kind container needs --ref"},
		{"a local workspace with a ref", []string{"--ref", "r1"}, `--ref "r1": a local workspace has no ref`},
		{"a local kind with a ref", []string{"--kind", "local", "--ref", digest}, "a local workspace has no ref"},
		{"a ref with a newline", []string{"--kind", "remote", "--ref", "a\nb"}, `--ref "a\nb": want no control character`},
		{"an instance with a control character", []string{"--instance", "a\x1bb"}, `--instance "a\x1bb": want no control character`},
		{"a project with a control character", []string{"--project", "a\x00b"}, `--project "a\x00b": want no control character`},
		{"a host with a user", []string{"--host", "me@box"}, `--host "me@box"`},
		{"a host with a space", []string{"--host", "a b"}, `--host "a b"`},
		{"a host with a newline", []string{"--host", "a\nb"}, `--host "a\nb"`},
		{"a host with a control character", []string{"--host", "a\x1bb"}, "--host"},
		{"pass-env with a value", []string{"--pass-env", "A_TOKEN=x"}, "not a variable name"},
		{"pass-env with a list", []string{"--pass-env", "A,B"}, "not a variable name"},
		{"pass-env with a space", []string{"--pass-env", "A B"}, "not a variable name"},
		{"pass-env with a tab", []string{"--pass-env", "A\tB"}, "not a variable name"},
		{"an empty pass-env", []string{"--pass-env", ""}, "not a variable name"},
		{"pass-env with holds", []string{"--holds", "--pass-env", "A_TOKEN"}, "--pass-env does not go with --holds"},
		{"both place flags", []string{"--place", "/nowhere", "--place-json", made}, "give one"},
		{"a place-json that is not JSON", []string{"--place-json", "{"}, "--place-json: not a place statement"},
		{"a place-json that is not made", []string{"--place-json", `{"files":{"source":"declared"}}`}, `--place-json: files: source "declared"`},
		{"an invalid place-json", []string{"--place-json", `{"network":{"source":"observed","mode":"none"}}`}, "--place-json: "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stderr bytes.Buffer
			args := append([]string{"--dir", t.TempDir()}, tc.args...)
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

// TestServeReadsAnInlineMadePart: --place-json's made part is served in the
// statement.
func TestServeReadsAnInlineMadePart(t *testing.T) {
	s := startServer(t, "--dir", t.TempDir(), "--place-json", `{"network":{"source":"made","mode":"none"}}`)
	p, err := s.r.Place(s.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if p == nil || p.Network == nil || p.Network.Mode != workspace.NetworkNone {
		t.Errorf("place %+v, want a network of mode none", p)
	}
}

// TestServePassesTheNamedVariables: a command the tools run sees a variable
// that looks like a credential only when --pass-env names it, and each
// --pass-env adds one.
func TestServePassesTheNamedVariables(t *testing.T) {
	t.Setenv("WSMCP_ONE_TOKEN", "one")
	t.Setenv("WSMCP_TWO_TOKEN", "two")
	t.Setenv("WSMCP_THREE_TOKEN", "three")
	s := startServer(t, "--dir", t.TempDir(), "--pass-env", "WSMCP_ONE_TOKEN", "--pass-env=WSMCP_TWO_TOKEN")
	args, err := json.Marshal(map[string]string{"command": `echo "[$WSMCP_ONE_TOKEN][$WSMCP_TWO_TOKEN][$WSMCP_THREE_TOKEN]"`})
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.r.Call(s.ctx, connect.Call{Tool: "bash", Call: agenttool.Call{ID: "b", Args: args}})
	if err != nil {
		t.Fatal(err)
	}
	if out := res.Output.String(); !strings.Contains(out, "[one][two][]") {
		t.Errorf("output %q, want [one][two][]", out)
	}
}
