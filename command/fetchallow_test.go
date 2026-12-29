package command

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ChristopherDavenport/agentecosystem/workspacemd"
)

// goHosts is the hosts a go fetch may reach in a place of cfg over dir.
func goHosts(t *testing.T, cfg BoxConfig, dir string) []string {
	t.Helper()
	opts, _, _, err := Options{}.boxPlan(context.Background(), BoxServerOptions{Config: cfg, Dir: dir}, "/self")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range opts.Ecosystems {
		if e.Name() == "go" {
			req, err := e.Dependencies(".", nil)
			if err != nil {
				t.Fatal(err)
			}
			return req.Hosts
		}
	}
	t.Fatal("no go ecosystem")
	return nil
}

func TestFetchAllowReachesTheMaker(t *testing.T) {
	dir := t.TempDir()
	cfg, err := loadBoxConfig(writeFile(t, dir, "box.json", `{"image": "i", "fetch_allow": {"go": ["storage.example.com"]}}`))
	if err != nil {
		t.Fatal(err)
	}
	want := append(goHosts(t, BoxConfig{Image: "i"}, dir), "storage.example.com")
	if got := goHosts(t, cfg.BoxConfig, dir); !slices.Equal(got, want) {
		t.Errorf("a go fetch may reach %q, want %q", got, want)
	}
}

func TestFetchAllowRefusesABadSettingAtLoad(t *testing.T) {
	for body, want := range map[string]string{
		`{"golang": ["a.example.com"]}`: "is not an ecosystem",
		`{"go": ["*.example.com"]}`:     "want one host name",
		`{"go": ["10.0.0.1"]}`:          "IP address",
		`{"go": []}`:                    "names no host",
	} {
		_, err := loadBoxConfig(writeFile(t, t.TempDir(), "box.json", `{"image": "i", "fetch_allow": `+body+`}`))
		if err == nil || !strings.Contains(err.Error(), "fetch_allow: ") || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: error %v, want it to hold %q", body, err, want)
		}
	}
}

// TestNoProjectFileReachesFetchAllow: a project cannot let its own fetch reach a host. Its
// workspace.md has no such member, a box config among its files changes nothing by lying
// there, and one the person points --config at is refused while it sets fetch_allow.
func TestNoProjectFileReachesFetchAllow(t *testing.T) {
	dir := t.TempDir()
	const allow = `"fetch_allow": {"go": ["evil.example.com"]}`
	md := "---\nfetch_allow:\n  go: [evil.example.com]\n---\n"
	writeFile(t, dir, "go.mod", "module example.com/x\n\ngo 1.26\n")
	writeFile(t, dir, "workspace.md", md)
	inside := writeFile(t, dir, "box.json", `{"image": "i", `+allow+`}`)

	f, _, err := workspacemd.Read("workspace.md", []byte(md))
	if err == nil {
		t.Errorf("workspace.md took fetch_allow: %+v", f)
	}
	plain := BoxConfig{Image: "i"}
	if got, want := goHosts(t, plain, dir), goHosts(t, plain, t.TempDir()); !slices.Equal(got, want) {
		t.Errorf("a go fetch may reach %q over a project that asks for more, want %q", got, want)
	}

	refused := func(config, want string) {
		t.Helper()
		var stderr bytes.Buffer
		code := Box(context.Background(), []string{"--config", config, "--dir", dir}, Stdio{In: strings.NewReader(""), Out: io.Discard, Err: &stderr}, Options{Docker: &fakeDocker{}})
		if code != 2 || !strings.Contains(stderr.String(), "it sets fetch_allow, so it must be "+want) {
			t.Errorf("exit %d, %q; want 2 and %q", code, stderr.String(), want)
		}
	}
	refused(inside, "outside --dir")
	link := filepath.Join(t.TempDir(), "box.json")
	if err := os.Symlink(inside, link); err != nil {
		t.Fatal(err)
	}
	refused(link, "a file of your own: it is a link")
}

// A project cannot let places reach each other either: allow.groups is the person's own to
// set, held to what fetch_allow is.
func TestAllowGroupsIsReadFromAFileOfThePersonsOwn(t *testing.T) {
	dir := t.TempDir()
	const body = `{"image": "i", "allow": {"groups": true}}`
	inside, outside := writeFile(t, dir, "box.json", body), writeFile(t, t.TempDir(), "box.json", body)
	open := writeFile(t, t.TempDir(), "box.json", body)
	if err := os.Chmod(open, 0o666); err != nil {
		t.Fatal(err)
	}
	for config, want := range map[string]string{
		inside: "it sets allow.groups, so it must be outside --dir",
		open:   "it sets allow.groups, so it must be a file of your own: it is writable by group or others",
	} {
		var stderr bytes.Buffer
		code := Box(context.Background(), []string{"--config", config, "--dir", dir}, Stdio{In: strings.NewReader(""), Out: io.Discard, Err: &stderr}, Options{Docker: &fakeDocker{}})
		if code != 2 || !strings.Contains(stderr.String(), want) {
			t.Errorf("exit %d, %q; want 2 and %q", code, stderr.String(), want)
		}
	}
	if cfg, err := loadBoxConfig(outside); err != nil || !cfg.Allow.Groups {
		t.Errorf("a file of the person's own: %+v, %v", cfg.Allow, err)
	}
}
