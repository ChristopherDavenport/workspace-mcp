package box

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ChristopherDavenport/agentecosystem/lsp"
	workspace "github.com/ChristopherDavenport/agentworkspace"

	"github.com/ChristopherDavenport/workspace-mcp/connect"
	"github.com/ChristopherDavenport/workspace-mcp/language"
	"github.com/ChristopherDavenport/workspace-mcp/offer"
	"github.com/ChristopherDavenport/workspace-mcp/tools"
	"github.com/ChristopherDavenport/workspace-mcp/toolset"
)

// languageMaker is a fake maker whose place's offering serves the standard set
// and, when withLanguage, the language set over the place's directory.
func languageMaker(t *testing.T, withLanguage bool) (*fakeMaker, Options) {
	t.Helper()
	dir, ws := localDir(t)
	return languageMakerOver(t, dir, ws, language.Options{Enabled: []string{"go"}}, withLanguage)
}

// languageMakerOver is languageMaker over dir and ws, the place's language set
// made with place.
func languageMakerOver(t *testing.T, dir string, ws workspace.Workspace, place language.Options, withLanguage bool) (*fakeMaker, Options) {
	t.Helper()
	sets := []toolset.Builder{toolset.Standard()}
	// What the place's own program serves as the made part of its statement, as serve
	// does: its language notes.
	var made *workspace.Place
	if withLanguage {
		prov, err := language.New(place)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { prov.Close() })
		sets = append(sets, prov.Builder())
		made = &workspace.Place{Notes: prov.Notes(context.Background(), ws)}
	}
	inner, err := offer.NewServer(offer.ServeOptions{Name: "place", Version: "test", Processes: true, Place: made},
		toolset.Env{Workspace: ws, Files: tools.NewFiles(ws)}, sets...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { inner.Close() })
	m := &fakeMaker{dir: dir, inner: inner}
	o := testOptions(m)
	// The box relays what the place is configured to serve.
	prov, err := language.New(language.Options{Enabled: []string{"go"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { prov.Close() })
	o.Sets = []toolset.Builder{toolset.Standard(), prov.Builder()}
	o.Language = Language{Servers: []string{"go"}}
	o.Offer = func(workspace.Made) []string { return []string{"offer", "serve"} }
	return m, o
}

func TestTheLanguageSetIsRelayedFromThePlaceWithParity(t *testing.T) {
	m, o := languageMaker(t, true)
	r := client(t, newBox(t, o))
	var ids []string
	for _, s := range r.Sets() {
		ids = append(ids, s.ID)
	}
	if got := strings.Join(ids, " "); !strings.Contains(got, language.ID) {
		t.Fatalf("the box lists the sets %s; want the language set among them", got)
	}
	if _, err := mk(t, r, `{}`); err != nil {
		t.Fatalf("make: %v", err)
	}
	text, isErr := callText(t, r, "language_server", `{"action":"status"}`)
	if isErr || !strings.Contains(text, "no language server is configured") {
		t.Errorf("language_server status through the box: %q, %v", text, isErr)
	}
	// A place's statement says what a server does.
	// The statement carries the notes the place's own program serves: the box merges
	// only what the place observed, so they come as the place's own word (declared), not made.
	p, err := r.Place(bounded(t))
	if err != nil || p == nil {
		t.Fatalf("place: %+v, %v", p, err)
	}
	var texts []string
	for _, n := range p.Notes {
		texts = append(texts, n.Text)
		if strings.Contains(n.Text, "runs the project's code") && n.Source != workspace.SourceDeclared {
			t.Errorf("the place's note %q is %s; want declared", n.Text, n.Source)
		}
	}
	joined := strings.Join(texts, "\n")
	for _, want := range []string{"a language server runs the project's code", "nothing starts one but a query or language_server start", "diagnostics are read with the diagnostics tool", "enforced only by the container"} {
		if !strings.Contains(joined, want) {
			t.Errorf("the statement lacks %q: %v", want, texts)
		}
	}
	_ = m
}

func TestAPlaceWhoseProgramServesNoLanguageToolsDoesNotFailTheMake(t *testing.T) {
	_, o := languageMaker(t, false)
	r := client(t, newBox(t, o))
	if _, err := mk(t, r, `{}`); err != nil {
		t.Fatalf("make with an older program: %v", err)
	}
	text, isErr := callUnstamped(t, r, "language_server", `{"action":"status"}`)
	if !isErr || !strings.Contains(text, "not available in this place") {
		t.Errorf("a language tool in a place that cannot serve it: %q, %v", text, isErr)
	}
	for tool, args := range map[string]string{
		"language_server": `{"action":"status"}`,
		"definition":      `{"file":"a.go","line":1,"column":1}`,
		"references":      `{"file":"a.go","line":1,"column":1}`,
		"hover":           `{"file":"a.go","line":1,"column":1}`,
		"symbols":         `{"query":"x"}`,
		"rename":          `{"file":"a.go","line":1,"column":1,"new_name":"y"}`,
		"diagnostics":     `{}`,
	} {
		if text, isErr := callUnstamped(t, r, tool, args); !isErr || !strings.Contains(text, "not available in this place") {
			t.Errorf("%s: %q, %v", tool, text, isErr)
		}
	}
	// The standard tools work.
	if _, err := run(t, r, "write", `{"path":"x.txt","content":"x"}`); err != nil {
		t.Errorf("write: %v", err)
	}
	p, err := r.Place(bounded(t))
	if err != nil || p == nil {
		t.Fatalf("place: %+v, %v", p, err)
	}
	var texts []string
	for _, n := range p.Notes {
		texts = append(texts, n.Text)
	}
	if !strings.Contains(strings.Join(texts, "\n"), "language servers are configured but not offered") {
		t.Errorf("the statement does not say so: %v", texts)
	}
}

func TestAPlaceThatServesTheLanguageSetWhenNoneIsConfiguredIsStillAMismatch(t *testing.T) {
	_, o := languageMaker(t, true)
	o.Language = Language{}
	o.Sets = []toolset.Builder{toolset.Standard()}
	r := client(t, newBox(t, o))
	if _, err := mk(t, r, `{}`); err == nil {
		t.Error("a place serving a set the box does not relay was accepted")
	}
}

// The stamp of a claim's rewrite reaches the place through the relay, and a call
// without it starts nothing there. The place's policy refuses every start, so a
// start the stamp lets through is one the policy was asked about.
func TestTheStampOfAStartCrossesTheRelay(t *testing.T) {
	dir, ws := localDir(t)
	for name, text := range map[string]string{"go.mod": "module a\n", "a.go": "package a\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	var asked atomic.Int32
	_, o := languageMakerOver(t, dir, ws, language.Options{Enabled: []string{"go"}, AllowStart: func(context.Context, lsp.Pair) error {
		asked.Add(1)
		return errors.New("refused by the test")
	}}, true)
	r := client(t, newBox(t, o))
	if _, err := mk(t, r, `{}`); err != nil {
		t.Fatalf("make: %v", err)
	}
	const q = `{"file":"a.go","line":1,"column":1}`
	res, err := r.Call(bounded(t), call("hover", q))
	text := tools.Text(res)
	// The box claims nothing itself: a client that never claimed is a plain one.
	if err != nil || !strings.Contains(text, "refused by the test") || asked.Load() != 1 {
		t.Fatalf("a plain call: %q, %v, asked %d", text, err, asked.Load())
	}
	if text, isErr := callText(t, r, "language_server", `{"action":"start","ecosystem":"go"}`); isErr || !strings.Contains(text, "refused by the test") || asked.Load() != 2 {
		t.Errorf("a stamped start: %q, %v, asked %d", text, isErr, asked.Load())
	}
	res, err = r.Call(bounded(t), call("language_server", `{"action":"start","ecosystem":"go"}`))
	if text := tools.Text(res); err != nil || !strings.Contains(text, "this call came without its stamp") || asked.Load() != 2 {
		t.Errorf("an unstamped start after a claim: %q, %v, asked %d", text, err, asked.Load())
	}
}

// callText calls tool and answers its text and whether it was an error.
func callText(t *testing.T, r *connect.Remote, tool, args string) (string, bool) {
	t.Helper()
	res, err := run(t, r, tool, args)
	if err != nil {
		return err.Error(), true
	}
	return tools.Text(res), false
}

// callUnstamped calls tool with no stamp, for a tool whose claim is itself refused.
func callUnstamped(t *testing.T, r *connect.Remote, tool, args string) (string, bool) {
	t.Helper()
	res, err := r.Call(bounded(t), call(tool, args))
	if err != nil {
		return err.Error(), true
	}
	return tools.Text(res), false
}

// The notes taken from the place's own program are capped, and the box says in its
// own word that more were left out.
func TestTheNotesOfThePlacesProgramAreCapped(t *testing.T) {
	dir, ws := localDir(t)
	var notes []workspace.Note
	for i := 0; i < 20; i++ {
		notes = append(notes, workspace.Note{Source: workspace.SourceMade, Text: fmt.Sprintf("note %02d of the place", i)})
	}
	inner, err := offer.NewServer(offer.ServeOptions{Name: "place", Version: "test", Processes: true, Place: &workspace.Place{Notes: notes}},
		toolset.Env{Workspace: ws, Files: tools.NewFiles(ws)}, toolset.Standard())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { inner.Close() })
	m := &fakeMaker{dir: dir, inner: inner}
	r := client(t, newBox(t, testOptions(m)))
	if _, err := mk(t, r, `{}`); err != nil {
		t.Fatal(err)
	}
	p, err := r.Place(bounded(t))
	if err != nil || p == nil {
		t.Fatalf("place: %+v, %v", p, err)
	}
	var placeNotes, ours int
	for _, n := range p.Notes {
		switch {
		case strings.HasPrefix(n.Text, "note "):
			placeNotes++
		case strings.Contains(n.Text, "4 more notes than the 16"):
			ours++
			if n.Source != workspace.SourceMade {
				t.Errorf("the box's note is %s", n.Source)
			}
		}
	}
	if placeNotes != 16 || ours != 1 {
		t.Errorf("%d notes of the place and %d of the box's own: %v", placeNotes, ours, p.Notes)
	}
	// Few enough notes are all kept, with no note of ours.
	few := newFewNotes(t)
	if strings.Contains(few, "left out") {
		t.Errorf("a statement with few notes says some were left out: %s", few)
	}
}

func newFewNotes(t *testing.T) string {
	t.Helper()
	m, o := languageMaker(t, true)
	_ = m
	r := client(t, newBox(t, o))
	if _, err := mk(t, r, `{}`); err != nil {
		t.Fatal(err)
	}
	p, err := r.Place(bounded(t))
	if err != nil || p == nil {
		t.Fatal(err)
	}
	var texts []string
	for _, n := range p.Notes {
		texts = append(texts, n.Text)
	}
	return strings.Join(texts, "\n")
}

// Options.Language is applied whole by NewServer: the set among the relayed ones, and the
// flags in the argv of the place's program; a harness that already did either is not
// doubled.
func TestLanguageOptionsAreAppliedWhole(t *testing.T) {
	m := newFakeMaker(t)
	o := testOptions(m)
	o.Offer = func(workspace.Made) []string { return []string{"offer", "serve", "--dir", "/x"} }
	o.Language = Language{Servers: []string{"go", "rust"}, Max: 2}
	srv := newBox(t, o)
	var ids []string
	for _, s := range srv.rel.sets {
		ids = append(ids, s.ID)
	}
	if !strings.Contains(strings.Join(ids, " "), language.ID) {
		t.Errorf("the relay's sets are %v; want the language set added", ids)
	}
	argv := strings.Join(srv.o.Offer(workspace.Made{}), " ")
	if argv != "offer serve --language-servers go,rust --language-servers-max 2 --dir /x" {
		t.Errorf("the place's program is run as %q", argv)
	}
	// Sets that hold the set, and an argv that has the flag: nothing is added twice.
	prov, err := language.New(language.Options{Enabled: []string{"go"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { prov.Close() })
	o2 := testOptions(m)
	o2.Sets = []toolset.Builder{toolset.Standard(), prov.Builder()}
	o2.Offer = func(workspace.Made) []string { return []string{"offer", "serve", "--language-servers=go"} }
	o2.Language = Language{Servers: []string{"go"}}
	srv2 := newBox(t, o2)
	count := 0
	for _, s := range srv2.rel.sets {
		if s.ID == language.ID {
			count++
		}
	}
	if got := srv2.o.Offer(workspace.Made{}); count != 1 || len(got) != 3 {
		t.Errorf("the language set %d times, argv %v", count, got)
	}
	if srv2.langProv != nil {
		t.Error("the box made a provider of its own for a set the harness gave")
	}
}

// A flag is found exactly: --language-servers-max is not --language-servers.
func TestHasFlagIsExact(t *testing.T) {
	for _, tc := range []struct {
		argv []string
		name string
		want bool
	}{
		{[]string{"serve", "--language-servers", "go"}, "language-servers", true},
		{[]string{"serve", "--language-servers=go"}, "language-servers", true},
		{[]string{"serve", "-language-servers", "go"}, "language-servers", true},
		{[]string{"serve", "-language-servers=go"}, "language-servers", true},
		{[]string{"serve", "--language-servers-max", "2"}, "language-servers", false},
		{[]string{"serve", "--language-servers-max=2"}, "language-servers", false},
		{[]string{"serve", "-language-servers-max=2"}, "language-servers", false},
		{[]string{"serve", "--language-servers-max", "2"}, "language-servers-max", true},
		{[]string{"serve", "--language-serversX"}, "language-servers", false},
		{[]string{"serve", "go"}, "language-servers", false},
		{nil, "language-servers", false},
	} {
		if got := hasFlag(tc.argv, tc.name); got != tc.want {
			t.Errorf("hasFlag(%v, %q) = %v; want %v", tc.argv, tc.name, got, tc.want)
		}
	}
}

// The flags go right after the serve word, each added only when it is missing, and an
// argv with no serve word is refused when the server is made.
func TestLanguageFlagsGoAfterTheServeWord(t *testing.T) {
	for _, tc := range []struct {
		name string
		argv []string
		max  int
		want string
	}{
		{"neither", []string{"p", "serve", "--dir", "/x"}, 3, "p serve --language-servers go --language-servers-max 3 --dir /x"},
		{"servers there", []string{"p", "serve", "--language-servers=go", "--dir", "/x"}, 3, "p serve --language-servers-max 3 --language-servers=go --dir /x"},
		{"max there, not servers", []string{"p", "serve", "--language-servers-max=3"}, 3, "p serve --language-servers go --language-servers-max=3"},
		{"both there", []string{"p", "serve", "-language-servers", "go", "-language-servers-max", "3"}, 3, "p serve -language-servers go -language-servers-max 3"},
		{"no cap asked", []string{"p", "serve", "--", "cmd"}, 0, "p serve --language-servers go -- cmd"},
		{"words before serve", []string{"dax", "workspace-mcp", "serve"}, 0, "dax workspace-mcp serve --language-servers go"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := testOptions(newFakeMaker(t))
			o.Offer = func(workspace.Made) []string { return tc.argv }
			o.Language = Language{Servers: []string{"go"}, Max: tc.max}
			srv := newBox(t, o)
			if got := strings.Join(srv.o.Offer(workspace.Made{}), " "); got != tc.want {
				t.Errorf("argv = %q; want %q", got, tc.want)
			}
		})
	}
	o := testOptions(newFakeMaker(t))
	o.Offer = func(workspace.Made) []string { return []string{"offer", "--dir", "/x"} }
	o.Language = Language{Servers: []string{"go"}}
	if _, err := NewServer(o); err == nil || !strings.Contains(err.Error(), "no serve word") {
		t.Errorf("an argv with no serve word: %v", err)
	}
}
