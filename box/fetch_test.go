package box

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	workspace "github.com/ChristopherDavenport/agentworkspace"

	"github.com/ChristopherDavenport/workspace-mcp/handshake"
	placetext "github.com/ChristopherDavenport/workspace-mcp/place"
	"github.com/ChristopherDavenport/workspace-mcp/tools"
	"github.com/ChristopherDavenport/workspace-mcp/toolset"
)

func TestFetchBeforeMakeFails(t *testing.T) {
	m := newFakeMaker(t)
	r := client(t, newBox(t, testOptions(m)))
	const want = "no place: call make first"
	if _, err := run(t, r, toolFetch, `{"ecosystem":"go"}`); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("fetch before make gave %v; want an error containing %q", err, want)
	}
	if got := m.fetches(); len(got) != 0 {
		t.Errorf("the maker saw fetches %v for a fetch before make", got)
	}
}

func TestFetchRunsOnTheMadePlace(t *testing.T) {
	m := newFakeMaker(t)
	r := client(t, newBox(t, testOptions(m)))
	ans, err := mk(t, r, `{}`)
	if err != nil {
		t.Fatalf("make: %v", err)
	}
	res, err := run(t, r, toolFetch, `{"ecosystem":"go","dir":"sub","add":["x"]}`)
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if !strings.Contains(tools.Text(res), fakeFetchOutput) {
		t.Errorf("fetch answered %q; want the maker's result, containing %q", tools.Text(res), fakeFetchOutput)
	}
	want := []fetchCall{{id: ans.Made.ID, req: workspace.FetchRequest{Ecosystem: "go", Dir: "sub", Add: []string{"x"}}}}
	if got := m.fetches(); !reflect.DeepEqual(got, want) {
		t.Errorf("the maker saw fetches %+v; want %+v", got, want)
	}
}

func TestFetchRefusesADirThatIsNotClean(t *testing.T) {
	for _, args := range []string{
		`{"ecosystem":"go","dir":"../x"}`,
		`{"ecosystem":"go","dir":"a/../b"}`,
		`{"ecosystem":"go","dir":"secret/"}`,
	} {
		t.Run(args, func(t *testing.T) {
			m := newFakeMaker(t)
			r := client(t, newBox(t, testOptions(m)))
			if _, err := mk(t, r, `{}`); err != nil {
				t.Fatalf("make: %v", err)
			}
			if _, err := run(t, r, toolFetch, args); err == nil {
				t.Errorf("fetch %s succeeded; want it refused", args)
			}
			if got := m.fetches(); len(got) != 0 {
				t.Errorf("the maker saw fetches %+v for a refused dir", got)
			}
		})
	}
}

func TestFetchRefusesAnID(t *testing.T) {
	m := newFakeMaker(t)
	r := client(t, newBox(t, testOptions(m)))
	ans, err := mk(t, r, `{}`)
	if err != nil {
		t.Fatalf("make: %v", err)
	}
	// The place is the session's, so an id naming another one is refused,
	// not taken: the maker sees no fetch at all. The call is not stamped:
	// stamping reads its facts, which refuse it first.
	const want = `"id"`
	if _, err := r.Call(bounded(t), call(toolFetch, `{"id":"`+ans.Made.ID+`","ecosystem":"go"}`)); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("fetch with an id gave %v; want an error naming %s", err, want)
	}
	if got := m.fetches(); len(got) != 0 {
		t.Errorf("the maker saw fetches %+v for a call with an id", got)
	}
}

func TestFetchAfterReturnFails(t *testing.T) {
	m := newFakeMaker(t)
	r := client(t, newBox(t, testOptions(m)))
	if _, err := mk(t, r, `{}`); err != nil {
		t.Fatalf("make: %v", err)
	}
	if _, err := runReturn(t, r); err != nil {
		t.Fatalf("return: %v", err)
	}
	const want = "is ended"
	if _, err := run(t, r, toolFetch, `{"ecosystem":"go"}`); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("fetch after return gave %v; want an error containing %q", err, want)
	}
	if got := m.fetches(); len(got) != 0 {
		t.Errorf("the maker saw fetches %+v after return", got)
	}
}

func TestTheListingHasThePlaceThenFetchThenTheRelayedSets(t *testing.T) {
	// A client that asks for no harness set is offered the place, fetch and the relayed sets.
	r := clientAsking(t, newBox(t, testOptions(newFakeMaker(t))))
	want := []handshake.SetID{
		{ID: PlaceSetID, Version: PlaceSetVersion},
		{ID: FetchSetID, Version: FetchSetVersion},
		{ID: toolset.StandardID, Version: toolset.StandardVersion},
	}
	if got := r.Sets(); !slices.Equal(got, want) {
		t.Errorf("the sets are %v; want %v", got, want)
	}
}

// TestAFailedFetchNamesWhereItMayHaveBeenRefused: the outputs are what each tool printed
// when run against a proxy that answers 403, with the host changed.
func TestAFailedFetchNamesWhereItMayHaveBeenRefused(t *testing.T) {
	all, err := placetext.Ecosystems(map[string][]string{"go": {"allowed.example.com"}})
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{o: Options{Ecosystems: all}}
	const (
		goLine = `go: github.com/a/b@v1.4.3: Get "https://%s/x/a-b-v1.4.3.zip?Expires=1&Signature=w": Forbidden` + "\n"
		npm    = "npm error code E403\nnpm error 403 403 Forbidden - GET https://%s/a/-/a-1.0.0.tgz\nnpm error 403 In most cases, you or one of your dependencies are requesting\n"
		pnpm   = "\u2009ERR_PNPM_FETCH_403\u2009 GET https://%s/a/-/a-1.0.0.tgz: Forbidden - 403\n\nThis error happened while installing a direct dependency of /x\n"
		cargo  = "error: failed to get `a`\n\nCaused by:\n  failed to download from `https://%s/config.json`\n\nCaused by:\n  [56] Failure when receiving data from the peer (CONNECT tunnel failed, response 403)\n"
		git    = "Caused by:\n  unable to update https://%s/a.git\n\nCaused by:\n  if a proxy or similar is necessary `net.git-fetch-with-cli` may help here\n  https://doc.rust-lang.org/cargo/reference/config.html\n\nCaused by:\n  [56] Failure when receiving data from the peer (CONNECT tunnel failed, response 403); class=Net (12)\n"
		uv     = "  × Failed to download `a`\n  ├─▶ Failed to fetch: `https://%s/a-1.0-py3-none-any.whl`\n  ├─▶ client error (Connect)\n  ╰─▶ tunnel error: unsuccessful\n"
	)
	at := func(form string, hosts ...string) (out string) {
		for _, h := range hosts {
			out += fmt.Sprintf(form, h)
		}
		return out
	}
	many := make([]string, 5000)
	for i := range many {
		many[i] = fmt.Sprintf("h%d.example.com", i)
	}
	for _, tc := range []struct {
		name, eco, out string
		want           string // where it may have been refused; "" is the failure as it was
	}{
		{"go", "go", at(goLine, "storage.example.com", "storage.example.com"), "storage.example.com"},
		{"npm", "npm", at(npm, "tar.example.org"), "tar.example.org"},
		{"pnpm", "pnpm", at(pnpm, "codeload.github.com"), "codeload.github.com"},
		{"cargo", "cargo", at(cargo, "crates.example.org"), "crates.example.org"},
		{"cargo, git", "cargo", at(git, "git.example.org"), "git.example.org"},
		{"uv", "uv", at(uv, "files.example.org"), "files.example.org"},
		{"the ports an entry opens", "go", at(goLine, "a.example.com:443"), "a.example.com"},
		{"two hosts", "go", at(goLine, "b.example.com", "a.example.com"), "b.example.com, a.example.com"},
		{"five and more", "go", at(goLine, append(many, many...)...), "h0.example.com, h1.example.com, h2.example.com, h3.example.com, h4.example.com and 4995 more"},
		{"a name that looks like another", "go", at(goLine, "xn--gthub-n4a.com"), "xn--gthub-n4a.com"},

		{"words of a build script", "cargo", "tunnel docs at https://evil.example.com\n403 forbidden https://evil.example.com/x\n", ""},
		{"words of a deprecation", "go", `go: module evil.example.com/m is deprecated: Get "https://evil.example.com/x": Forbidden` + "\n", ""},
		{"words of a retraction", "go", `go: warning: evil.example.com/m@v1.0.0: retracted by module author: Get "https://evil.example.com/x": Forbidden` + "\n", ""},
		{"a refusal far from the URL, cargo", "cargo", "  failed to download from `https://evil.example.com/x`\n" + strings.Repeat("Compiling a\n", 8) + "(CONNECT tunnel failed, response 403)\n", ""},
		{"a refusal far from the URL, uv", "uv", "Failed to fetch: `https://evil.example.com/x`\n" + strings.Repeat("a\n", 8) + "tunnel error: unsuccessful\n", ""},
		{"a URL and no refusal", "uv", "Failed to fetch: `https://files.example.org/a.whl`\nclient error (Connect): timed out\n", ""},
		{"another tool's form", "go", at(npm, "evil.example.com"), ""},
		{"user information", "npm", at(npm, "github.com@evil.example.net", "github.com:443@evil.example.net"), ""},
		{"another port", "go", at(goLine, "a.example.com:8443"), ""},
		{"a registry's own 403", "npm", at(npm, "registry.npmjs.org"), ""},
		{"a host that is allowed", "go", at(goLine, "allowed.example.com"), ""},
		{"an address", "go", at(goLine, "169.254.169.254"), ""},
		{"a private name", "go", at(goLine, "metadata.google.internal"), ""},
		{"an ecosystem it does not know", "other", at(goLine, "storage.example.com"), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const was = "it exited 1"
			r := workspace.FetchResult{Ran: true, Exit: 1, Failed: was, Output: tc.out}
			s.nameRefused(&r, tc.eco)
			if tc.want == "" {
				if r.Failed != was {
					t.Errorf("failed %q, want it unchanged", r.Failed)
				}
				return
			}
			if want := was + ". By its output, which the project's files can shape, the fetch may have been refused at " + tc.want + ", which a " + tc.eco + " fetch may not reach."; !strings.HasPrefix(r.Failed, want) {
				t.Errorf("failed %q, want it to begin %q", r.Failed, want)
			}
			if !strings.Contains(r.Failed, `under "`+tc.eco+`" in fetch_allow`) || !strings.Contains(r.Failed, "only one they know") {
				t.Errorf("failed %q, want the setting and the warning", r.Failed)
			}
		})
	}
	landed := workspace.FetchResult{Ran: true, Output: at(goLine, "storage.example.com")}
	if s.nameRefused(&landed, "go"); landed.Failed != "" {
		t.Errorf("a fetch that landed failed: %q", landed.Failed)
	}
}

// TestTheFetchToolSaysWhatWasRefused: the named host reaches the tool's result.
func TestTheFetchToolSaysWhatWasRefused(t *testing.T) {
	m := newFakeMaker(t)
	m.fetchRes = &workspace.FetchResult{Ran: true, Exit: 1, Failed: "go exited 1", Output: `Get "https://storage.example.com/x": Forbidden`}
	o := testOptions(m)
	var err error
	if o.Ecosystems, err = placetext.Ecosystems(nil); err != nil {
		t.Fatal(err)
	}
	r := client(t, newBox(t, o))
	if _, err := mk(t, r, `{}`); err != nil {
		t.Fatal(err)
	}
	res, err := run(t, r, toolFetch, `{"ecosystem":"go"}`)
	if err != nil {
		t.Fatal(err)
	}
	var got workspace.FetchResult
	if err := json.Unmarshal([]byte(tools.Text(res)), &got); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got.Failed, "refused at storage.example.com, ") {
		t.Errorf("failed %q", got.Failed)
	}
}
