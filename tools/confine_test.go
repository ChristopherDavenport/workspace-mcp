package tools

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agenttool"
	workspace "github.com/ChristopherDavenport/agentworkspace"
)

// confined builds a workspace beside a directory that holds a secret,
// with symbolic links in the workspace that lead out and one that
// stays in.
func confined(t *testing.T) (ws *Files, dir, outside string) {
	t.Helper()
	base := t.TempDir()
	dir = filepath.Join(base, "work")
	outside = filepath.Join(base, "outside")
	for _, d := range []string{dir, outside, filepath.Join(dir, "sub")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("hunter2\nTODO secret\n"), 0o644))
	must(os.WriteFile(filepath.Join(dir, "inside.txt"), []byte("ok\n"), 0o644))
	must(os.Symlink(outside, filepath.Join(dir, "linkdir")))                               // directory out
	must(os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(dir, "linkfile"))) // file out
	must(os.Symlink("../../outside", filepath.Join(dir, "sub", "up")))                     // relative, out
	must(os.Symlink("inside.txt", filepath.Join(dir, "alias.txt")))                        // stays in
	ws = newWS(t, dir)
	return ws, dir, outside
}

func TestFileToolsRefusePathsOutsideTheWorkspace(t *testing.T) {
	ws, dir, outside := confined(t)
	secret := filepath.Join(outside, "secret.txt")
	tests := []struct {
		name string
		tool string
		args string
	}{
		{"read absolute", "read", `{"path":"` + secret + `"}`},
		{"read dotdot", "read", `{"path":"../outside/secret.txt"}`},
		{"read dotdot after a name", "read", `{"path":"sub/../../outside/secret.txt"}`},
		{"read through a directory link", "read", `{"path":"linkdir/secret.txt"}`},
		{"read through a file link", "read", `{"path":"linkfile"}`},
		{"read through a relative link", "read", `{"path":"sub/up/secret.txt"}`},
		{"read through a link by absolute path", "read", `{"path":"` + filepath.Join(dir, "linkdir", "secret.txt") + `"}`},
		{"write absolute", "write", `{"path":"` + filepath.Join(outside, "new.txt") + `","content":"x"}`},
		{"write dotdot", "write", `{"path":"../outside/new.txt","content":"x"}`},
		{"write through a directory link", "write", `{"path":"linkdir/new.txt","content":"x"}`},
		{"write over a file link", "write", `{"path":"linkfile","content":"x"}`},
		{"write mkdir through a link", "write", `{"path":"linkdir/a/b.txt","content":"x"}`},
		{"edit through a file link", "edit", `{"path":"linkfile","old_string":"hunter2","new_string":"x"}`},
		{"edit through a directory link", "edit", `{"path":"linkdir/secret.txt","old_string":"hunter2","new_string":"x"}`},
		{"ls absolute", "ls", `{"path":"` + outside + `"}`},
		{"ls through a link", "ls", `{"path":"linkdir"}`},
		{"ls paths, one absolute", "ls", `{"paths":[".","` + outside + `"]}`},
		{"ls paths, one through a link", "ls", `{"path":".","paths":["linkdir"]}`},
		{"glob path dotdot", "glob", `{"pattern":"*","path":".."}`},
		{"glob path through a link", "glob", `{"pattern":"*","path":"linkdir"}`},
		{"grep path absolute", "grep", `{"pattern":"hunter2","path":"` + outside + `"}`},
		{"grep path through a link", "grep", `{"pattern":"hunter2","path":"linkdir"}`},
		{"grep file link", "grep", `{"pattern":"hunter2","path":"linkfile"}`},
		{"grep paths, one absolute", "grep", `{"pattern":"hunter2","paths":["inside.txt","` + outside + `"]}`},
		{"grep paths, one through a link", "grep", `{"pattern":"hunter2","path":"inside.txt","paths":["linkdir"]}`},
	}
	byName := map[string]func() interface {
		Name() string
	}{}
	_ = byName
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tl := map[string]func() (string, error){
				"read":  func() (string, error) { return call(context.Background(), Read(ws), tc.args) },
				"write": func() (string, error) { return call(context.Background(), Write(ws), tc.args) },
				"edit":  func() (string, error) { return call(context.Background(), Edit(ws), tc.args) },
				"ls":    func() (string, error) { return call(context.Background(), LS(ws), tc.args) },
				"glob":  func() (string, error) { return call(context.Background(), Glob(ws), tc.args) },
				"grep":  func() (string, error) { return call(context.Background(), Grep(ws), tc.args) },
			}[tc.tool]
			out, err := tl()
			if err == nil || !strings.Contains(err.Error(), "outside the workspace") {
				t.Fatalf("err = %v, out = %q; want an outside-the-workspace refusal", err, out)
			}
			if strings.Contains(out, "hunter2") {
				t.Fatalf("leaked the secret: %q", out)
			}
		})
	}
	// Nothing was written outside.
	entries, _ := os.ReadDir(outside)
	if len(entries) != 1 {
		t.Errorf("outside directory changed: %v", entries)
	}
	if b, _ := os.ReadFile(filepath.Join(outside, "secret.txt")); string(b) != "hunter2\nTODO secret\n" {
		t.Errorf("secret was modified: %q", b)
	}
}

func TestSearchSkipsLinksThatLeave(t *testing.T) {
	ws, _, _ := confined(t)
	got, err := call(context.Background(), Grep(ws), `{"pattern":"hunter2|TODO|ok"}`)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(got, "hunter2") || strings.Contains(got, "secret") {
		t.Errorf("grep followed a link out:\n%s", got)
	}
	if !strings.Contains(got, "inside.txt:1:ok") {
		t.Errorf("grep missed the file inside:\n%s", got)
	}
	files, _ := call(context.Background(), Glob(ws), `{"pattern":"**"}`)
	if strings.Contains(files, "secret") || strings.Contains(files, "linkdir") || strings.Contains(files, "linkfile") {
		t.Errorf("glob listed a link that leaves:\n%s", files)
	}
	ls, _ := call(context.Background(), LS(ws), `{}`)
	if !strings.Contains(ls, "linkdir@ (link outside") || !strings.Contains(ls, "linkfile@ (link outside") {
		t.Errorf("ls does not flag the links that leave:\n%s", ls)
	}
}

func TestPathsInsideTheWorkspaceWork(t *testing.T) {
	ws, dir, _ := confined(t)
	ctx := context.Background()
	for _, p := range []string{"inside.txt", "./inside.txt", "sub/../inside.txt", filepath.Join(dir, "inside.txt"), "alias.txt"} {
		out, err := call(ctx, Read(ws), `{"path":"`+p+`"}`)
		if err != nil || !strings.Contains(out, "ok") {
			t.Errorf("read %q = %q, %v", p, out, err)
		}
	}
	out, err := call(ctx, Write(ws), `{"path":"`+filepath.Join(dir, "new", "f.txt")+`","content":"x"}`)
	if err != nil || !strings.Contains(out, "new/f.txt") {
		t.Errorf("write = %q, %v", out, err)
	}
	if _, err := call(ctx, Read(ws), `{"path":""}`); err == nil || !strings.Contains(err.Error(), "path is required") {
		t.Errorf("empty path: %v", err)
	}
}

func TestAWorkspaceReachedThroughALinkStillMatchesItsRealName(t *testing.T) {
	// The temporary directory may itself be reached through a link, as
	// /var is on macOS; its real name is the one with every link resolved.
	real, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(real, "f.txt"), []byte("hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	via := filepath.Join(t.TempDir(), "via")
	if err := os.Symlink(real, via); err != nil {
		t.Fatal(err)
	}
	ws := newWS(t, via)
	for _, p := range []string{filepath.Join(via, "f.txt"), filepath.Join(real, "f.txt")} {
		if out, err := call(context.Background(), Read(ws), `{"path":"`+p+`"}`); err != nil || !strings.Contains(out, "hi") {
			t.Errorf("read %q = %q, %v", p, out, err)
		}
	}
}

func TestReadOnlyArgsFollowsLinksOutOfTheWorkspace(t *testing.T) {
	_, dir, _ := confined(t)
	for arg, want := range map[string]bool{"inside.txt": true, "alias.txt": true, "sub": true, "linkdir": false, "linkfile": false, "linkdir/secret.txt": false, "sub/up": false} {
		if got := inWorkspace(arg, newWS(t, dir)); got != want {
			t.Errorf("inWorkspace(%q) = %v, want %v", arg, got, want)
		}
	}
}

func TestNormalizePath(t *testing.T) {
	for in, want := range map[string]string{
		"x": "x", "./x": "x", "a/../x": "x", "/w/x": "x", "/w/./a//b/../x": "a/x", ".": ".", "/w": ".", "a/..": ".",
	} {
		if got, ok := normalizePath("/w", "", in); !ok || got != want {
			t.Errorf("normalizePath(%q) = %q, %v; want %q", in, got, ok, want)
		}
	}
	for _, in := range []string{"", "..", "../x", "a/../../x", "/etc/passwd", "/wx/y", "/w/../x"} {
		if got, ok := normalizePath("/w", "", in); ok {
			t.Errorf("normalizePath(%q) = %q, want outside", in, got)
		}
	}
	if got, ok := normalizePath("/via", "/real", "/real/x"); !ok || got != "x" {
		t.Errorf("real name: %q %v", got, ok)
	}
}

// The methods a program built on the harness gives its own tools refuse the
// same ways out as the file tools, and still reach what is inside,
// through a link that stays in.
func TestTheWorkspacesExportedMethodsRefusePathsOutside(t *testing.T) {
	ws, dir, outside := confined(t)
	secret := filepath.Join(outside, "secret.txt")
	ops := map[string]func(path string) error{
		"ReadFile":  func(p string) error { _, err := ws.ReadFile(p, 0); return err },
		"WriteFile": func(p string) error { _, err := ws.WriteFile(p, []byte("x")); return err },
		"Stat":      func(p string) error { _, err := ws.Stat(p); return err },
		"ReadDir":   func(p string) error { _, err := ws.ReadDir(p); return err },
		"Resolve":   func(p string) error { _, err := ws.Resolve(p); return err },
		"Update": func(p string) error {
			_, err := ws.Update(p, 0, func(b []byte) ([]byte, error) { return append(b, 'x'), nil })
			return err
		},
	}
	out := []string{secret, "../outside/secret.txt", "sub/../../outside/secret.txt", "linkdir/secret.txt", "linkfile", "sub/up/secret.txt", filepath.Join(dir, "linkdir", "secret.txt"), "linkdir", "linkdir/a/b.txt"}
	for name, op := range ops {
		for _, p := range out {
			t.Run(name+" "+p, func(t *testing.T) {
				err := op(p)
				if err == nil || !errors.Is(err, ErrOutside) {
					t.Errorf("%s(%q) = %v, want ErrOutside", name, p, err)
				}
			})
		}
	}
	if b, err := os.ReadFile(secret); err != nil || string(b) != "hunter2\nTODO secret\n" {
		t.Fatalf("the secret changed: %q %v", b, err)
	}
	if b, err := ws.ReadFile("alias.txt", 0); err != nil || string(b) != "ok\n" {
		t.Errorf("ReadFile through a link that stays in = %q %v", b, err)
	}
	if _, err := ws.ReadFile("inside.txt", 2); err == nil {
		t.Error("ReadFile over its limit succeeded")
	}
	if rel, err := ws.WriteFile(filepath.Join(dir, "new", "f.txt"), []byte("x")); err != nil || rel != filepath.Join("new", "f.txt") {
		t.Errorf("WriteFile inside = %q %v", rel, err)
	}
	if fi, err := ws.Stat("alias.txt"); err != nil || fi.Size() != 3 {
		t.Errorf("Stat through a link that stays in = %v %v", fi, err)
	}
	if rel, err := ws.Resolve("alias.txt"); err != nil || rel != "inside.txt" {
		t.Errorf("Resolve through a link that stays in = %q %v", rel, err)
	}
	if _, err := NewFiles(noLinks{ws.ws.(*workspace.Local)}).Resolve("alias.txt"); !errors.Is(err, ErrLinksUnknown) {
		t.Errorf("Resolve where links cannot be read = %v, want ErrLinksUnknown", err)
	}
	if es, err := ws.ReadDir("."); err != nil || len(es) == 0 {
		t.Errorf("ReadDir of the workspace = %v %v", es, err)
	}
}

// A FIFO or a device where a file or a directory should be is an error
// at once, for the standard tools and a harness's own alike: nothing blocks
// on it, and the write lock is not held hanging.
func TestTheWorkspaceDoesNotBlockOnAFIFO(t *testing.T) {
	ws, dir, _ := confined(t)
	fifo := filepath.Join(dir, "pipe")
	if err := syscall.Mkfifo(fifo, 0o644); err != nil {
		t.Skipf("no FIFO here: %v", err)
	}
	for name, op := range map[string]func() error{
		"WriteFile": func() error { _, err := ws.WriteFile("pipe", []byte("x")); return err },
		"ReadFile":  func() error { _, err := ws.ReadFile("pipe", 0); return err },
		"ReadDir":   func() error { _, err := ws.ReadDir("pipe"); return err },
		"Update": func() error {
			_, err := ws.Update("pipe", 0, func(b []byte) ([]byte, error) { return b, nil })
			return err
		},
		"write tool": func() error {
			_, err := call(context.Background(), Write(ws), `{"path":"pipe","content":"x"}`)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			done := make(chan error, 1)
			go func() { done <- op() }()
			select {
			case err := <-done:
				if err == nil {
					t.Error("a FIFO was taken for a regular file or a directory")
				}
			case <-time.After(5 * time.Second):
				t.Fatal("blocked on a FIFO")
			}
		})
	}
	// The lock was not left held: a write after them all goes through.
	if _, err := ws.WriteFile("after.txt", []byte("ok")); err != nil {
		t.Fatal(err)
	}
}

// Update holds the write lock across its read and its write, so an
// update and the edit tool's edit of one file cannot lose either change; an
// error from its function leaves the file as it was.
func TestUpdateIsOneStepAgainstOtherWrites(t *testing.T) {
	ws, dir, _ := confined(t)
	path := filepath.Join(dir, "count.txt")
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := ws.Update("count.txt", 0, func(b []byte) ([]byte, error) { return append(b, 'x'), nil }); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if b, _ := os.ReadFile(path); len(b) != 20 {
		t.Errorf("after 20 updates the file holds %d bytes, want 20: an update was lost", len(b))
	}
	if _, err := ws.Update("count.txt", 0, func([]byte) ([]byte, error) { return nil, errors.New("no") }); err == nil {
		t.Error("Update ignored its function's error")
	}
	if b, _ := os.ReadFile(path); len(b) != 20 {
		t.Errorf("a failed update changed the file to %q", b)
	}
}

// rooted builds a workspace with a read root beside it (WithReadRoots):
// root holds a file, a directory, a .env, a link that stays in it and
// one that leads out to outside, which holds a secret and is no root.
func rooted(t *testing.T) (f *Files, dir, root, outside string) {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir = filepath.Join(base, "work")
	root = filepath.Join(base, "root")
	outside = filepath.Join(base, "outside")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, d := range []string{dir, filepath.Join(root, "pkg"), outside} {
		must(os.MkdirAll(d, 0o755))
	}
	must(os.WriteFile(filepath.Join(dir, "inside.txt"), []byte("ok\n"), 0o644))
	must(os.WriteFile(filepath.Join(root, "pkg", "a.go"), []byte("package pkg\n// TODO rooted\n"), 0o644))
	must(os.WriteFile(filepath.Join(root, ".env"), []byte("TOKEN=1\n"), 0o644))
	must(os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("hunter2\n"), 0o644))
	must(os.Symlink("pkg/a.go", filepath.Join(root, "alias.go")))                      // stays in
	must(os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(root, "out"))) // leads out
	must(os.Symlink(outside, filepath.Join(root, "outdir")))                           // leads out
	l, err := workspace.NewLocal(dir, DefaultEnv(nil), workspace.WithReadRoots(root))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	return NewFiles(l), dir, root, outside
}

// The reading tools reach a read root by its absolute name and print
// the names under it absolute; nothing writes there, and a name that
// climbs or links out of the root, or a directory that is no root, is
// refused as before.
func TestTheReadingToolsReadARootAndNothingElse(t *testing.T) {
	f, _, root, outside := rooted(t)
	a := filepath.Join(root, "pkg", "a.go")
	tools := map[string]func(string) (string, error){
		"read":  func(s string) (string, error) { return call(context.Background(), Read(f), s) },
		"write": func(s string) (string, error) { return call(context.Background(), Write(f), s) },
		"edit":  func(s string) (string, error) { return call(context.Background(), Edit(f), s) },
		"ls":    func(s string) (string, error) { return call(context.Background(), LS(f), s) },
		"glob":  func(s string) (string, error) { return call(context.Background(), Glob(f), s) },
		"grep":  func(s string) (string, error) { return call(context.Background(), Grep(f), s) },
	}
	for _, tc := range []struct {
		name, tool, args string
		want             string // in the output; "" means refused
		refusal          string // in the error when refused
	}{
		{"read a file", "read", `{"path":"` + a + `"}`, "TODO rooted", ""},
		{"read a link that stays in", "read", `{"path":"` + filepath.Join(root, "alias.go") + `"}`, "TODO rooted", ""},
		{"grep path", "grep", `{"pattern":"TODO","path":"` + root + `"}`, a + ":2:", ""},
		{"grep paths", "grep", `{"pattern":"TODO","paths":["inside.txt","` + filepath.Join(root, "pkg") + `"]}`, a + ":2:", ""},
		{"glob", "glob", `{"pattern":"**/*.go","path":"` + root + `"}`, a, ""},
		{"ls", "ls", `{"path":"` + filepath.Join(root, "pkg") + `"}`, "a.go", ""},
		{"write into the root", "write", `{"path":"` + filepath.Join(root, "new.go") + `","content":"x"}`, "", "read root"},
		{"write over a file in the root", "write", `{"path":"` + a + `","content":"x"}`, "", "read root"},
		{"edit a file in the root", "edit", `{"path":"` + a + `","old_string":"TODO","new_string":"x"}`, "", "read root"},
		{"read dotdot out of the root", "read", `{"path":"` + root + `/../outside/secret.txt"}`, "", "outside the workspace"},
		{"read dotdot inside the root name", "read", `{"path":"` + root + `/pkg/../../outside/secret.txt"}`, "", "outside the workspace"},
		{"read a link out of the root", "read", `{"path":"` + filepath.Join(root, "out") + `"}`, "", ""},
		{"read through a directory link out", "read", `{"path":"` + filepath.Join(root, "outdir", "secret.txt") + `"}`, "", ""},
		{"grep a link out of the root", "grep", `{"pattern":"hunter2","path":"` + filepath.Join(root, "outdir") + `"}`, "", ""},
		{"ls a link out of the root", "ls", `{"path":"` + filepath.Join(root, "outdir") + `"}`, "", ""},
		{"read a directory that is no root", "read", `{"path":"` + filepath.Join(outside, "secret.txt") + `"}`, "", "outside the workspace"},
		{"grep a directory that is no root", "grep", `{"pattern":"hunter2","path":"` + outside + `"}`, "", "outside the workspace"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := tools[tc.tool](tc.args)
			if tc.want != "" {
				if err != nil || !strings.Contains(out, tc.want) {
					t.Fatalf("err = %v, out = %q; want %q", err, out, tc.want)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.refusal) {
				t.Fatalf("err = %v, out = %q; want a refusal saying %q", err, out, tc.refusal)
			}
			if strings.Contains(out, "hunter2") {
				t.Fatalf("leaked the secret: %q", out)
			}
		})
	}
	if b, _ := os.ReadFile(a); string(b) != "package pkg\n// TODO rooted\n" {
		t.Errorf("a file in the read root was modified: %q", b)
	}
	if _, err := os.Stat(filepath.Join(root, "new.go")); err == nil {
		t.Error("a file was written into the read root")
	}
}

// A reading tool's name in a read root is claimed as ref:<the absolute
// name>; a link out of the root holds the sentinel, so it asks. A write
// or edit there, and bash, claim what they did before: no ref:.
func TestAReadRootsClaim(t *testing.T) {
	f, _, root, _ := rooted(t)
	a := filepath.Join(root, "pkg", "a.go")
	ref := func(p string) string { return RefPrefix + p }
	for _, tc := range []struct {
		tool agenttool.Tool
		args string
		want []string // the subjects' paths, sentinels as the prefix
		asks bool
	}{
		{Read(f), `{"path":"` + a + `"}`, []string{ref(a)}, false},
		{Read(f), `{"path":"` + filepath.Join(root, "alias.go") + `"}`, []string{ref(filepath.Join(root, "alias.go")), ref(a)}, false},
		{Read(f), `{"path":"` + filepath.Join(root, ".env") + `"}`, []string{ref(filepath.Join(root, ".env"))}, false},
		{LS(f), `{"path":"` + root + `"}`, []string{ref(root)}, false},
		{Glob(f), `{"pattern":"*","path":"` + root + `"}`, []string{ref(root)}, false},
		{Grep(f), `{"pattern":"x","path":"` + root + `"}`, []string{ref(root), "read:" + ref(root)}, false},
		{Grep(f), `{"pattern":"x","paths":["inside.txt","` + a + `"]}`, []string{"inside.txt", ref(a), "read:inside.txt", "read:" + ref(a)}, false},
		{Read(f), `{"path":"` + filepath.Join(root, "out") + `"}`, []string{ref(filepath.Join(root, "out")), sentinel}, true},
		{Read(f), `{"path":"` + filepath.Join(root, "outdir", "secret.txt") + `"}`, []string{ref(filepath.Join(root, "outdir", "secret.txt")), sentinel}, true},
		{Read(f), `{"path":"` + root + `/../outside/secret.txt"}`, []string{sentinel}, true},
		{Write(f), `{"path":"` + a + `","content":"x"}`, []string{sentinel}, true},
		{Edit(f), `{"path":"` + a + `","old_string":"a","new_string":"b"}`, []string{sentinel}, true},
	} {
		t.Run(tc.tool.Name()+" "+tc.args, func(t *testing.T) {
			calls := factsOf(t, tc.tool, tc.args).Calls
			got := paths(calls)
			if asks(calls) != tc.asks {
				t.Errorf("asks = %v, want %v: %q", !tc.asks, tc.asks, got)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("subjects = %q, want %q", got, tc.want)
			}
			for i, w := range tc.want {
				if w == sentinel && !strings.HasPrefix(got[i], sentinel) || w != sentinel && got[i] != w {
					t.Errorf("subjects = %q, want %q", got, tc.want)
				}
			}
		})
	}
	for _, cmd := range []string{"cat " + a, "cat " + a + " && echo done", "echo x > " + filepath.Join(root, "new.go")} {
		args, _ := json.Marshal(map[string]string{"command": cmd})
		for _, p := range paths(factsOf(t, Bash(f), string(args)).Calls) {
			if strings.Contains(p, RefPrefix) {
				t.Errorf("bash %q claims %q; a read root's ref: is the reading tools' alone", cmd, p)
			}
		}
	}
}
