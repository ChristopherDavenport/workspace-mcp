package command

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const projectCompose = "services:\n  web:\n    image: busybox:latest\n    command: [\"sleep\", \"1000\"]\n"

func writeProject(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for n, c := range files {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, n)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, n), []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestProjectServicesReadTheFileAsThePersonLeftIt(t *testing.T) {
	dir := writeProject(t, map[string]string{
		"workspace.md":     "---\nservices:\n  file: sub/compose.yaml\n---\nbody\n",
		"sub/compose.yaml": projectCompose,
	})
	ps, err := projectServices(dir)(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if ps.File != "sub/compose.yaml" || len(ps.Services) != 1 || ps.Services[0].Name != "web" || len(ps.Hash) != 64 {
		t.Errorf("%+v", ps)
	}
}

func TestProjectServicesWithNoFileOrNoServicesFileAreEmpty(t *testing.T) {
	ps, err := projectServices(t.TempDir())(context.Background())
	if err != nil || ps.Hash != "" || ps.File != "" {
		t.Errorf("%+v %v", ps, err)
	}
	dir := writeProject(t, map[string]string{"workspace.md": "---\nchecks:\n  a:\n    run: [\"true\"]\n---\n"})
	ps, err = projectServices(dir)(context.Background())
	if err != nil || ps.Hash == "" || len(ps.Services) != 0 {
		t.Errorf("%+v %v", ps, err)
	}
}

func TestProjectServicesRefuseALinkAndAnEscape(t *testing.T) {
	outside := writeProject(t, map[string]string{"c.yaml": projectCompose})
	dir := writeProject(t, map[string]string{"workspace.md": "---\nservices:\n  file: compose.yaml\n---\n"})
	if err := os.Symlink(filepath.Join(outside, "c.yaml"), filepath.Join(dir, "compose.yaml")); err != nil {
		t.Fatal(err)
	}
	_, err := projectServices(dir)(context.Background())
	if err == nil || !strings.Contains(err.Error(), "link") || strings.Contains(err.Error(), outside) {
		t.Errorf("a linked compose file: %v", err)
	}
	dir2 := writeProject(t, map[string]string{"workspace.md": "---\nservices:\n  file: ../c.yaml\n---\n"})
	// The reader refuses the file, so it contributes nothing: no services are read.
	if ps, err := projectServices(dir2)(context.Background()); err != nil || ps.File != "" || len(ps.Services) != 0 {
		t.Errorf("a path out of the directory: %+v %v", ps, err)
	}
	dir3 := t.TempDir()
	if err := os.Symlink(filepath.Join(outside, "c.yaml"), filepath.Join(dir3, "workspace.md")); err != nil {
		t.Fatal(err)
	}
	if _, err := projectServices(dir3)(context.Background()); err == nil || !strings.Contains(err.Error(), "link") {
		t.Errorf("a linked workspace.md: %v", err)
	}
}

func TestProjectFileValues(t *testing.T) {
	for _, v := range []string{"", "on", "off"} {
		if err := checkProjectFile(v); err != nil {
			t.Errorf("%q: %v", v, err)
		}
	}
	if err := checkProjectFile("maybe"); err == nil {
		t.Error("maybe is accepted")
	}
}
