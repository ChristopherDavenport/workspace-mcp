//go:build docker && unix

package command

// TestDockerBoxStockDatabases: services written the way a person writes a compose file,
// with the stock postgres and redis images, under the service hardening. It is skipped
// unless the place image is named and both images are on the host.

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

const (
	stockCompose = `services:
  db:
    image: postgres:17-alpine
    environment:
      POSTGRES_PASSWORD: example
      POSTGRES_DB: app
    healthcheck:
      test: ["CMD-SHELL", "pg_isready -U postgres -d app"]
      interval: 1s
      timeout: 3s
      retries: 20
    expose: ["5432"]
  cache:
    image: redis:7-alpine
    healthcheck:
      test: ["CMD", "redis-cli", "ping"]
      interval: 1s
      retries: 20
    depends_on:
      db:
        condition: service_healthy
`
	stockTest = `package svc

import (
	"bufio"
	"encoding/binary"
	"io"
	"net"
	"testing"
	"time"
)

func dial(t *testing.T, addr string) net.Conn {
	t.Helper()
	c, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	c.SetDeadline(time.Now().Add(10 * time.Second))
	t.Cleanup(func() { c.Close() })
	return c
}

func TestDatabasesAnswer(t *testing.T) {
	c := dial(t, "cache:6379")
	r := bufio.NewReader(c)
	line := func() string {
		s, err := r.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	// The place's own redis had a key planted; this run's is fresh.
	c.Write([]byte("GET planted\r\n"))
	if got := line(); got != "$-1\r\n" {
		t.Fatalf("GET planted = %q; want nil: the run's cache is not fresh", got)
	}
	c.Write([]byte("SET k v\r\n"))
	if got := line(); got != "+OK\r\n" {
		t.Fatalf("SET = %q", got)
	}
	c.Write([]byte("GET k\r\n"))
	if got := line() + line(); got != "$1\r\nv\r\n" {
		t.Fatalf("GET = %q", got)
	}

	p := dial(t, "db:5432")
	req := make([]byte, 8)
	binary.BigEndian.PutUint32(req, 8)
	binary.BigEndian.PutUint32(req[4:], 80877103)
	p.Write(req)
	b := make([]byte, 1)
	if _, err := io.ReadFull(p, b); err != nil || (b[0] != 'N' && b[0] != 'S') {
		t.Fatalf("SSLRequest answer %q, %v", b, err)
	}

	q := dial(t, "db:5432")
	body := append([]byte{0, 3, 0, 0}, []byte("user\x00postgres\x00database\x00app\x00\x00")...)
	msg := make([]byte, 4, 4+len(body))
	binary.BigEndian.PutUint32(msg, uint32(4+len(body)))
	q.Write(append(msg, body...))
	if _, err := io.ReadFull(q, b); err != nil || b[0] != 'R' {
		t.Fatalf("StartupMessage answer %q, %v; want an authentication request", b, err)
	}
}
`
)

func TestDockerBoxStockDatabases(t *testing.T) {
	image := unitsImage(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	t.Cleanup(cancel)
	for _, im := range []string{"postgres:17-alpine", "redis:7-alpine"} {
		if out, err := exec.CommandContext(ctx, "docker", "image", "inspect", im).CombinedOutput(); err != nil {
			t.Skipf("%s is not on this machine (a maker never pulls): %v\n%s", im, err, out)
		}
	}
	root := t.TempDir()
	bin := buildBox(ctx, t, root)
	repo := svcRepo(ctx, t, root, "repo",
		map[string]string{"compose.yaml": stockCompose, "go.mod": svcGoMod, "svc.go": svcSource, "svc_test.go": stockTest}, nil)
	cfgPath := writeConfig(t, root, os.Getenv("AGENTWORKSPACE_CHECKOUT_RUNTIME"), map[string]any{
		"image":    image,
		"services": map[string]any{"file": "compose.yaml", "images": []string{"postgres:17-alpine", "redis:7-alpine"}, "ready_seconds": 120},
		"checks": map[string]any{"db-test": map[string]any{
			"services": []string{"db", "cache"},
			"plan": map[string]any{
				"build":   []any{map[string]any{"argv": []string{"go", "test", "-c", "-o", "{out}/t.test", "."}}},
				"run":     []any{map[string]any{"argv": []string{"{out}/t.test", "-test.v"}}},
				"restore": []string{"**/*_test.go"},
			},
		}},
	})
	containersBefore, networksBefore, volumesBefore := containers(ctx, t), networks(ctx, t), volumes(ctx, t)
	b := runBox(ctx, t, bin, cfgPath, repo)

	started := time.Now()
	text := b.call("make", map[string]any{})
	t.Logf("make with postgres and redis took %s", time.Since(started))
	var made struct {
		Place struct {
			Network  struct{ Mode string }          `json:"network"`
			Services []struct{ Name, State string } `json:"services"`
		} `json:"place"`
	}
	if err := json.Unmarshal([]byte(text), &made); err != nil {
		t.Fatalf("make answered %q: %v", text, err)
	}
	if made.Place.Network.Mode != "internal" || len(made.Place.Services) != 2 {
		t.Fatalf("statement: %+v\n%s", made.Place, text)
	}
	for _, s := range made.Place.Services {
		if s.State != "ready" {
			t.Errorf("service %s is %s", s.Name, s.State)
		}
	}
	type list struct {
		Services []struct {
			Name   string `json:"name"`
			State  string `json:"state"`
			Starts int    `json:"starts"`
		} `json:"services"`
	}
	expect := func(starts map[string]int) {
		t.Helper()
		var l list
		if err := json.Unmarshal([]byte(b.call("services", map[string]any{})), &l); err != nil || len(l.Services) != 2 {
			t.Fatalf("services: %+v, %v", l, err)
		}
		for _, s := range l.Services {
			if s.State != "ready" || s.Starts != starts[s.Name] {
				t.Errorf("service %+v; want ready, starts %d", s, starts[s.Name])
			}
		}
	}
	expect(map[string]int{"db": 1, "cache": 1})

	if got := b.bash(`printf 'PING\r\n' | nc -w 3 cache 6379`); !strings.Contains(got, "+PONG") {
		t.Errorf("PING = %q", got)
	}
	b.bash(`nc -z -w 3 db 5432 && echo db-open`)
	b.bash(`printf 'SET planted 1\r\n' | nc -w 3 cache 6379`)

	started = time.Now()
	text = b.call("check", map[string]string{"name": "db-test"})
	t.Logf("check db-test took %s", time.Since(started))
	var rep struct {
		State      string                         `json:"state"`
		Why        string                         `json:"why"`
		Definitive bool                           `json:"definitive"`
		Services   []struct{ Name, State string } `json:"services"`
	}
	if err := json.Unmarshal([]byte(text), &rep); err != nil {
		t.Fatalf("check answered %q: %v", text, err)
	}
	if rep.State != "passed" || !rep.Definitive || len(rep.Services) != 2 || rep.Services[0].State != "ready" || rep.Services[1].State != "ready" {
		t.Errorf("check db-test: %+v\n%s", rep, text)
	}
	if got := b.bash(`printf 'GET planted\r\n' | nc -w 3 cache 6379`); !strings.Contains(got, "$1") {
		t.Errorf("the place's own redis lost its key: %q", got)
	}

	started = time.Now()
	if text := b.call("service_restart", map[string]string{"name": "db"}); !strings.Contains(text, "restarted empty") {
		t.Errorf("service_restart = %s", text)
	}
	t.Logf("restart of db took %s", time.Since(started))
	expect(map[string]int{"db": 2, "cache": 1})
	if text := b.call("service_logs", map[string]string{"name": "db"}); !strings.Contains(text, "ready to accept connections") {
		t.Errorf("service_logs db = %.600s", text)
	}

	b.call("return", map[string]any{})
	b.end()
	if got := added(containersBefore, containers(ctx, t)); len(got) != 0 {
		t.Errorf("containers left: %v", got)
	}
	if got := added(networksBefore, networks(ctx, t)); len(got) != 0 {
		t.Errorf("networks left: %v", got)
	}
	if got := added(volumesBefore, volumes(ctx, t)); len(got) != 0 {
		t.Errorf("volumes left: %v", got)
	}
}
