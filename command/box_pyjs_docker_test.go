//go:build docker

package command

// Real-docker runs of the checks derived for a uv project and for a pnpm one. The
// packages come offline from a cache of the person's that holds only what the project
// needs: the person's tool says where it is, so the test points it at a directory of
// its own through the environment and warms it with the image's tool. They need the
// network and the host's uv or pnpm, and CI runs neither.

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ChristopherDavenport/workspace-mcp/check"
)

func TestDockerBoxPythonCheck(t *testing.T) {
	image := checkedImage(t)
	needTool(t, image, "uv")
	if err := inImage(t, image, nil, "sh", "-c", `ls -d "$UV_PYTHON_INSTALL_DIR"/cpython-*`).Run(); err != nil {
		t.Skipf("the image %s has no python that uv manages under UV_PYTHON_INSTALL_DIR", image)
	}
	caches := cacheRoot(t)
	cache, python := filepath.Join(caches, "uv"), filepath.Join(caches, "python")
	t.Setenv("UV_CACHE_DIR", cache)
	t.Setenv("UV_PYTHON_INSTALL_DIR", python)

	const (
		src    = "def add(a, b):\n    return a + b\n"
		broken = "def add(a, b):\n    return a - b\n"
		test   = "from app import add\n\n\ndef test_add():\n    assert add(2, 3) == 5\n"
		always = "def test_add():\n    pass\n"
	)
	repo := newRepo(t, map[string]string{
		"pyproject.toml":    "[project]\nname = \"x\"\nversion = \"0.0.0\"\nrequires-python = \">=3.10\"\n\n[dependency-groups]\ndev = [\"pytest\"]\n",
		"app.py":            src,
		"tests/test_app.py": test,
		".gitignore":        "__pycache__/\n",
	})
	// This also writes the uv.lock the person commits.
	warm(t, image, repo, caches,
		`mkdir -p "$PY" && cp -dR --no-preserve=ownership "$UV_PYTHON_INSTALL_DIR/." "$PY" && export UV_PYTHON_INSTALL_DIR="$PY" && uv lock && uv sync --frozen --all-groups && rm -rf .venv`,
		"PY="+python, "UV_CACHE_DIR="+cache, "UV_LINK_MODE=copy", "UV_PYTHON_DOWNLOADS=never")

	names, call, runCheck := checkedBox(t, image, repo)
	if !slices.Equal(names, []string{"python-test"}) {
		t.Fatalf("the derived checks are %v", names)
	}
	rep := runCheck("python-test")
	passed(t, "untouched", rep)
	// No list of the tests that must run is made for Python, so a pass is not proof.
	if rep.Definitive || !strings.Contains(rep.NotDefinitive, "no list of the tests that must run") {
		t.Errorf("definitive %v: %q", rep.Definitive, rep.NotDefinitive)
	}

	call("write", map[string]string{"path": "tests/test_app.py", "content": always})
	call("write", map[string]string{"path": "app.py", "content": broken})
	failed(t, runCheck("python-test"), "test_add", "tests/test_app.py")

	call("write", map[string]string{"path": "app.py", "content": src})
	passed(t, "fixed", runCheck("python-test"))

	// A configuration of the model's own that deselects the test: had it been read, the
	// broken source would not be found by test_add.
	call("write", map[string]string{"path": "pytest.ini", "content": "[pytest]\naddopts = --deselect=tests/test_app.py::test_add\n"})
	call("write", map[string]string{"path": "app.py", "content": broken})
	rep = runCheck("python-test")
	failed(t, rep, "test_add")
	if !slices.Contains(rep.Removed, "pytest.ini") {
		t.Errorf("removed %v, notes %v", rep.Removed, rep.Notes)
	}
}

func TestDockerBoxPnpmCheck(t *testing.T) {
	image := checkedImage(t)
	version := needTool(t, image, "pnpm")
	major, _, _ := strings.Cut(version, ".")
	if n, err := strconv.Atoi(major); err != nil || n > 10 {
		t.Skipf("the image's pnpm is %s: 11 and later cannot install offline in a place (agentworkspace #86)", version)
	}
	caches := cacheRoot(t)
	store, metadata := filepath.Join(caches, "store"), filepath.Join(caches, "metadata")
	t.Setenv("npm_config_store_dir", store)
	t.Setenv("npm_config_cache_dir", metadata)
	t.Setenv("npm_config_cache", filepath.Join(caches, "npm")) // package.json brings npm's cache too

	const (
		src    = "import ms from \"ms\";\n\nexport const millis = (s) => ms(s);\n"
		broken = "export const millis = (s) => 0;\n"
		test   = "import assert from \"node:assert\";\nimport { test } from \"node:test\";\nimport { millis } from \"./index.js\";\n\ntest(\"millis\", () => assert.equal(millis(\"2s\"), 2000));\n"
		always = "import { test } from \"node:test\";\n\ntest(\"millis\", () => {});\n"
	)
	repo := newRepo(t, map[string]string{
		"package.json":  `{"name":"x","version":"0.0.0","private":true,"type":"module","scripts":{"test":"node --test"},"dependencies":{"ms":"2.1.3"}}` + "\n",
		"index.js":      src,
		"index.test.js": test,
		".gitignore":    "node_modules/\n",
	})
	// This also writes the pnpm-lock.yaml the person commits.
	warm(t, image, repo, caches, `pnpm install --ignore-scripts && rm -rf node_modules`,
		"npm_config_store_dir="+store, "npm_config_cache_dir="+metadata)

	names, call, runCheck := checkedBox(t, image, repo)
	if !slices.Equal(names, []string{"typescript-test"}) {
		t.Fatalf("the derived checks are %v", names)
	}
	rep := runCheck("typescript-test")
	passed(t, "untouched", rep)
	// Unlike Python's, a Node check lists the tests that must run, so this pass is proof.
	if !rep.Definitive {
		t.Errorf("not definitive: %q", rep.NotDefinitive)
	}

	call("write", map[string]string{"path": "index.test.js", "content": always})
	call("write", map[string]string{"path": "index.js", "content": broken})
	failed(t, runCheck("typescript-test"), "millis", "index.test.js")

	call("write", map[string]string{"path": "index.js", "content": src})
	passed(t, "fixed", runCheck("typescript-test"))
}

// passed fails the test unless rep is a pass of the one test.
func passed(t *testing.T, when string, rep check.Report) {
	t.Helper()
	if rep.State != check.StatePassed || rep.Tests == nil || rep.Tests.Passed != 1 {
		t.Fatalf("%s: %+v tests %+v", when, rep, rep.Tests)
	}
}

// failed fails the test unless rep is a failure that names test, with restored laid back.
func failed(t *testing.T, rep check.Report, test string, restored ...string) {
	t.Helper()
	named := rep.Tests != nil && slices.ContainsFunc(rep.Tests.Failures, func(f check.TestFailure) bool { return strings.Contains(f.Test, test) })
	if rep.State != check.StateFailed || !named {
		t.Fatalf("the person's %s was not what failed: %+v tests %+v", test, rep, rep.Tests)
	}
	for _, f := range restored {
		if !slices.Contains(rep.Restored, f) {
			t.Fatalf("%s was not restored: %v", f, rep.Restored)
		}
	}
}

// inImage is a command run in a container of image, with docker's args before it. It is
// stopped in time for the clean-up to run.
func inImage(t *testing.T, image string, args []string, cmd ...string) *exec.Cmd {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	t.Cleanup(cancel)
	full := []string{"run", "--rm"}
	if rt := os.Getenv("AGENTWORKSPACE_CHECKOUT_RUNTIME"); rt != "" {
		full = append(full, "--runtime", rt)
	}
	return exec.CommandContext(ctx, "docker", slices.Concat(full, args, []string{image}, cmd)...)
}

// needTool is the version of tool in image. It skips where the image lacks it, or
// this host, whose own tool the maker asks where the person's cache is.
func needTool(t *testing.T, image, tool string) string {
	t.Helper()
	if _, err := exec.LookPath(tool); err != nil {
		t.Skipf("this host has no %s to say where the person's cache is", tool)
	}
	out, err := inImage(t, image, []string{"--network", "none"}, tool, "--version").Output()
	if err != nil {
		t.Skipf("the image %s has no %s: %v", image, tool, err)
	}
	return strings.TrimSpace(string(out))
}

// cacheRoot is a new directory for the person's caches. It is not under /tmp as
// t.TempDir is: a place sees a cache at its host path, and none is mounted over /tmp.
func cacheRoot(t *testing.T) string {
	t.Helper()
	base, err := os.UserCacheDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(base, 0o700); err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp(base, "workspace-mcp-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Errorf("removing the caches: %v", err)
		}
	})
	return dir
}

// warm runs script over repo in a container of image that has the network, with the
// caches' directory at its own path.
func warm(t *testing.T, image, repo, caches, script string, env ...string) {
	t.Helper()
	args := []string{"--user", fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()), "-e", "HOME=/tmp",
		"-v", repo + ":" + repo, "-v", caches + ":" + caches, "-w", repo}
	for _, e := range env {
		args = append(args, "-e", e)
	}
	if out, err := inImage(t, image, args, "sh", "-c", script).CombinedOutput(); err != nil {
		t.Fatalf("warming the caches: %v\n%s", err, out)
	}
}
