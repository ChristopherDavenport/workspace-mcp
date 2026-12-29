package command

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testDigestImage = "example/api@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// TestLoadBoxConfigReadsTheServers: every member of a server reads back.
func TestLoadBoxConfigReadsTheServers(t *testing.T) {
	cfg, err := loadBoxConfig(writeFile(t, t.TempDir(), "box.json", `{"image": "i", "servers": [{
		"name": "api", "description": "d", "image": "`+testDigestImage+`",
		"command": ["serve", "-x"], "env": {"A": "1"}, "secrets": ["TOKEN"],
		"network": {"allow": ["a.example.com"]}, "runtime": "runc", "user": "1:2",
		"limits": {"cpus": 1.5, "memory_bytes": 1024, "pids": 8}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	got, err := json.Marshal(cfg.Servers)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"api"`, `"d"`, testDigestImage, `"-x"`, `"A":"1"`, `"TOKEN"`, `"a.example.com"`, `"runc"`, `"1:2"`, `"cpus":1.5`, `"memory_bytes":1024`, `"pids":8`} {
		if !strings.Contains(string(got), want) {
			t.Errorf("the server reads back without %s: %s", want, got)
		}
	}
}

// TestLoadBoxConfigRefusesAServer: an unknown field, and a secret twice or by a
// bad name, are refused. The content id is taken.
func TestLoadBoxConfigRefusesAServer(t *testing.T) {
	server := func(more string) string {
		return `{"image": "i", "servers": [{"name": "api", "command": ["x"], ` + more + `}]}`
	}
	id := "sha256:" + strings.Repeat("a", 64)
	for _, tc := range []struct {
		name, body, err string
	}{
		{"an unknown field", server(`"image": "i", "mounts": []`), `unknown field "mounts"`},
		{"an unknown network field", server(`"image": "i", "network": {"internet": "on"}`), `unknown field "internet"`},
		{"an unknown limit", server(`"image": "i", "limits": {"disk": 1}`), `unknown field "disk"`},
		{"a secret twice", server(`"image": "` + id + `", "secrets": ["TOKEN", "TOKEN"]`), "TOKEN twice"},
		{"a secret that is a value", server(`"image": "` + id + `", "secrets": ["s3cr3t-value"]`), "not a variable's name"},
		{"a tag with no secret", server(`"image": "example/api:1"`), ""},
		{"a content id with a secret", server(`"image": "` + id + `", "secrets": ["TOKEN"]`), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadBoxConfig(writeFile(t, t.TempDir(), "box.json", tc.body))
			if tc.err == "" {
				if err != nil {
					t.Errorf("refused: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Errorf("error %v, want it to hold %q", err, tc.err)
			}
			if err != nil && strings.Contains(err.Error(), "s3cr3t") {
				t.Errorf("the error holds the value: %v", err)
			}
		})
	}
}

// A secret with an image named by tag is refused when the config is a file as when it
// is a value (TestNewBoxServerChecksItsConfig): a tag could be moved to another program.
func TestTheBoxCommandRefusesASecretWithATag(t *testing.T) {
	t.Setenv("WSMCP_TEST_TOKEN", "a-value-of-some-length")
	config := writeFile(t, t.TempDir(), "box.json", `{"image": "i", "servers": [{"name": "api", "image": "example/api:1", "command": ["x"], "secrets": ["WSMCP_TEST_TOKEN"], "network": {"allow": ["api.example.com"]}}]}`)
	var out bytes.Buffer
	code := Box(t.Context(), []string{"--dir", t.TempDir(), "--config", config}, Stdio{In: strings.NewReader(""), Out: io.Discard, Err: &out}, Options{Docker: &fakeDocker{}})
	if code != 2 || !strings.Contains(out.String(), "must be named by digest") {
		t.Errorf("exit %d, said %q", code, out.String())
	}
}

// TestBoxConfigWithServersIsOneOfYourOwn: a config that declares servers may
// not be a link or writable by others, and one with none may.
func TestBoxConfigWithServersIsOneOfYourOwn(t *testing.T) {
	dir := t.TempDir()
	plain := writeFile(t, dir, "plain.json", `{"image": "i"}`)
	units := writeFile(t, dir, "units.json", `{"image": "i", "servers": [{"name": "a", "image": "x", "command": ["c"]}]}`)
	for _, tc := range []struct {
		name, path, err string
		mode            os.FileMode
	}{
		{"a link to it", "link", "it is a link", 0o600},
		{"writable by group", "units.json", "writable by group or others", 0o660},
		{"of my own", "units.json", "", 0o644},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.Chmod(units, tc.mode); err != nil {
				t.Fatal(err)
			}
			path := units
			if tc.path == "link" {
				path = filepath.Join(dir, "link.json")
				if err := os.Symlink(units, path); err != nil {
					t.Fatal(err)
				}
			}
			_, err := loadBoxConfig(path)
			if (tc.err == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), tc.err)) {
				t.Errorf("error %v, want %q", err, tc.err)
			}
		})
	}
	link := filepath.Join(dir, "plainlink.json")
	if err := os.Symlink(plain, link); err != nil {
		t.Fatal(err)
	}
	if _, err := loadBoxConfig(link); err != nil {
		t.Errorf("a config with no servers is refused as a link: %v", err)
	}
}

// TestBoxReadsSecretsAndTakesThemOut: the box command reads each named secret
// and removes it from its environment; an unset one exits 1 naming the server
// and the variable; a config with servers inside --dir exits 2. The docker is
// a fake, which the sweep at start asks.
func TestBoxReadsSecretsAndTakesThemOut(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("running as root, which a unit refuses")
	}
	root := t.TempDir()
	config := func(dir string) string {
		return writeFile(t, dir, "box.json", fmt.Sprintf(`{"image": "i", "state_dir": %q, "lock_dir": %q, "servers": [
			{"name": "api", "image": %q, "command": ["serve"], "secrets": ["WSMCP_TEST_TOKEN"], "network": {"allow": ["api.example.com"]}},
			{"name": "other", "image": %q, "command": ["serve"], "secrets": ["WSMCP_TEST_TOKEN"], "network": {"allow": ["other.example.com"]}}]}`,
			filepath.Join(root, "state"), filepath.Join(root, "lock"), testDigestImage, testDigestImage))
	}
	run := func(args ...string) (int, string) {
		var stderr bytes.Buffer
		code := Box(context.Background(), args, Stdio{In: strings.NewReader(""), Out: io.Discard, Err: &stderr}, Options{Docker: &fakeDocker{}})
		return code, stderr.String()
	}
	dir := t.TempDir()
	path := config(root)

	code, stderr := run("--config", path, "--dir", dir)
	if code != 1 || !strings.Contains(stderr, `server "api": its secret WSMCP_TEST_TOKEN is not set`) {
		t.Errorf("unset: exit %d, %q", code, stderr)
	}
	t.Setenv("WSMCP_TEST_TOKEN", "")
	if code, stderr := run("--config", path, "--dir", dir); code != 1 || !strings.Contains(stderr, "WSMCP_TEST_TOKEN") {
		t.Errorf("empty: exit %d, %q", code, stderr)
	}

	t.Setenv("WSMCP_TEST_TOKEN", "s3cr3t")
	inside := config(dir)
	if code, stderr := run("--config", inside, "--dir", dir); code != 2 || !strings.Contains(stderr, "outside --dir") {
		t.Errorf("inside --dir: exit %d, %q", code, stderr)
	}
	if _, ok := os.LookupEnv("WSMCP_TEST_TOKEN"); !ok {
		t.Error("a refused config read the secret")
	}
	code, stderr = run("--config", path, "--dir", dir)
	if code != 0 {
		t.Fatalf("exit %d, %q", code, stderr)
	}
	if v, ok := os.LookupEnv("WSMCP_TEST_TOKEN"); ok {
		t.Errorf("the secret is still in the environment: %q", v)
	}
	if strings.Contains(stderr, "s3cr3t") {
		t.Errorf("standard error holds the secret: %q", stderr)
	}
}
