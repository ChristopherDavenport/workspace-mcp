package tools

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ChristopherDavenport/agenttool"
	workspace "github.com/ChristopherDavenport/agentworkspace"
)

// followWorkspace builds a workspace with links into two directories beside
// it: shared, which the workspace follows (WithFollowLinks), and
// elsewhere, which it does not. shared holds a link back into the
// workspace and one out to elsewhere.
func followWorkspace(t *testing.T) (f *Files, dir, shared, elsewhere string) {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dir = filepath.Join(base, "work")
	shared = filepath.Join(base, "shared")
	elsewhere = filepath.Join(base, "elsewhere")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, d := range []string{dir, filepath.Join(shared, "lib"), elsewhere} {
		must(os.MkdirAll(d, 0o755))
	}
	must(os.WriteFile(filepath.Join(dir, ".env"), []byte("SECRET=1\n"), 0o644))
	must(os.WriteFile(filepath.Join(shared, "lib", "a.txt"), []byte("shared a\n"), 0o644))
	must(os.WriteFile(filepath.Join(elsewhere, "secret.txt"), []byte("hunter2\n"), 0o644))
	must(os.Symlink(shared, filepath.Join(dir, "shared")))                      // absolute, followed
	must(os.Symlink("../shared/lib", filepath.Join(dir, "rel")))                // relative, followed
	must(os.Symlink(elsewhere, filepath.Join(dir, "out")))                      // absolute, not followed
	must(os.Symlink(filepath.Join(dir, ".env"), filepath.Join(shared, "back"))) // from shared back in
	must(os.Symlink(elsewhere, filepath.Join(shared, "away")))                  // from shared out
	must(os.Symlink("../../elsewhere", filepath.Join(shared, "lib", "up")))     // from shared out, relative
	l, err := workspace.NewLocal(dir, DefaultEnv(nil), workspace.WithFollowLinks(shared))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	return NewFiles(l), dir, shared, elsewhere
}

// paths are the path arguments of a claim's calls, each with its tool
// when it names one.
func paths(calls []agenttool.FactCall) []string {
	var out []string
	for _, c := range calls {
		var m map[string]string
		_ = json.Unmarshal(c.Args, &m)
		p := m["path"]
		if p == "" {
			p = m["command"]
		}
		if c.Tool != "" {
			p = c.Tool + ":" + p
		}
		out = append(out, p)
	}
	return out
}

// asks reports whether a claim's calls hold a subject no rule names: a
// sentinel path, or a call of a tool no rule names.
func asks(calls []agenttool.FactCall) bool {
	for _, p := range paths(calls) {
		if strings.HasPrefix(p, sentinel) || strings.HasPrefix(p, LinksUnknown+":") {
			return true
		}
	}
	return false
}

// A file tool's path through a link that leads out of the workspace,
// into no followed directory, asks: its claim holds the sentinel. One
// through a followed link is the name in the workspace, which the
// workspace's rules decide, and a link from there back in names where
// it leads, as a link inside does.
func TestAFileToolsClaimThroughALink(t *testing.T) {
	f, _, _, _ := followWorkspace(t)
	for _, tc := range []struct {
		tool agenttool.Tool
		args string
		want []string // the subjects' paths, sentinels as the prefix
		asks bool
	}{
		{Read(f), `{"path":"out/secret.txt"}`, []string{"out/secret.txt", sentinel}, true},
		{Write(f), `{"path":"out/new.txt","content":"x"}`, []string{"out/new.txt", sentinel}, true},
		{Edit(f), `{"path":"out/secret.txt","old_string":"a","new_string":"b"}`, []string{"out/secret.txt", sentinel}, true},
		{LS(f), `{"path":"out"}`, []string{"out", sentinel}, true},
		{Read(f), `{"path":"shared/away/secret.txt"}`, []string{"shared/away/secret.txt", sentinel}, true},
		{Read(f), `{"path":"rel/up/secret.txt"}`, []string{"rel/up/secret.txt", sentinel}, true},
		// A file tool's name is cleaned before anything, so the tool
		// acts on the workspace's elsewhere/secret.txt, and that is
		// what the claim names (normalizePath).
		{Read(f), `{"path":"shared/lib/../../elsewhere/secret.txt"}`, []string{"elsewhere/secret.txt"}, false},
		{Read(f), `{"path":"shared/lib/a.txt"}`, []string{"shared/lib/a.txt"}, false},
		{Read(f), `{"path":"rel/a.txt"}`, []string{"rel/a.txt"}, false},
		{Write(f), `{"path":"shared/lib/new/b.txt","content":"x"}`, []string{"shared/lib/new/b.txt"}, false},
		{Edit(f), `{"path":"rel/a.txt","old_string":"a","new_string":"b"}`, []string{"rel/a.txt"}, false},
		{Read(f), `{"path":"shared/back"}`, []string{"shared/back", ".env"}, false},
		{Read(f), `{"path":"shared/back"}`, []string{"shared/back", ".env"}, false},
	} {
		t.Run(tc.tool.Name()+" "+tc.args, func(t *testing.T) {
			got := paths(factsOf(t, tc.tool, tc.args).Calls)
			if asks(factsOf(t, tc.tool, tc.args).Calls) != tc.asks {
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
}

// Without WithFollowLinks the same links lead out: every one asks.
func TestALinkIntoAnUnfollowedDirectoryAsks(t *testing.T) {
	_, dir, _, _ := followWorkspace(t)
	f := newWS(t, dir)
	for _, args := range []string{`{"path":"shared/lib/a.txt"}`, `{"path":"rel/a.txt"}`, `{"path":"out/secret.txt"}`} {
		if calls := factsOf(t, Read(f), args).Calls; !asks(calls) {
			t.Errorf("read %s does not ask: %q", args, paths(calls))
		}
	}
}

// The file tools act through a followed link: read, write, edit, ls,
// glob and grep, and a write's new directories land in the followed
// directory. Through a link that is not followed they are refused.
func TestTheFileToolsActThroughAFollowedLink(t *testing.T) {
	f, _, shared, elsewhere := followWorkspace(t)
	ctx := t.Context()
	if out, err := call(ctx, Read(f), `{"path":"rel/a.txt"}`); err != nil || !strings.Contains(out, "shared a") {
		t.Errorf("read = %q, %v", out, err)
	}
	if _, err := call(ctx, Write(f), `{"path":"shared/lib/new/b.txt","content":"bee\n"}`); err != nil {
		t.Errorf("write: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(shared, "lib", "new", "b.txt")); string(b) != "bee\n" {
		t.Errorf("written = %q", b)
	}
	if _, err := call(ctx, Edit(f), `{"path":"rel/a.txt","old_string":"shared a","new_string":"edited"}`); err != nil {
		t.Errorf("edit: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(shared, "lib", "a.txt")); string(b) != "edited\n" {
		t.Errorf("edited = %q", b)
	}
	if out, err := call(ctx, LS(f), `{"path":"rel"}`); err != nil || !strings.Contains(out, "a.txt") {
		t.Errorf("ls = %q, %v", out, err)
	}
	if out, err := call(ctx, Grep(f), `{"pattern":"edited","path":"rel"}`); err != nil || !strings.Contains(out, "a.txt") {
		t.Errorf("grep = %q, %v", out, err)
	}
	if out, err := call(ctx, Glob(f), `{"pattern":"**/*.txt","path":"shared"}`); err != nil || !strings.Contains(out, "a.txt") {
		t.Errorf("glob = %q, %v", out, err)
	}
	for _, args := range []string{`{"path":"out/secret.txt"}`, `{"path":"shared/away/secret.txt"}`, `{"path":"rel/up/secret.txt"}`} {
		if out, err := call(ctx, Read(f), args); err == nil || strings.Contains(out, "hunter2") {
			t.Errorf("read %s = %q, %v: want a refusal", args, out, err)
		}
	}
	if _, err := call(ctx, Write(f), `{"path":"out/new.txt","content":"x"}`); err == nil {
		t.Error("a write through a link out that is not followed ran")
	}
	if es, _ := os.ReadDir(elsewhere); len(es) != 1 {
		t.Errorf("elsewhere changed: %v", es)
	}
}

// A bash redirect through a followed link is a write of its name in the
// workspace, which asks only as such a write does; through a link out
// that is not followed it asks with the sentinel.
func TestABashRedirectThroughALink(t *testing.T) {
	f, _, _, _ := followWorkspace(t)
	bash := Bash(f)
	for _, tc := range []struct {
		line string
		out  bool // a subject says a link leads out
	}{
		{"echo hi > shared/lib/x.txt", false},
		{"echo hi > rel/x.txt", false},
		{"cd rel && echo hi > x.txt", false},
		{"echo hi > out/x.txt", true},
		{"echo hi > shared/away/x.txt", true},
		{"cd rel && echo hi > up/x.txt", true},
	} {
		t.Run(tc.line, func(t *testing.T) {
			calls := factsOf(t, bash, `{"command":"`+tc.line+`"}`).Calls
			var texts []string
			for _, c := range calls {
				texts = append(texts, c.Text)
			}
			got := slices.ContainsFunc(texts, func(s string) bool { return strings.Contains(s, "leads out of the workspace") })
			if got != tc.out {
				t.Errorf("leads out = %v, want %v: %q", got, tc.out, texts)
			}
		})
	}
}

// A search from above a followed link enters it, once, and names what is there
// by the link; not a link that is not followed, nor one of a name it skips.
func TestASearchEntersAFollowedLink(t *testing.T) {
	f, dir, shared, _ := followWorkspace(t)
	if err := os.Symlink(dir, filepath.Join(shared, "lib", "loop")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(shared, filepath.Join(dir, "vendor")); err != nil {
		t.Fatal(err)
	}
	const want = "rel/a.txt\nshared/lib/a.txt"
	for _, tc := range []struct {
		tool       agenttool.Tool
		args, want string
	}{
		{Glob(f), `{"pattern":"**/*.txt"}`, want},
		{Glob(f), `{"pattern":"shared/lib/*"}`, "shared/lib/a.txt"},
		{Grep(f), `{"pattern":"shared a|hunter2","output_mode":"files"}`, want},
		{Grep(f), `{"pattern":"SECRET","output_mode":"files"}`, ".env\nshared/back"},
	} {
		if out, err := call(t.Context(), tc.tool, tc.args); err != nil || out != tc.want {
			t.Errorf("%s %s = %q, %v; want %q", tc.tool.Name(), tc.args, out, err, tc.want)
		}
	}
	unfollowed := newWS(t, dir)
	if out, err := call(t.Context(), Glob(unfollowed), `{"pattern":"**/*.txt"}`); err != nil || out != "(no files match)" {
		t.Errorf("not followed: %q, %v", out, err)
	}
}
