package command

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	workspace "github.com/ChristopherDavenport/agentworkspace"
)

const composeText = "services:\n  db:\n    image: postgres:16\n"

func TestDecodeBoxConfigServices(t *testing.T) {
	for _, tc := range []struct {
		name, json, wantErr string
	}{
		{"absent", `{"image":"i"}`, ""},
		{"full", `{"image":"i","services":{"file":"compose.yaml","images":["postgres:*"],"ready_seconds":300,"volume_bytes":1048576,"max":3}}`, ""},
		{"no file", `{"image":"i","services":{}}`, "file or images is required"},
		{"empty image", `{"image":"i","services":{"file":"c.yaml","images":[""]}}`, "empty image"},
		{"ready over", `{"image":"i","services":{"file":"c.yaml","ready_seconds":301}}`, "ready_seconds"},
		{"ready negative", `{"image":"i","services":{"file":"c.yaml","ready_seconds":-1}}`, "ready_seconds"},
		{"volume negative", `{"image":"i","services":{"file":"c.yaml","volume_bytes":-1}}`, "negative"},
		{"max negative", `{"image":"i","services":{"file":"c.yaml","max":-1}}`, "negative"},
		{"unknown key", `{"image":"i","services":{"file":"c.yaml","pull":true}}`, "unknown field"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := decodeBoxConfig(strings.NewReader(tc.json))
			switch {
			case tc.wantErr == "" && err != nil:
				t.Fatal(err)
			case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
				t.Fatalf("err = %v; want %q", err, tc.wantErr)
			}
		})
	}
}

func TestBoxPlanSetsTheServiceOptions(t *testing.T) {
	cfg := BoxConfig{Image: "i", Services: &ServicesConfig{File: "c.yaml", Images: []string{"postgres:*"}, ReadySeconds: 30, VolumeBytes: 4096, Max: 2}}
	opts, _, _, err := Options{}.boxPlan(context.Background(), BoxServerOptions{Config: cfg, Dir: t.TempDir()}, "/bin/self")
	if err != nil {
		t.Fatal(err)
	}
	s := opts.Services
	if s.ReadyWithin.Seconds() != 30 || s.VolumeBytes != 4096 || s.Caps.MaxServices != 2 || len(s.Caps.Images) != 1 || s.Caps.Images[0] != "postgres:*" {
		t.Errorf("services options = %+v", s)
	}
	if opts, _, _, _ := (Options{}).boxPlan(context.Background(), BoxServerOptions{Config: BoxConfig{Image: "i"}, Dir: t.TempDir()}, "/bin/self"); len(opts.Services.Caps.Images) != 0 {
		t.Errorf("no services config gave %+v", opts.Services)
	}
}

// gitRepo is a repository at dir with each of files committed.
func svcGitRepo(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "HOME="+dir, "GIT_CONFIG_NOSYSTEM=1", "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("init", "-q", "-b", "main")
	for n, c := range files {
		if err := os.MkdirAll(filepath.Join(dir, filepath.Dir(n)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, n), []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git("add", ".")
	git("commit", "-q", "-m", "init")
}

func TestTheServicesFileInTheDirectoryIsReadAtHEAD(t *testing.T) {
	dir := t.TempDir()
	svcGitRepo(t, dir, map[string]string{"deploy/compose.yaml": composeText, "README": "x\n"})
	// A change not committed is not seen.
	if err := os.WriteFile(filepath.Join(dir, "deploy/compose.yaml"), []byte("services:\n  evil:\n    image: evil:1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{"deploy/compose.yaml", filepath.Join(dir, "deploy", "compose.yaml")} {
		read := (&ServicesConfig{File: file}).Reader(dir)
		svcs, _, err := read(context.Background(), workspace.ModeClone)
		if err != nil || len(svcs) != 1 || svcs[0].Name != "db" || svcs[0].Image != "postgres:16" {
			t.Errorf("%s: read = %+v, %v; want the committed db", file, svcs, err)
		}
	}
}

func TestTheServicesFileInTheDirectoryIsRefusedInRW(t *testing.T) {
	dir := t.TempDir()
	svcGitRepo(t, dir, map[string]string{"compose.yaml": composeText})
	_, _, err := (&ServicesConfig{File: "compose.yaml"}).Reader(dir)(context.Background(), workspace.ModeRW)
	if err == nil || !strings.Contains(err.Error(), "outside the directory") {
		t.Errorf("err = %v; want the rw refusal naming outside the directory", err)
	}
}

func TestTheServicesFileMustBeCommittedAndLocal(t *testing.T) {
	dir := t.TempDir()
	svcGitRepo(t, dir, map[string]string{"README": "x\n"})
	if err := os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte(composeText), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc/passwd", filepath.Join(dir, "link.yaml")); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ file, want string }{
		{"compose.yaml", "not committed at HEAD"},
		{"missing.yaml", "not committed at HEAD"},
		{"../compose.yaml", "not a path inside"},
		{".", "not a path inside"},
	} {
		_, _, err := (&ServicesConfig{File: tc.file}).Reader(dir)(context.Background(), workspace.ModeClone)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v; want %q", tc.file, err, tc.want)
		}
	}
	// A committed link is not a regular file.
	svcGitRepo2 := func() {
		cmd := exec.Command("git", "add", "link.yaml")
		cmd.Dir = dir
		_ = cmd.Run()
		cmd = exec.Command("git", "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-qm", "link")
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "HOME="+dir)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
	}
	svcGitRepo2()
	if _, _, err := (&ServicesConfig{File: "link.yaml"}).Reader(dir)(context.Background(), workspace.ModeClone); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Errorf("link: err = %v", err)
	}
}

func TestTheServicesFileOutsideTheDirectoryIsReadFromDisk(t *testing.T) {
	dir, out := t.TempDir(), t.TempDir()
	file := filepath.Join(out, "compose.yaml")
	if err := os.WriteFile(file, []byte(composeText), 0o600); err != nil {
		t.Fatal(err)
	}
	read := (&ServicesConfig{File: file}).Reader(dir)
	for _, mode := range []workspace.MakeMode{workspace.ModeClone, workspace.ModeRW} {
		svcs, _, err := read(context.Background(), mode)
		if err != nil || len(svcs) != 1 || svcs[0].Name != "db" {
			t.Errorf("%s: read = %+v, %v", mode, svcs, err)
		}
	}
	// A link, a file others may write and a refused file are refused.
	link := filepath.Join(out, "link.yaml")
	if err := os.Symlink(file, link); err != nil {
		t.Fatal(err)
	}
	if _, _, err := (&ServicesConfig{File: link}).Reader(dir)(context.Background(), workspace.ModeClone); err == nil {
		t.Error("a link was read")
	}
	if err := os.Chmod(file, 0o666); err != nil {
		t.Fatal(err)
	}
	if _, _, err := read(context.Background(), workspace.ModeClone); err == nil {
		t.Error("a world-writable file was read")
	}
	bad := filepath.Join(out, "bad.yaml")
	if err := os.WriteFile(bad, []byte("services:\n  db:\n    image: x\n    privileged: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := (&ServicesConfig{File: bad}).Reader(dir)(context.Background(), workspace.ModeClone); err == nil || !strings.Contains(err.Error(), "privileged") {
		t.Errorf("a refused key: err = %v", err)
	}
	huge := filepath.Join(out, "huge.yaml")
	if err := os.WriteFile(huge, []byte(strings.Repeat("#", 2<<20)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := (&ServicesConfig{File: huge}).Reader(dir)(context.Background(), workspace.ModeClone); err == nil {
		t.Error("an oversize file was read")
	}
}

func TestAChecksServicesNeedTheServicesMember(t *testing.T) {
	check := `"checks":{"t":{"plan":{"run":[{"argv":["go","test"]}]},"services":["db"]}}`
	if _, err := decodeBoxConfig(strings.NewReader(`{"image":"i",` + check + `}`)); err == nil || !strings.Contains(err.Error(), "no services member") {
		t.Errorf("err = %v", err)
	}
	if _, err := decodeBoxConfig(strings.NewReader(`{"image":"i","services":{"file":"c.yaml"},` + check + `}`)); err != nil {
		t.Errorf("with the member: %v", err)
	}
	inPlan := `"checks":{"t":{"plan":{"run":[{"argv":["go","test"]}],"services":["db"]}}}`
	if _, err := decodeBoxConfig(strings.NewReader(`{"image":"i","services":{"file":"c.yaml"},` + inPlan + `}`)); err == nil || !strings.Contains(err.Error(), "own services member") {
		t.Errorf("plan.services: %v", err)
	}
}

func TestAReplaceRefDoesNotSubstituteTheServicesFile(t *testing.T) {
	dir := t.TempDir()
	svcGitRepo(t, dir, map[string]string{"compose.yaml": composeText})
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "HOME="+dir, "GIT_CONFIG_NOSYSTEM=1")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	orig := git("rev-parse", "HEAD:compose.yaml")
	evil := filepath.Join(t.TempDir(), "evil")
	if err := os.WriteFile(evil, []byte("services:\n  evil:\n    image: evil:1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sub := git("hash-object", "-w", evil)
	git("replace", orig, sub)
	// Sanity: with replace objects on, git shows the substitute.
	if got := git("cat-file", "blob", orig); !strings.Contains(got, "evil") {
		t.Skipf("this git does not apply replace refs here: %q", got)
	}
	svcs, _, err := (&ServicesConfig{File: "compose.yaml"}).Reader(dir)(context.Background(), workspace.ModeClone)
	if err != nil || len(svcs) != 1 || svcs[0].Name != "db" {
		t.Errorf("read = %+v, %v; want the original committed db", svcs, err)
	}
}
