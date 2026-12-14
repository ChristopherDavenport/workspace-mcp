package tools

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// writeModulesConfigs makes n submodules' config files under the git
// directory of the repository at dir, named m000, m001 and so on, so that
// they sort in that order. The last one has extra appended.
func writeModulesConfigs(t *testing.T, dir string, n int, extra string) {
	t.Helper()
	for i := 0; i < n; i++ {
		d := filepath.Join(dir, ".git", "modules", fmt.Sprintf("m%03d", i))
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		body := "[core]\n\trepositoryformatversion = 0\n"
		if i == n-1 {
			body += extra
		}
		if err := os.WriteFile(filepath.Join(d, "config"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// TestSubmoduleConfigsAreBounded: the submodules' configurations under a
// git directory are read up to modulesMaxConfigs. Exactly that many are
// read; one more withholds the read, and a program named in the one past
// the bound (last in byte order, so the old cut-off would drop it) does
// not run.
func TestSubmoduleConfigsAreBounded(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	ctx := context.Background()
	t.Run("exactly the bound is read", func(t *testing.T) {
		dir := t.TempDir()
		nestedTop(t, dir)
		writeModulesConfigs(t, dir, modulesMaxConfigs, "")
		f := newWS(t, dir)
		if g, err := GitHead(ctx, f); err != nil || g.Withheld != "" {
			t.Fatalf("%d submodule configs: %+v, %v; want read", modulesMaxConfigs, g, err)
		}
	})
	t.Run("one more is withheld, and the program past the bound does not run", func(t *testing.T) {
		dir := t.TempDir()
		mark := filepath.Join(t.TempDir(), "ran")
		nestedTop(t, dir)
		writeModulesConfigs(t, dir, modulesMaxConfigs+1, filterConfig(mark))
		f := newWS(t, dir)
		g, err := GitHead(ctx, f)
		if err != nil || !strings.Contains(g.Withheld, fmt.Sprint(modulesMaxConfigs)) {
			t.Fatalf("%d submodule configs: %+v, %v; want withheld", modulesMaxConfigs+1, g, err)
		}
		assertFilterDidNotRun(t, dir, mark, "")
	})
}
