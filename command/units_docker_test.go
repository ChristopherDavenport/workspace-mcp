//go:build docker

package command

// A real-docker run of the box's units: workspace-mcp box with three units over
// a place made from a git repository. It runs the image named by
// AGENTWORKSPACE_CHECKOUT_IMAGE, which must have sh, git and busybox's nc and
// wget (an alpine image with git does), under the runtime
// AGENTWORKSPACE_CHECKOUT_RUNTIME (the default, runsc, when unset). The test is
// skipped when the image is unset.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agenttool"
	workspace "github.com/ChristopherDavenport/agentworkspace"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/workspace-mcp/connect"
)

// unitProgram is what each unit of the test runs: a program speaking on
// standard input and output, which runs each line it is sent and ends its
// answer with a line of its own.
const unitProgram = `while IFS= read -r line; do eval "$line" </dev/null 2>&1; echo __END__; done`

// shell is a unit's program as the test talks to it.
type shell struct {
	t    *testing.T
	name string
	p    workspace.Process
	out  *bufio.Reader
}

// run sends command to the unit and returns what it answered.
func (s *shell) run(command string) string {
	s.t.Helper()
	if _, err := io.WriteString(s.p.Stdin(), command+"\n"); err != nil {
		s.t.Fatalf("%s: %q: %v", s.name, command, err)
	}
	var answer strings.Builder
	for {
		line, err := s.out.ReadString('\n')
		if err != nil {
			s.t.Fatalf("%s: %q: %v, after %q", s.name, command, err, answer.String())
		}
		if line == "__END__\n" {
			return answer.String()
		}
		answer.WriteString(line)
	}
}

// TestDockerUnits: from inside a unit neither the place's files, another unit
// nor any address is reachable without an allow-list; a unit's secret is in it
// and filtered from what it writes; and nothing is left after the end.
func TestDockerUnits(t *testing.T) {
	image := os.Getenv("AGENTWORKSPACE_CHECKOUT_IMAGE")
	if image == "" {
		t.Skip("AGENTWORKSPACE_CHECKOUT_IMAGE is unset: name an image with sh, git, nc and wget to run it")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()

	output := func(name string, args ...string) string {
		t.Helper()
		out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("%s %s: %v\n%s", name, strings.Join(args, " "), err, out)
		}
		return strings.TrimSpace(string(out))
	}
	containers := func() []string { return strings.Fields(output("docker", "ps", "-aq", "--no-trunc")) }
	networks := func() []string { return strings.Fields(output("docker", "network", "ls", "--format", "{{.Name}}")) }
	// A unit that holds a secret names its image by content id.
	id := output("docker", "image", "inspect", "--format", "{{.Id}}", image)

	root := t.TempDir()
	bin := filepath.Join(root, "workspace-mcp")
	build := exec.CommandContext(ctx, "go", "build", "-o", bin, "./cmd/workspace-mcp")
	build.Dir = ".." // the module root
	build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build workspace-mcp: %v\n%s", err, out)
	}

	repo := filepath.Join(root, "repo")
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "of-the-location.txt"), []byte("the location\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git := []string{"-C", repo, "-c", "user.name=dax", "-c", "user.email=dax@example.com"}
	output("git", append(git, "init", "--quiet")...)
	output("git", append(git, "add", "of-the-location.txt")...)
	output("git", append(git, "commit", "--quiet", "-m", "init")...)

	rt := os.Getenv("AGENTWORKSPACE_CHECKOUT_RUNTIME")
	server := func(name, image string, hosts, secrets []string) map[string]any {
		s := map[string]any{"name": name, "image": image, "command": []string{"sh", "-c", unitProgram}}
		if rt != "" {
			s["runtime"] = rt
		}
		if hosts != nil {
			s["network"] = map[string]any{"allow": hosts}
		}
		if secrets != nil {
			s["secrets"] = secrets
		}
		return s
	}
	cfg := map[string]any{
		"image":     image,
		"state_dir": filepath.Join(root, "state"),
		"lock_dir":  filepath.Join(root, "lock"),
		"servers": []any{
			server("shut", image, nil, nil),
			server("open", id, []string{"example.com"}, []string{"WSMCP_UNIT_TOKEN"}),
			server("peer", id, []string{"example.org"}, []string{"WSMCP_UNIT_TOKEN"}),
		},
	}
	if rt != "" {
		cfg["runtime"] = rt
	}
	b, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(root, "box.json")
	if err := os.WriteFile(cfgPath, b, 0o644); err != nil {
		t.Fatal(err)
	}

	beforeContainers, beforeNetworks := containers(), networks()

	const token = "unit-token-4f9c1a7e"
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, bin, "box", "--config", cfgPath, "--dir", repo)
	cmd.Env = append(os.Environ(), "WSMCP_UNIT_TOKEN="+token)
	cmd.Stderr = &stderr
	// The box settles the place and ends the units after its input closes.
	r, err := connect.Connect(ctx, &sdk.CommandTransport{Command: cmd, TerminateDuration: time.Minute}, connect.ConnectOptions{Name: "test", Version: "1"})
	if err != nil {
		t.Fatalf("connect: %v\nstderr: %s", err, stderr.String())
	}
	closed := false
	defer func() {
		if !closed {
			r.Close()
		}
		if t.Failed() {
			t.Logf("the box's standard error:\n%s", stderr.String())
		}
	}()

	call := func(tool string, args any) {
		t.Helper()
		raw, err := json.Marshal(args)
		if err != nil {
			t.Fatal(err)
		}
		if res, err := r.Call(ctx, connect.Call{Tool: tool, Call: agenttool.Call{ID: tool, Args: raw}}); err != nil {
			t.Fatalf("%s: %v\n%s", tool, err, res.Output.String())
		}
	}

	list, err := r.Servers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, s := range list {
		names = append(names, fmt.Sprintf("%s:%t", s.Name, s.Secrets))
	}
	if want := []string{"open:true", "peer:true", "shut:false"}; !slices.Equal(names, want) {
		t.Errorf("servers %q, want %q", names, want)
	}

	call("make", map[string]any{})
	call("write", map[string]string{"path": "of-the-place.txt", "content": "in the place\n"})

	start := func(name string) *shell {
		t.Helper()
		p, err := r.StartServer(ctx, name, nil)
		if err != nil {
			t.Fatalf("start %s: %v", name, err)
		}
		return &shell{t: t, name: name, p: p, out: bufio.NewReader(p.Stdout())}
	}
	shut, open, peer := start("shut"), start("open"), start("peer")

	// Neither the location, the place's clone nor the place's files are in a
	// unit.
	for _, u := range []*shell{shut, open, peer} {
		found := u.run(fmt.Sprintf("ls %q %q 2>/dev/null; find / -xdev \\( -name of-the-location.txt -o -name of-the-place.txt \\) 2>/dev/null; true", repo, filepath.Join(root, "state")))
		if found != "" {
			t.Errorf("%s reaches the place's files: %q", u.name, found)
		}
	}

	// A unit with no allow-list has no network.
	if devices := shut.run(`grep -c : /proc/net/dev`); strings.TrimSpace(devices) != "1" {
		t.Errorf("shut has %q network devices, want the loopback alone", devices)
	}
	if got := shut.run(`wget -T 3 -q -O /dev/null http://1.1.1.1/ && echo reached`); strings.Contains(got, "reached\n") {
		t.Errorf("shut reaches an address: %q", got)
	}

	// A unit with one reaches no address directly, and no host it does not
	// name.
	if got := open.run(`http_proxy= HTTP_PROXY= wget -T 3 -q -O /dev/null http://1.1.1.1/ && echo reached`); strings.Contains(got, "reached\n") {
		t.Errorf("open reaches an address without the proxy: %q", got)
	}
	if got := open.run(`wget -T 10 -O /dev/null http://example.org/`); !strings.Contains(got, "403") {
		t.Errorf("the proxy did not refuse a host not allowed with 403: %q", got)
	}

	// Another unit is not reached, though it listens: its own reaches it.
	address := strings.Fields(peer.run(`(echo pong | nc -l -p 9999 >/dev/null 2>&1 &); hostname -i`))
	if len(address) == 0 {
		t.Fatal("peer has no address")
	}
	for _, u := range []*shell{shut, open} {
		if got := u.run(`(sleep 1) | nc -w 3 ` + address[0] + ` 9999`); strings.Contains(got, "pong") {
			t.Errorf("%s reaches the other unit at %s: %q", u.name, address[0], got)
		}
	}
	if got := peer.run(`(sleep 1) | nc -w 3 127.0.0.1 9999`); !strings.Contains(got, "pong") {
		t.Errorf("the listener the others were tried against did not answer its own unit: %q", got)
	}

	// The secret is in the unit, and filtered from what it writes.
	if got := strings.TrimSpace(open.run(`echo ${#WSMCP_UNIT_TOKEN}`)); got != fmt.Sprint(len(token)) {
		t.Errorf("the unit's secret has length %q, want %d", got, len(token))
	}
	if got := open.run(`echo "$WSMCP_UNIT_TOKEN"`); got != "[REDACTED WSMCP_UNIT_TOKEN]\n" {
		t.Errorf("the secret was written as %q", got)
	}
	if got := shut.run(`echo "x${WSMCP_UNIT_TOKEN}x"`); got != "xx\n" {
		t.Errorf("a unit with no secret has one: %q", got)
	}

	for _, u := range []*shell{shut, open, peer} {
		if err := u.p.Close(); err != nil {
			t.Errorf("close %s: %v", u.name, err)
		}
	}
	// One unit is left running for the session's end to end.
	start("shut")
	call("return", map[string]any{})
	closed = true
	if err := r.Close(); err != nil {
		t.Errorf("close: %v", err)
	}
	if strings.Contains(stderr.String(), token) {
		t.Errorf("the box's standard error holds the secret")
	}

	// Nothing is left: no container, and no network but the egress proxies'
	// shared one.
	added := func(before, after []string) []string {
		var out []string
		for _, a := range after {
			if !slices.Contains(before, a) && a != "agentworkspace-egress" {
				out = append(out, a)
			}
		}
		return out
	}
	if left := added(beforeContainers, containers()); len(left) != 0 {
		t.Errorf("containers left: %q", left)
	}
	if left := added(beforeNetworks, networks()); len(left) != 0 {
		t.Errorf("networks left: %q", left)
	}
}
