package command

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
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

func TestProjectServicesRefuseAGitElementALinkedDirectoryAndAFIFO(t *testing.T) {
	for _, file := range []string{".git/config", "sub/.GIT/compose.yaml", ".Git"} {
		dir := writeProject(t, map[string]string{
			"workspace.md":          "---\nservices:\n  file: " + file + "\n---\n",
			".git/config":           projectCompose,
			"sub/.GIT/compose.yaml": projectCompose,
		})
		ps, err := projectServices(dir)(context.Background())
		if len(ps.Services) != 0 || ps.File != "" {
			t.Errorf("%s: services were read: %+v", file, ps)
		}
		if err != nil && (strings.Contains(err.Error(), file) || strings.Contains(err.Error(), "config")) {
			t.Errorf("%s: the error names the value: %v", file, err)
		}
	}
	// A file the reader allows but the box must refuse: the error names the key only.
	dir := writeProject(t, map[string]string{"workspace.md": "---\nservices:\n  file: a/.git/c.yaml\n---\n", "a/.git/c.yaml": projectCompose})
	if ps, err := projectServices(dir)(context.Background()); len(ps.Services) != 0 || err == nil || !strings.Contains(err.Error(), ".git directory") || strings.Contains(err.Error(), "c.yaml") {
		t.Errorf("a .git element: %+v %v", ps, err)
	}

	// A compose path through a linked directory.
	outside := writeProject(t, map[string]string{"c.yaml": projectCompose})
	dir = writeProject(t, map[string]string{"workspace.md": "---\nservices:\n  file: linked/c.yaml\n---\n"})
	if err := os.Symlink(outside, filepath.Join(dir, "linked")); err != nil {
		t.Fatal(err)
	}
	if ps, err := projectServices(dir)(context.Background()); err == nil || !strings.Contains(err.Error(), "link") || len(ps.Services) != 0 || strings.Contains(err.Error(), outside) {
		t.Errorf("a linked directory: %+v %v", ps, err)
	}

	// A FIFO as workspace.md or as the compose file is refused and never blocks.
	within := func(name string, fn func() error) error {
		done := make(chan error, 1)
		go func() { done <- fn() }()
		select {
		case err := <-done:
			return err
		case <-time.After(5 * time.Second):
			t.Fatalf("%s blocked on a FIFO", name)
			return nil
		}
	}
	dir = t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(dir, "workspace.md"), 0o600); err != nil {
		t.Skipf("no FIFOs here: %v", err)
	}
	err := within("workspace.md", func() error { _, err := projectServices(dir)(context.Background()); return err })
	if err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Errorf("a FIFO workspace.md: %v", err)
	}
	dir = writeProject(t, map[string]string{"workspace.md": "---\nservices:\n  file: compose.yaml\n---\n"})
	if err := syscall.Mkfifo(filepath.Join(dir, "compose.yaml"), 0o600); err != nil {
		t.Fatal(err)
	}
	err = within("compose.yaml", func() error { _, err := projectServices(dir)(context.Background()); return err })
	if err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Errorf("a FIFO compose file: %v", err)
	}
}

func TestServicesConfigProjectReaderAsAnEmbeddingProgramUsesIt(t *testing.T) {
	cfg := &ServicesConfig{Images: []string{"busybox:*"}}
	read := cfg.ProjectReader
	// The root file names a compose file: its services are read.
	dir := writeProject(t, map[string]string{
		"workspace.md": "---\nservices:\n  file: compose.yaml\n---\n",
		"compose.yaml": projectCompose,
	})
	ps, err := read(dir)(context.Background())
	if err != nil || ps.File != "compose.yaml" || len(ps.Services) != 1 || ps.Services[0].Name != "web" || ps.Hash == "" {
		t.Errorf("a root file naming a compose file: %+v %v", ps, err)
	}
	// No root file: no services, no error.
	if ps, err := read(t.TempDir())(context.Background()); err != nil || len(ps.Services) != 0 || ps.File != "" {
		t.Errorf("no root file: %+v %v", ps, err)
	}
	// A path through .git is refused, without quoting it.
	dir = writeProject(t, map[string]string{
		"workspace.md":  "---\nservices:\n  file: a/.git/c.yaml\n---\n",
		"a/.git/c.yaml": projectCompose,
	})
	if ps, err := read(dir)(context.Background()); err == nil || len(ps.Services) != 0 || !strings.Contains(err.Error(), ".git") || strings.Contains(err.Error(), "c.yaml") {
		t.Errorf("a .git path: %+v %v", ps, err)
	}
}
