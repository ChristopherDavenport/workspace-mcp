//go:build docker && unix

package command

// A real-docker run of the box's services (machine 4): a committed compose file with one
// busybox web service, read at HEAD (an uncommitted edit on disk is not seen), started
// beside the place on an internal network, reached by name from the place, listed, logged
// and restarted by the tools, used by a check that names it (and not by one that does
// not), and removed with the place. A second box whose compose names an image the config
// does not list fails its make and leaves nothing.
//
// It runs the image named by AGENTWORKSPACE_CHECKOUT_IMAGE, which must have sh, git, go,
// nc and wget, and busybox:latest, which must be on this machine already (a maker never
// pulls). It is skipped when the image is unset. Run it with:
//
//	AGENTWORKSPACE_CHECKOUT_IMAGE=<image> go test -tags docker -run TestDockerBoxServices -count=1 -timeout 15m ./command

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agenttool"

	"github.com/ChristopherDavenport/workspace-mcp/connect"
)

const (
	svcCompose = `services:
  web:
    image: busybox:latest
    command: ["sh", "-c", "mkdir -p /data/www && echo hello-from-service > /data/www/index.html && exec httpd -f -p 8080 -h /data/www"]
    volumes:
      - data:/data
    expose: [8080]
    healthcheck:
      test: ["CMD-SHELL", "wget -q -O- http://127.0.0.1:8080/"]
      interval: 1s
      retries: 20
volumes:
  data:
`
	svcComposeEvil = "services:\n  web:\n    image: evil.example/web:1\n"
	svcComposeBad  = "services:\n  db:\n    image: postgres:16\n"

	svcGoMod  = "module example.com/svc\n\ngo 1.21\n"
	svcSource = "package svc\n"
	svcTest   = `package svc

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestServiceAnswers(t *testing.T) {
	var last error
	for i := 0; i < 10; i++ {
		resp, err := http.Get("http://web:8080/")
		if err == nil {
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if strings.Contains(string(body), "hello-from-service") {
				return
			}
			last = io.ErrUnexpectedEOF
		} else {
			last = err
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Fatalf("the service did not answer: %v", last)
}
`
)

// svcRepo is a git repository at root/name with the files committed, then each of dirty
// written over its file on disk, uncommitted.
func svcRepo(ctx context.Context, t *testing.T, root, name string, files, dirty map[string]string) string {
	t.Helper()
	repo := filepath.Join(root, name)
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(m map[string]string) {
		for n, c := range m {
			if err := os.WriteFile(filepath.Join(repo, n), []byte(c), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	write(files)
	git := []string{"-C", repo, "-c", "user.name=dax", "-c", "user.email=dax@example.com"}
	output(ctx, t, "git", append(git, "init", "--quiet")...)
	output(ctx, t, "git", append(git, "add", ".")...)
	output(ctx, t, "git", append(git, "commit", "--quiet", "-m", "init")...)
	write(dirty)
	return repo
}

// volumes are the names of the volumes docker has.
func volumes(ctx context.Context, t *testing.T) []string {
	t.Helper()
	return strings.Fields(output(ctx, t, "docker", "volume", "ls", "-q"))
}

// try calls the box's tool and returns its text and whether it failed. A call is inline.
func (b *boxProcess) try(tool string, args any) (string, bool) {
	b.t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		b.t.Fatal(err)
	}
	res, err := b.r.Call(b.ctx, connect.Call{Tool: tool, Call: agenttool.Call{ID: tool, Args: raw}})
	if err != nil {
		return err.Error() + "\n" + res.Output.String(), true
	}
	return res.Output.String(), false
}

// bash runs command in the place, stamped as the host stamps it, and returns what it wrote.
func (b *boxProcess) bash(command string) string {
	b.t.Helper()
	args, err := json.Marshal(map[string]string{"command": command})
	if err != nil {
		b.t.Fatal(err)
	}
	facts, err := b.r.Facts(b.ctx, connect.Call{Tool: "bash", Call: agenttool.Call{ID: "bash", Args: args}})
	if err != nil {
		b.t.Fatalf("bash facts: %v", err)
	}
	if facts.Rewrite != nil {
		args = facts.Rewrite
	}
	res, err := b.r.Call(b.ctx, connect.Call{Tool: "bash", Call: agenttool.Call{ID: "bash", Args: args}})
	if err != nil {
		b.t.Fatalf("bash %q: %v\n%s", command, err, res.Output.String())
	}
	return res.Output.String()
}

func TestDockerBoxServices(t *testing.T) {
	image := unitsImage(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	t.Cleanup(cancel)
	if out, err := exec.CommandContext(ctx, "docker", "image", "inspect", "busybox:latest").CombinedOutput(); err != nil {
		t.Skipf("busybox:latest is not on this machine (a maker never pulls): %v\n%s", err, out)
	}
	root := t.TempDir()
	bin := buildBox(ctx, t, root)
	rt := os.Getenv("AGENTWORKSPACE_CHECKOUT_RUNTIME")

	// a. The location: the compose file committed, with an uncommitted edit on disk that
	// names an image the config does not list, and a Go module whose test reaches the
	// service by name.
	repo := svcRepo(ctx, t, root, "repo",
		map[string]string{"compose.yaml": svcCompose, "go.mod": svcGoMod, "svc.go": svcSource, "svc_test.go": svcTest},
		map[string]string{"compose.yaml": svcComposeEvil})
	plan := func() map[string]any {
		return map[string]any{
			"build":   []any{map[string]any{"argv": []string{"go", "test", "-c", "-o", "{out}/t.test", "."}}},
			"run":     []any{map[string]any{"argv": []string{"{out}/t.test", "-test.v", "-test.run", "TestServiceAnswers"}}},
			"restore": []string{"**/*_test.go"},
		}
	}
	cfgPath := writeConfig(t, root, rt, map[string]any{
		"image":    image,
		"services": map[string]any{"file": "compose.yaml", "images": []string{"busybox:latest"}, "ready_seconds": 120},
		"checks": map[string]any{
			"svc-test": map[string]any{"plan": plan(), "services": []string{"web"}, "description": "the tests, with the web service"},
			"no-svc":   map[string]any{"plan": plan(), "description": "the same tests, with no service"},
		},
	})

	containersBefore, networksBefore, volumesBefore := containers(ctx, t), networks(ctx, t), volumes(ctx, t)
	b := runBox(ctx, t, bin, cfgPath, repo)
	var tools []string
	for _, s := range b.r.Sets() {
		tools = append(tools, s.ID)
	}
	if !strings.Contains(strings.Join(tools, " "), "workspace-mcp/service") {
		t.Fatalf("the box offers no service set: %v\nstderr: %s", tools, b.stderr.String())
	}

	// b. make: the statement says internal network and lists web, ready.
	var made struct {
		Place struct {
			Network  struct{ Mode string } `json:"network"`
			Services []struct {
				Name  string `json:"name"`
				State string `json:"state"`
			} `json:"services"`
		} `json:"place"`
	}
	text := b.call("make", map[string]any{})
	if err := json.Unmarshal([]byte(text), &made); err != nil {
		t.Fatalf("make answered %q: %v", text, err)
	}
	if made.Place.Network.Mode != "internal" || len(made.Place.Services) != 1 || made.Place.Services[0].Name != "web" || made.Place.Services[0].State != "ready" {
		t.Fatalf("the statement after make: %+v\n%s", made.Place, text)
	}
	if strings.Contains(text, "evil.example") {
		t.Errorf("the uncommitted compose file was read: %s", text)
	}
	type svcList struct {
		Services []struct {
			Name   string `json:"name"`
			State  string `json:"state"`
			Starts int    `json:"starts"`
			Image  string `json:"image"`
		} `json:"services"`
	}
	var list svcList
	if err := json.Unmarshal([]byte(b.call("services", map[string]any{})), &list); err != nil || len(list.Services) != 1 {
		t.Fatalf("services: %+v, %v", list, err)
	}
	if s := list.Services[0]; s.Name != "web" || s.State != "ready" || s.Starts != 1 || s.Image != "busybox:latest" {
		t.Errorf("services = %+v; want web ready, starts 1, busybox:latest", s)
	}
	if got := b.bash("wget -q -O- http://web:8080/"); !strings.Contains(got, "hello-from-service") {
		t.Errorf("from the place, web answered %q", got)
	}

	// c. logs return; an unknown name lists the services there are.
	if _, failed := b.try("service_logs", map[string]string{"name": "web"}); failed {
		t.Error("service_logs web failed")
	}
	if text, failed := b.try("service_logs", map[string]string{"name": "nope"}); !failed || !strings.Contains(text, `no service named "nope"; the services are: web`) {
		t.Errorf("an unknown service gave %q, failed %v", text, failed)
	}

	// d. restart: ready again, starts 2, empty.
	text = b.call("service_restart", map[string]string{"name": "web"})
	if !strings.Contains(text, "restarted empty: everything a service writes is in memory") {
		t.Errorf("service_restart = %s", text)
	}
	list = svcList{}
	if err := json.Unmarshal([]byte(b.call("services", map[string]any{})), &list); err != nil || len(list.Services) != 1 || list.Services[0].State != "ready" || list.Services[0].Starts != 2 {
		t.Errorf("services after a restart: %+v, %v", list, err)
	}

	// e. the check that names web passes, definitively, and lists it; the one that does not
	// fails, since the name does not resolve.
	type checkRep struct {
		State      string `json:"state"`
		Definitive bool   `json:"definitive"`
		Services   []struct {
			Name  string `json:"name"`
			State string `json:"state"`
		} `json:"services"`
	}
	var rep checkRep
	text = b.call("check", map[string]string{"name": "svc-test"})
	if err := json.Unmarshal([]byte(text), &rep); err != nil {
		t.Fatalf("check answered %q: %v", text, err)
	}
	if rep.State != "passed" || !rep.Definitive || len(rep.Services) != 1 || rep.Services[0].Name != "web" || rep.Services[0].State != "ready" {
		t.Errorf("check svc-test: %+v\n%s", rep, text)
	}
	rep = checkRep{}
	text = b.call("check", map[string]string{"name": "no-svc"})
	if err := json.Unmarshal([]byte(text), &rep); err != nil {
		t.Fatalf("check answered %q: %v", text, err)
	}
	if rep.State != "failed" || len(rep.Services) != 0 {
		t.Errorf("check no-svc: %+v\n%s", rep, text)
	}

	// f. a second box whose compose names an image the config does not list: make fails,
	// naming the image and the config member, and nothing is left.
	root2 := t.TempDir()
	repo2 := svcRepo(ctx, t, root2, "repo", map[string]string{"compose.yaml": svcComposeBad, "go.mod": svcGoMod, "svc.go": svcSource}, nil)
	cfg2 := writeConfig(t, root2, rt, map[string]any{
		"image":    image,
		"services": map[string]any{"file": "compose.yaml", "images": []string{"busybox:latest"}},
	})
	containersMid, networksMid, volumesMid := containers(ctx, t), networks(ctx, t), volumes(ctx, t)
	b2 := runBox(ctx, t, bin, cfg2, repo2)
	text, failed := b2.try("make", map[string]any{})
	if !failed || !strings.Contains(text, `service db: image "postgres:16" is not in the box's list of service images (services.images)`) {
		t.Errorf("make with an image outside the list: %q, failed %v", text, failed)
	}
	b2.end()
	if got := added(containersMid, containers(ctx, t)); len(got) != 0 {
		t.Errorf("the refused make left containers: %v", got)
	}
	if got := added(networksMid, networks(ctx, t)); len(got) != 0 {
		t.Errorf("the refused make left networks: %v", got)
	}
	if got := added(volumesMid, volumes(ctx, t)); len(got) != 0 {
		t.Errorf("the refused make left volumes: %v", got)
	}

	// g. return: no container, network or volume of the place remains.
	b.call("return", map[string]any{})
	b.end()
	if got := added(containersBefore, containers(ctx, t)); len(got) != 0 {
		t.Errorf("containers left after return: %v", got)
	}
	if got := added(networksBefore, networks(ctx, t)); len(got) != 0 {
		t.Errorf("networks left after return: %v", got)
	}
	if got := added(volumesBefore, volumes(ctx, t)); len(got) != 0 {
		t.Errorf("volumes left after return: %v", got)
	}
}
