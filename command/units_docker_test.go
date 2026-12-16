//go:build docker && unix

package command

// Real-docker runs of the box's units: workspace-mcp box with units over a
// place made from a git repository. They run the image named by
// AGENTWORKSPACE_CHECKOUT_IMAGE, which must have sh, git and busybox's nc and
// wget (an alpine image with git does), under the runtime
// AGENTWORKSPACE_CHECKOUT_RUNTIME (the default, runsc, when unset). The tests
// are skipped when the image is unset.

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

// unitsImage is the image the tests run, and they are skipped without one.
func unitsImage(t *testing.T) string {
	t.Helper()
	image := os.Getenv("AGENTWORKSPACE_CHECKOUT_IMAGE")
	if image == "" {
		t.Skip("AGENTWORKSPACE_CHECKOUT_IMAGE is unset: name an image with sh, git, nc and wget to run it")
	}
	return image
}

// output runs a command and returns what it wrote, trimmed.
func output(ctx context.Context, t *testing.T, name string, args ...string) string {
	t.Helper()
	out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("%s %s: %v\n%s", name, strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// containers are the ids of the containers docker has, stopped ones among them.
func containers(ctx context.Context, t *testing.T) []string {
	t.Helper()
	return strings.Fields(output(ctx, t, "docker", "ps", "-aq", "--no-trunc"))
}

func networks(ctx context.Context, t *testing.T) []string {
	t.Helper()
	return strings.Fields(output(ctx, t, "docker", "network", "ls", "--format", "{{.Name}}"))
}

// added is what after holds and before does not, but the egress proxies' shared
// network, which stays.
func added(before, after []string) []string {
	var out []string
	for _, a := range after {
		if !slices.Contains(before, a) && a != "agentworkspace-egress" {
			out = append(out, a)
		}
	}
	return out
}

// buildBox builds workspace-mcp into dir, for this docker to run in a place and
// in a sidecar.
func buildBox(ctx context.Context, t *testing.T, dir string) string {
	t.Helper()
	bin := filepath.Join(dir, "workspace-mcp")
	build := exec.CommandContext(ctx, "go", "build", "-o", bin, "./cmd/workspace-mcp")
	build.Dir = ".." // the module root
	build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build workspace-mcp: %v\n%s", err, out)
	}
	return bin
}

// gitRepo makes a git repository of one file, of-the-location.txt, under dir.
func gitRepo(ctx context.Context, t *testing.T, dir string) string {
	t.Helper()
	repo := filepath.Join(dir, "repo")
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "of-the-location.txt"), []byte("the location\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git := []string{"-C", repo, "-c", "user.name=dax", "-c", "user.email=dax@example.com"}
	output(ctx, t, "git", append(git, "init", "--quiet")...)
	output(ctx, t, "git", append(git, "add", "of-the-location.txt")...)
	output(ctx, t, "git", append(git, "commit", "--quiet", "-m", "init")...)
	return repo
}

// unitServer is a unit of the config that runs unitProgram, under the runtime
// rt, or the default when rt is "".
func unitServer(name, image, rt string, hosts, secrets []string) map[string]any {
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

// writeConfig writes cfg as a box config in root, with its state and lock
// directories there and the places' runtime rt.
func writeConfig(t *testing.T, root, rt string, cfg map[string]any) string {
	t.Helper()
	cfg["state_dir"] = filepath.Join(root, "state")
	cfg["lock_dir"] = filepath.Join(root, "lock")
	if rt != "" {
		cfg["runtime"] = rt
	}
	b, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "box.json")
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// boxProcess is a box run as a program, with a client of it.
type boxProcess struct {
	t      *testing.T
	ctx    context.Context
	cmd    *exec.Cmd
	r      *connect.Remote
	stderr bytes.Buffer // read it once the box has ended
	closed bool
}

// runBox runs bin box over repo with the config at cfg, and env over this
// process's environment, and connects to it. The test's end hangs up.
func runBox(ctx context.Context, t *testing.T, bin, cfg, repo string, env ...string) *boxProcess {
	t.Helper()
	b := &boxProcess{t: t, ctx: ctx, cmd: exec.CommandContext(ctx, bin, "box", "--config", cfg, "--dir", repo)}
	b.cmd.Env = append(os.Environ(), env...)
	b.cmd.Stderr = &b.stderr
	b.cmd.WaitDelay = 10 * time.Second
	// The box settles the place and ends the units after its input closes.
	r, err := connect.Connect(ctx, &sdk.CommandTransport{Command: b.cmd, TerminateDuration: time.Minute}, connect.ConnectOptions{Name: "test", Version: "1"})
	if err != nil {
		t.Fatalf("connect: %v\nstderr: %s", err, b.stderr.String())
	}
	b.r = r
	t.Cleanup(func() {
		_ = b.close()
		if t.Failed() {
			t.Logf("a box's standard error:\n%s", b.stderr.String())
		}
	})
	return b
}

// close hangs up on the box, the first time, and waits for it to end.
func (b *boxProcess) close() error {
	if b.closed {
		return nil
	}
	b.closed = true
	return b.r.Close()
}

// end hangs up, and wants the box to exit with status 0.
func (b *boxProcess) end() {
	b.t.Helper()
	if err := b.close(); err != nil {
		b.t.Errorf("close: %v", err)
	}
	if s := b.cmd.ProcessState; s == nil || s.ExitCode() != 0 {
		b.t.Errorf("the box ended with %v, want exit status 0", s)
	}
}

// call calls the box's tool and returns what it answered.
func (b *boxProcess) call(tool string, args any) string {
	b.t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		b.t.Fatal(err)
	}
	res, err := b.r.Call(b.ctx, connect.Call{Tool: tool, Call: agenttool.Call{ID: tool, Args: raw}})
	if err != nil {
		b.t.Fatalf("%s: %v\n%s", tool, err, res.Output.String())
	}
	return res.Output.String()
}

// start starts the unit called name.
func (b *boxProcess) start(name string) *shell {
	b.t.Helper()
	p, err := b.r.StartServer(b.ctx, name, nil)
	if err != nil {
		b.t.Fatalf("start %s: %v", name, err)
	}
	return &shell{t: b.t, name: name, p: p, out: bufio.NewReader(p.Stdout())}
}

// holdsNothing reports whether the process pid has closed its files, so that
// its locks are free: it is gone, or a zombie not yet waited for.
func holdsNothing(pid int) bool {
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	return err != nil || strings.Contains(string(stat), ") Z ")
}

// TestDockerUnits: from inside a unit neither the place's files, another unit
// nor any address is reachable without an allow-list; a unit's secret is in it
// and filtered from what it writes; and nothing is left after the end.
func TestDockerUnits(t *testing.T) {
	image := unitsImage(t)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	// A cleanup, not a defer: the boxes' cleanups, which run first, need ctx.
	t.Cleanup(cancel)

	// A unit that holds a secret names its image by content id.
	id := output(ctx, t, "docker", "image", "inspect", "--format", "{{.Id}}", image)
	root := t.TempDir()
	bin := buildBox(ctx, t, root)
	repo := gitRepo(ctx, t, root)
	rt := os.Getenv("AGENTWORKSPACE_CHECKOUT_RUNTIME")
	cfgPath := writeConfig(t, root, rt, map[string]any{
		"image": image,
		"servers": []any{
			unitServer("shut", image, rt, nil, nil),
			unitServer("open", id, rt, []string{"example.com"}, []string{"WSMCP_UNIT_TOKEN"}),
			unitServer("peer", id, rt, []string{"example.org"}, []string{"WSMCP_UNIT_TOKEN"}),
		},
	})

	beforeContainers, beforeNetworks := containers(ctx, t), networks(ctx, t)

	const token = "unit-token-4f9c1a7e"
	box := runBox(ctx, t, bin, cfgPath, repo, "WSMCP_UNIT_TOKEN="+token)

	list, err := box.r.Servers(ctx)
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

	box.call("make", map[string]any{})
	box.call("write", map[string]string{"path": "of-the-place.txt", "content": "in the place\n"})

	shut, open, peer := box.start("shut"), box.start("open"), box.start("peer")

	// Neither the location, the place's clone nor the place's files are in a
	// unit.
	for _, u := range []*shell{shut, open, peer} {
		found := u.run(fmt.Sprintf("ls %q %q 2>/dev/null; find / \\( -path /proc -o -path /sys \\) -prune -o \\( -name of-the-location.txt -o -name of-the-place.txt \\) -print 2>/dev/null; true", repo, filepath.Join(root, "state")))
		if found != "" {
			t.Errorf("%s reaches the place's files: %q", u.name, found)
		}
	}

	// A unit with no allow-list has no network.
	if routes := shut.run(`tail -n +2 /proc/net/route`); routes != "" {
		t.Errorf("shut has routes: %q", routes)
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
	// The one host it names it reaches, through the proxy. It is a host of the
	// internet, so the request is tried more than once.
	var reached string
	for try := range 5 {
		if try > 0 {
			time.Sleep(3 * time.Second)
		}
		if reached = open.run(`wget -T 10 -q -O /dev/null http://example.com/ && echo reached`); strings.Contains(reached, "reached\n") {
			break
		}
	}
	if !strings.Contains(reached, "reached\n") {
		t.Errorf("open does not reach example.com, which it names, through the proxy, in 5 tries: %q", reached)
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
	// One unit is left running for the box's end to end, which exits 0.
	box.start("shut")
	box.call("return", map[string]any{})
	box.end()
	if strings.Contains(box.stderr.String(), token) {
		t.Errorf("the box's standard error holds the secret")
	}

	// Nothing is left: no container, and no network but the egress proxies'
	// shared one.
	if left := added(beforeContainers, containers(ctx, t)); len(left) != 0 {
		t.Errorf("containers left: %q", left)
	}
	if left := added(beforeNetworks, networks(ctx, t)); len(left) != 0 {
		t.Errorf("networks left: %q", left)
	}
}

// TestDockerUnitsSweep: a box removes at start the containers and networks of
// the units of a box killed with SIGKILL, and leaves a running box's unit
// alone; and a place whose network is allow does not reach a unit by its
// address.
func TestDockerUnitsSweep(t *testing.T) {
	image := unitsImage(t)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	// A cleanup, not a defer: the boxes' cleanups, which run first, need ctx.
	t.Cleanup(cancel)

	root := t.TempDir()
	bin := buildBox(ctx, t, root)
	repo := gitRepo(ctx, t, root)
	rt := os.Getenv("AGENTWORKSPACE_CHECKOUT_RUNTIME")
	cfgPath := writeConfig(t, root, rt, map[string]any{
		"image":   image,
		"network": map[string]any{"internet": "allow", "allow": []string{"example.com"}},
		"servers": []any{unitServer("net", image, rt, []string{"example.com"}, nil)},
	})
	beforeContainers, beforeNetworks := containers(ctx, t), networks(ctx, t)

	live := runBox(ctx, t, bin, cfgPath, repo)
	unit := live.start("net")
	address := strings.Fields(unit.run(`(echo pong | nc -l -p 9999 >/dev/null 2>&1 &); hostname -i`))
	if len(address) == 0 {
		t.Fatal("the unit has no address")
	}
	liveContainers := added(beforeContainers, containers(ctx, t))
	liveNetworks := added(beforeNetworks, networks(ctx, t))
	if len(liveContainers) == 0 || len(liveNetworks) == 0 {
		t.Fatalf("a running unit with a network added containers %q and networks %q", liveContainers, liveNetworks)
	}

	// The place, on an allow network of its own, does not reach the unit, which
	// listens: the unit itself reaches the listener.
	live.call("make", map[string]any{})
	got := live.call("bash", map[string]string{"command": "echo tried; (sleep 1) | nc -w 3 " + address[0] + " 9999; true"})
	if !strings.Contains(got, "tried") || strings.Contains(got, "pong") {
		t.Errorf("the place reaches the unit at %s: %q", address[0], got)
	}
	if got := unit.run(`(sleep 1) | nc -w 3 127.0.0.1 9999`); !strings.Contains(got, "pong") {
		t.Errorf("the listener the place was tried against did not answer its own unit: %q", got)
	}

	// A second box starts its unit, and is killed.
	heldContainers, heldNetworks := containers(ctx, t), networks(ctx, t)
	doomed := runBox(ctx, t, bin, cfgPath, repo)
	doomed.start("net").run("true")
	deadContainers := added(heldContainers, containers(ctx, t))
	deadNetworks := added(heldNetworks, networks(ctx, t))
	if len(deadContainers) == 0 || len(deadNetworks) == 0 {
		t.Fatalf("the second box's unit added containers %q and networks %q", deadContainers, deadNetworks)
	}
	if err := doomed.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	// The client's close fails, its server killed.
	_ = doomed.close()
	waitFor(t, "end of the killed box", func() bool { return holdsNothing(doomed.cmd.Process.Pid) })
	now := containers(ctx, t)
	for _, c := range deadContainers {
		if !slices.Contains(now, c) {
			t.Fatalf("the killed box's container %s is gone before any sweep", c)
		}
	}

	// A third box's sweep removes what the second left.
	sweeper := runBox(ctx, t, bin, cfgPath, repo)
	deadline := time.Now().Add(90 * time.Second)
	for {
		nowContainers, nowNetworks := containers(ctx, t), networks(ctx, t)
		var left []string
		for _, c := range deadContainers {
			if slices.Contains(nowContainers, c) {
				left = append(left, c)
			}
		}
		for _, n := range deadNetworks {
			if slices.Contains(nowNetworks, n) {
				left = append(left, n)
			}
		}
		if len(left) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the killed box's unit left %q after the next box's start", left)
		}
		time.Sleep(time.Second)
	}

	// The running box's unit is untouched.
	nowContainers, nowNetworks := containers(ctx, t), networks(ctx, t)
	for _, c := range liveContainers {
		if !slices.Contains(nowContainers, c) {
			t.Errorf("the running box's container %s is gone", c)
		}
	}
	for _, n := range liveNetworks {
		if !slices.Contains(nowNetworks, n) {
			t.Errorf("the running box's network %s is gone", n)
		}
	}
	if got := unit.run("echo alive"); got != "alive\n" {
		t.Errorf("the running box's unit answered %q", got)
	}

	live.call("return", map[string]any{})
	live.end()
	sweeper.end()
	if left := added(beforeContainers, containers(ctx, t)); len(left) != 0 {
		t.Errorf("containers left: %q", left)
	}
	if left := added(beforeNetworks, networks(ctx, t)); len(left) != 0 {
		t.Errorf("networks left: %q", left)
	}
}
