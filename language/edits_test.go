package language

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agentecosystem/lsp"
	"github.com/ChristopherDavenport/agenttool"

	"github.com/ChristopherDavenport/workspace-mcp/connect"
	"github.com/ChristopherDavenport/workspace-mcp/tools"
)

const told = "errors the language server did not have when it was last looked at"

// patient makes edits wait as long as a busy machine takes, until what it gives is called.
func patient(t *testing.T, o *Options) (hasty func()) {
	edit, first := editWithin, firstWithin
	editWithin, firstWithin, o.LSP.SettleTimeout = asideWithin, asideWithin, asideWithin
	hasty = func() { editWithin, firstWithin = edit, first }
	t.Cleanup(hasty)
	return hasty
}

func TestAnEditEndsWithTheErrorsItMade(t *testing.T) {
	var hasty func()
	k := newKitFiles(t, map[string]string{"a.go": aGo, "old.go": "package a\nBAD\n"}, func(o *Options) { hasty = patient(t, o) })
	// No server runs: nothing is said, and none is started.
	if text := k.must("write", `{"path":"b.go","content":"package a\nBAD line\n"}`); strings.Contains(text, "bad thing") {
		t.Errorf("a write with no server: %q", text)
	}
	if st := k.must("language_server", `{"action":"status"}`); !hasLine(st, "go dir=. state=off starts=0") {
		t.Fatalf("a write started a server: %s", st)
	}
	k.must("hover", `{"file":"a.go","line":2,"column":6}`)
	for _, f := range []string{"old.go", "b.go"} { // gopls judges a file without being shown it
		k.must("diagnostics", `{"file":"`+f+`"}`)
	}

	// b.go's own error stood before, and moves; there is one more, and of two that
	// say the same the later is told.
	text := k.must("edit", `{"path":"b.go","old_string":"package a","new_string":"package a\n\n// BAD"}`)
	if !strings.Contains(text, "\n"+told) || !strings.HasSuffix(text, ":\nb.go:4:1: bad thing") || strings.Count(text, "bad thing") != 1 {
		t.Errorf("an edit that adds an error: %q", text)
	}
	// Told once: an edit that adds none ends as it always did.
	if text := k.must("edit", `{"path":"b.go","old_string":"// BAD","new_string":"// still BAD"}`); strings.Contains(text, "bad thing") {
		t.Errorf("an edit that adds no error: %q", text)
	}
	// What it breaks elsewhere comes after what it breaks here.
	text = k.must("write", `{"path":"c.go","content":"package a\nBREAKS a.go\nBAD\n"}`)
	if here, there := strings.Index(text, "c.go:3:1: bad thing"), strings.Index(text, "a.go:1:1: broken by another file"); here < 0 || there < here {
		t.Errorf("a write that breaks another file: %q", text)
	}
	// An edit that fails is that alone.
	if text, isErr := k.do("edit", `{"path":"c.go","old_string":"none such","new_string":"x"}`); !isErr || strings.Contains(text, told) {
		t.Errorf("an edit that fails: %q", text)
	}
	// A file no server covers, and one the server does not answer for in time.
	if text := k.must("write", `{"path":"n.txt","content":"BAD\n"}`); strings.Contains(text, told) {
		t.Errorf("a file of no server: %q", text)
	}
	hasty()
	if text := k.must("write", `{"path":"slow.go","content":"package a\nSLOW BAD\n"}`); strings.Contains(text, told) {
		t.Errorf("a server that does not settle: %q", text)
	}
	if st := k.must("language_server", `{"action":"status"}`); !hasLine(st, "go dir=. state=ready starts=1") || !hasLine(st, "rust dir=. state=off starts=0") {
		t.Errorf("status: %s", st)
	}
}

func TestTheNewErrorsAreBounded(t *testing.T) {
	of := func(l ...lsp.Diagnostic) *standing {
		for i := range l {
			l[i].Severity = "error"
		}
		return (&toolkit{p: &Provider{}}).standingOf(lsp.DiagnosticsResult{Diagnostics: l})
	}
	var errs []lsp.Diagnostic
	for i := range 25 {
		errs = append(errs, lsp.Diagnostic{File: "a/b.go", Line: i + 1, Column: 1, Message: fmt.Sprintf("undefined: x%d", i)})
	}
	text := newErrorText("a/b.go", of(errs[:3]...), of(errs...))
	if strings.Contains(text, "x2\n") || strings.Count(text, "undefined") != maxNewErrors || !strings.HasSuffix(text, "\n12 more: diagnostics lists them") {
		t.Errorf("many: %s", text)
	}
	for i := range errs {
		errs[i].Message += strings.Repeat("y", 400)
	}
	if text := newErrorText("a/b.go", of(), of(errs...)); len(text) > maxNewBytes+60 {
		t.Errorf("long: %d bytes: %s", len(text), text)
	}
	if text := newErrorText("a/b.go", of(errs...), of(errs[:3]...)); text != "" {
		t.Errorf("errors gone: %q", text)
	}
	// The edited file, its directory, the rest.
	order := newErrorText("a/b.go", of(), of(lsp.Diagnostic{File: "z/z.go", Message: "far"}, lsp.Diagnostic{File: "a/a.go", Message: "beside"}, lsp.Diagnostic{File: "a/b.go", Message: "here"}))
	if h, b, f := strings.Index(order, "here"), strings.Index(order, "beside"), strings.Index(order, "far"); h > b || b > f {
		t.Errorf("order: %s", order)
	}
}

// until writes name with text and then without, until the first is told of. An
// edit in a loaded process may miss its bound, and the ones after it too until a
// look no edit waits for has been answered.
func (k *kit) until(name, without, text, want string) string {
	k.t.Helper()
	for began := time.Now(); ; {
		k.must("write", fmt.Sprintf(`{"path":%q,"content":%q}`, name, without))
		got := k.must("write", fmt.Sprintf(`{"path":%q,"content":%q}`, name, text))
		if strings.Contains(got, want) {
			return got
		}
		if time.Since(began) > time.Minute {
			k.t.Fatalf("no edit of %s was told of %q: %q", name, want, got)
		}
	}
}

// Edits wait for a server that does not answer once, not every time.
func TestAnEditWaitsOnceForAServerThatIsSilent(t *testing.T) {
	const settle = time.Second
	k := newKitFiles(t, map[string]string{"a.go": aGo, "slow.go": "package a // SLOW\n"}, func(o *Options) { o.LSP.SettleTimeout = settle })
	k.must("hover", `{"file":"a.go","line":2,"column":6}`)
	least := time.Hour
	for i := range 6 {
		began := time.Now()
		if text := k.must("write", fmt.Sprintf(`{"path":"slow.go","content":"package a // SLOW %d"}`, i)); strings.Contains(text, told) {
			t.Errorf("a server that says nothing: %q", text)
		}
		if i > 0 {
			least = min(least, time.Since(began))
		}
	}
	if least >= settle {
		t.Errorf("each edit after a miss took %v or more", least)
	}
	const line = "edits are not told of new errors now: a language server did not answer for slow.go in time"
	if st := k.must("language_server", status); !hasLine(st, line) {
		t.Errorf("status of a silent server: %s", st)
	}
	// Once the server answers, edits are told of again.
	k.must("write", `{"path":"slow.go","content":"package a"}`)
	k.until("b.go", "package a\n", "package a\nBAD\n", "b.go:2:1: bad thing")
	if st := k.must("language_server", status); strings.Contains(st, "edits are not told") {
		t.Errorf("status once it answers: %s", st)
	}
}

// An error the manager's bound left out of an earlier list is not new.
func TestAnOldErrorPastTheBoundIsNotTold(t *testing.T) {
	bad := func(n int) string { return "package a\n" + strings.Repeat("BAD\n", n) }
	files := map[string]string{"a.go": aGo, "b.go": bad(2) + "// BADESC\n", "c.go": bad(3), "few.go": bad(1)}
	start := func(t *testing.T, edit func(*Options)) *kit {
		k := newKitFiles(t, files, edit)
		for name := range files {
			k.must("diagnostics", `{"file":"`+name+`"}`)
		}
		k.until("probe.go", "package a\n", bad(1), told)
		return k
	}
	silent := func(k *kit, name, text string) {
		t.Helper()
		if got := k.must("write", fmt.Sprintf(`{"path":%q,"content":%q}`, name, text)); strings.Contains(got, told) {
			t.Errorf("a write of %s: %q", name, got)
		}
	}
	t.Run("a file's", func(t *testing.T) {
		k := start(t, func(o *Options) { o.LSP.MaxDiagnosticsPerFile = 2 })
		silent(k, "b.go", "package a\n// BADESC\n") // its third error, now its first
		silent(k, "few.go", bad(3))                 // cut now, not before
	})
	t.Run("the workspace's", func(t *testing.T) {
		k := start(t, func(o *Options) { o.LSP.MaxDiagnostics = 5 })
		silent(k, "b.go", "package a\n") // all of c.go's are in the list now, which is whole
		if got := k.until("few.go", bad(1), bad(2), told); strings.Count(got, "bad thing") != 1 || !strings.Contains(got, "\nfew.go:") {
			t.Errorf("the edited file's own: %q", got)
		}
	})
}

// An error that a server not looked at before has long had is not told: one of a
// server started since, and one of a file that its server was not shown.
func TestAnErrorOfAServerNotLookedAtIsNotTold(t *testing.T) {
	k := newKitFiles(t, map[string]string{"a.go": aGo, "r/r.rs": "BAD\n", "r/s.rs": "BAD\n"}, func(o *Options) { o.Enabled = []string{"go", "rust"} })
	k.must("hover", `{"file":"a.go","line":2,"column":6}`)
	k.until("a.go", "package a\n", "package a\nBAD\n", told)
	k.must("diagnostics", `{"file":"r/r.rs"}`)
	if text := k.must("write", `{"path":"a.go","content":"package a\n"}`); strings.Contains(text, told) {
		t.Errorf("a write of go code: %q", text)
	}
	if text := k.must("write", `{"path":"r/s.rs","content":"ok\nBAD\n"}`); strings.Contains(text, told) {
		t.Errorf("a file its server was not shown: %q", text)
	}
}

// A call sent in one response with an edit or a write before it is answered of the file
// as they left it.
func TestACallAfterAnEditInOneResponseSeesIt(t *testing.T) {
	k := newKit(t, nil)
	k.must("diagnostics", `{"file":"a.go"}`)
	set, err := connect.Bind(k.bounded(), k.r)
	if err != nil {
		t.Fatal(err)
	}
	job := func(tool, args string) agenttool.Job {
		b, ok := set.ByName(tool)
		if !ok {
			t.Fatalf("no %s", tool)
		}
		return agenttool.Job{Tool: b.Adapter, Call: agenttool.Call{ID: tool, Args: json.RawMessage(args)}}
	}
	was, long := "0", strings.Repeat("// long, so that a call that does not wait overtakes it\n", 5000)
	for i := range 5 {
		now := strconv.Itoa(i + 1)
		text := "package a\n" + strings.Repeat("\n", i+1) + "BAD "
		change := job("write", `{"path":"b.go","content":`+strconv.Quote(text+now+"\n"+long)+`}`)
		if i%2 == 1 {
			change = job("edit", `{"path":"b.go","old_string":"BAD `+was+`","new_string":"\nBAD `+now+`"}`)
		}
		res, errs := agenttool.Executor{}.Results(k.bounded(), []agenttool.Job{change, job("read", `{"path":"b.go"}`), job("diagnostics", `{"file":"b.go"}`)})
		if err := errors.Join(errs...); err != nil {
			t.Fatal(err)
		}
		line := "b.go:" + strconv.Itoa(i+3) + ":1"
		if got := tools.Text(res[1]); !strings.Contains(got, "BAD "+now) {
			t.Errorf("%s, then read: %q", change.Call.ID, got)
		}
		if got := tools.Text(res[2]); !strings.Contains(got, line) {
			t.Errorf("%s, then diagnostics: %q, want %s", change.Call.ID, got, line)
		}
		was = now
	}
}

// An edit is told of its own errors whatever its response asks for after it: a file of no
// server, an edit that fails, one that is denied and never comes.
func TestAnEditIsToldWhateverComesAfterIt(t *testing.T) {
	k := newKitFiles(t, map[string]string{"x.go": "x\n"}, func(o *Options) { patient(t, o) })
	k.must("diagnostics", `{"file":"x.go"}`)
	call := func(tool, args string) connect.Call {
		return connect.Call{Tool: tool, Call: agenttool.Call{ID: tool, Args: json.RawMessage(args)}}
	}
	facts, errs, err := k.r.BatchFacts(k.bounded(), []connect.Call{
		call("edit", `{"path":"x.go","old_string":"x","new_string":"BAD"}`),
		call("write", `{"path":"notes.md","content":"n"}`),
		call("edit", `{"path":"x.go","old_string":"none such","new_string":"y"}`),
	})
	if err = errors.Join(append(errs, err)...); err != nil {
		t.Fatal(err)
	}
	if text := k.must("edit", string(facts[0].Rewrite)); !strings.HasSuffix(text, ":\nx.go:1:1: bad thing") {
		t.Errorf("the edit: %q", text)
	}
}

// Of two agents' edits at once each is told what is new since it began, whichever
// looks first.
func TestTwoEditsAtOnceAreEachTold(t *testing.T) {
	k := newKitFiles(t, map[string]string{"x.go": "x\n", "y.go": "y\n"}, func(o *Options) { patient(t, o) })
	k.must("diagnostics", `{"file":"x.go"}`)
	k.must("diagnostics", `{"file":"y.go"}`)
	set, err := k.prov.Builder()(k.env)
	if err != nil {
		t.Fatal(err)
	}
	var after []func(context.Context) string
	for _, f := range []string{"x", "y"} {
		fn := set.Beside[0].Around(k.bounded(), json.RawMessage(`{"path":"`+f+`.go"}`))
		if fn == nil {
			t.Fatalf("%s.go is not looked at", f)
		}
		after = append(after, fn)
	}
	k.write("x.go", "BAD\n")
	k.write("y.go", "BAD\n")
	for i, f := range []string{"x", "y"} {
		if text := after[i](k.bounded()); !strings.Contains(text, ":\n"+f+".go:1:1: bad thing") {
			t.Errorf("the edit of %s.go: %q", f, text)
		}
	}
}

// What an edit broke that its server did not say in time a later edit is told.
func TestAnErrorMissedInTimeIsToldLater(t *testing.T) {
	k := newKitFiles(t, map[string]string{"a.go": aGo, "slow.go": "package a\n"}, nil)
	k.must("diagnostics", `{"file":"a.go"}`)
	k.until("a.go", "package a\n", "package a\nBAD\n", told)
	k.must("write", `{"path":"slow.go","content":"package a // SLOW\n"}`)
	if text := k.must("write", `{"path":"b.go","content":"package a\nBAD\n"}`); strings.Contains(text, told) {
		t.Fatalf("an edit while the server is silent: %q", text)
	}
	k.must("write", `{"path":"slow.go","content":"package a\n"}`)
	k.must("diagnostics", `{"file":"b.go"}`) // gopls judges a file without being shown it
	for began := time.Now(); !strings.Contains(k.must("write", `{"path":"c.go","content":"package a\n"}`), "b.go:2:1: bad thing"); {
		if time.Since(began) > time.Minute {
			t.Fatal("no later edit was told of it")
		}
	}
}

// A server that has just started has no look behind it: a file made then is told of.
func TestTheFirstFileMadeIsToldOf(t *testing.T) {
	k := newKit(t, func(o *Options) { patient(t, o) })
	k.must("hover", `{"file":"a.go","line":2,"column":6}`)
	if text := k.must("write", `{"path":"b.go","content":"package a\nBAD\n"}`); !strings.HasSuffix(text, ":\nb.go:2:1: bad thing") {
		t.Errorf("the first file made: %q", text)
	}
}

// An edit that fails has cost no more than the look before it.
func TestAnEditThatFailsIsNotHeld(t *testing.T) {
	k := newKitFiles(t, map[string]string{"a.go": aGo, "slow.go": "package a // SLOW\n"}, func(o *Options) { o.LSP.SettleTimeout = 5 * time.Second })
	k.must("hover", `{"file":"a.go","line":2,"column":6}`)
	began := time.Now()
	if _, isErr := k.do("edit", `{"path":"slow.go","old_string":"none such","new_string":"x"}`); !isErr {
		t.Fatal("the edit did not fail")
	}
	if d := time.Since(began); d > 4*time.Second {
		t.Errorf("a failed edit took %v", d)
	}
}
