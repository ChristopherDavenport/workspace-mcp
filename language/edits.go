package language

// After an edit or a write of a file whose language server runs, the result ends
// with the errors that are new since the servers were last looked at, so that a
// model sees at once what it broke. It is information: it starts no server, fails
// no edit and holds none past a bound.

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ChristopherDavenport/agentecosystem/lsp"

	"github.com/ChristopherDavenport/workspace-mcp/toolset"
)

// editWithin bounds what an edit waits for the errors after it, and firstWithin
// what one waits before it runs for the errors that stand, when they are not
// known yet. gopls takes some 1.5 s over a central file of a large module, and an
// answer that is late tells nothing. Vars for the tests.
var (
	editWithin  = 3 * time.Second
	firstWithin = 250 * time.Millisecond
)

const (
	// asideWithin bounds a look no edit waits for.
	asideWithin = 10 * time.Second
	// sameFor is how long the servers' errors stay as they are before they are
	// taken for all there are: a server publishes one file after another.
	sameFor = 60 * time.Millisecond
	// maxNewErrors and maxNewBytes bound what is told.
	maxNewErrors = 10
	maxNewBytes  = 1 << 10
	// maxPerFile is the manager's default for the errors it lists of one file.
	maxPerFile = 50
)

// beside is what the set gives the standard tools it is offered with.
func (t *toolkit) beside() []toolset.Beside {
	return []toolset.Beside{{Tool: "edit", Around: t.newErrors}, {Tool: "write", Around: t.newErrors}}
}

// errorKey is an error as it is known again after lines moved.
type errorKey struct{ code, message string }

// fileErrors are the errors of a file, how many say each, and whether the
// manager's bound cut the list.
type fileErrors struct {
	count map[errorKey]int
	cut   bool
}

// standing are the errors of a look, by file. files holds the files with errors
// and those an edit asked about by name: of any other, only gopls has said that it
// has none, since the rest judge the files they were shown. When the manager's
// bounds cut the list of the workspace, whole is false and files holds only the
// ones asked about.
type standing struct {
	whole   bool
	servers string // that ran (serversOf): one started since brings errors of its own
	files   map[string]fileErrors
	list    []lsp.Diagnostic
}

// has says the errors of rel are in s, cut or not: it was asked about, or its
// server judges every file and is one of those that run now.
func (s *standing) has(rel string, server lsp.PairStatus, servers string) bool {
	if s == nil {
		return false
	}
	_, ok := s.files[rel]
	return ok || s.whole && judgesAll(server) && s.servers == servers
}

// looks is what a session knows of the servers' errors.
type looks struct {
	ctx   context.Context // ends with the session, and the looks aside with it
	one   chan struct{}   // held by who looks
	mu    sync.Mutex
	aside chan struct{} // closed when the last look aside is done
	stood *standing     // at the last look, nil before one
	// silent is the file of a look that an edit waited for and that was not answered
	// in time, "" when the last was: until one is, edits wait for none, and a look
	// aside finds out. A file never answered for keeps it so (language_server status).
	silent string
}

func (l *looks) get() (*standing, string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.stood, l.silent
}

// answered keeps now, with what an earlier look knew of files the list of now
// lacks: that they were asked about, and where it was cut their errors.
func (l *looks) answered(now *standing) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.stood != nil {
		for f, e := range l.stood.files {
			if _, ok := now.files[f]; !ok && now.whole {
				now.files[f] = fileErrors{}
			} else if !ok {
				now.files[f] = e
			}
		}
	}
	l.stood, l.silent = now, ""
}

// asked keeps of a look no edit waited for what an edit must know before it runs: the
// errors of a file nobody had asked about. That there are others now is for the next
// edit to tell: what an edit was not told of in time is new still.
func (l *looks) asked(rel string, now *standing) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.silent = ""
	if _, ok := l.stood.files[rel]; ok || rel == "" {
		return
	}
	s := *l.stood
	s.files = maps.Clone(s.files)
	s.files[rel] = now.files[rel]
	l.stood = &s
}

func (l *looks) missed(rel string) {
	l.mu.Lock()
	l.silent = rel
	l.mu.Unlock()
}

// newErrors is called before an edit of the file args name and gives what is
// called once it is made: the errors that were not there at the last look. It
// gives nil when no running server covers the file, or none answers.
func (t *toolkit) newErrors(ctx context.Context, args json.RawMessage) func(context.Context) string {
	var in struct{ Path string }
	if json.Unmarshal(args, &in) != nil || in.Path == "" {
		return nil
	}
	rel, err := t.files.Rel(in.Path)
	if err != nil {
		return nil
	}
	m, err := t.p.manager(ctx, t.ws)
	if err != nil {
		return nil
	}
	pair, ready := runs(m, rel)
	if !ready {
		return nil
	}
	stood, silent := t.looks.get()
	_, gone := t.files.Stat(rel) // a file the edit makes has no error before it
	if silent != "" || gone == nil && !stood.has(rel, pair, serversOf(m)) {
		ask := rel
		if judgesAll(pair) && (stood == nil || stood.whole) {
			ask = "" // to show gopls the file first takes it far longer
		}
		done := t.lookAside(m, ask)
		if silent != "" {
			return nil
		}
		select {
		case <-done:
		case <-time.After(firstWithin):
		}
		if stood, _ = t.looks.get(); !stood.has(rel, pair, serversOf(m)) {
			t.looks.missed(rel)
			return nil
		}
	}
	// Of two agents' edits at once each is told what is new since it began, so the
	// first to look takes nothing from the other.
	before := cmp.Or(stood, &standing{})
	return func(ctx context.Context) string {
		ctx, cancel := context.WithTimeout(ctx, editWithin)
		defer cancel()
		began := time.Now()
		select {
		case t.looks.one <- struct{}{}:
			defer func() { <-t.looks.one }()
		case <-ctx.Done():
			return ""
		}
		waited := time.Since(began)
		// A file of a deeper project than the server's is not the server's to judge.
		t.locate(ctx, m, rel)
		if _, ready := runs(m, rel); !ready {
			return ""
		}
		now, ok := t.look(ctx, m, rel)
		if !ok {
			// One that had waited for others may have had too little time to say.
			if waited < editWithin/2 {
				t.looks.missed(rel)
			}
			return ""
		}
		text := newErrorText(rel, before, now)
		t.looks.answered(now)
		return text
	}
}

// lookAside looks with no call held for it, or lets the one that looks so already
// go on, and gives what is closed when that is done.
func (t *toolkit) lookAside(m *lsp.Manager, rel string) <-chan struct{} {
	t.looks.mu.Lock()
	defer t.looks.mu.Unlock()
	select {
	case t.looks.one <- struct{}{}:
	default:
		return t.looks.aside
	}
	done := make(chan struct{})
	t.looks.aside = done
	ctx, cancel := context.WithTimeout(t.looks.ctx, asideWithin)
	go func() {
		defer cancel()
		defer close(done)
		defer func() { <-t.looks.one }()
		now, ok := t.look(ctx, m, rel)
		if !ok {
			return
		}
		if stood, _ := t.looks.get(); stood == nil || stood.servers != now.servers {
			t.looks.answered(now)
		} else {
			t.looks.asked(rel, now)
		}
	}()
	return done
}

// runs is the server that covers rel, and whether it is ready.
func runs(m *lsp.Manager, rel string) (lsp.PairStatus, bool) {
	s, ok := m.PairFor(rel)
	return s, ok && s.State == lsp.StateReady
}

// judgesAll says the server reports on every file of its project once it has
// loaded, as gopls does, and not only on those it was shown.
func judgesAll(s lsp.PairStatus) bool { return s.Ecosystem == "go" }

// serversOf names the servers that are ready, each start of one apart.
func serversOf(m *lsp.Manager) string {
	var b strings.Builder
	for _, s := range m.Status() {
		if s.State == lsp.StateReady {
			fmt.Fprintf(&b, "%s %q %d\n", s.Ecosystem, s.Dir, s.Starts)
		}
	}
	return b.String()
}

// look reads the errors the running servers report once the one that covers rel,
// or each for "", has answered for it as it is, and what they report has stopped
// changing. It starts no server, whatever happens to the one that ran.
func (t *toolkit) look(ctx context.Context, m *lsp.Manager, rel string) (*standing, bool) {
	servers := serversOf(m)
	ctx = context.WithValue(ctx, startsKey{}, starts{stamped: true})
	answers := func(file string) (lsp.DiagnosticsResult, bool) {
		res, err := m.Diagnostics(ctx, file)
		return res, err == nil && res.Answered && res.Settled
	}
	if _, ok := answers(rel); !ok {
		return nil, false
	}
	var last []lsp.Diagnostic
	for since := time.Now(); ; {
		every, ok := answers("")
		if !ok {
			return nil, false
		}
		if now := errorsOf(every); !slices.Equal(now, last) {
			last, since = now, time.Now()
		} else if time.Since(since) >= sameFor {
			s := t.standingOf(every)
			if !s.whole {
				own, ok := answers(rel)
				if !ok {
					return nil, false
				}
				s = t.standingOf(own)
				s.whole = false
			}
			s.servers = servers
			if _, ok := s.files[rel]; !ok && rel != "" {
				s.files[rel] = fileErrors{}
			}
			return s, true
		}
		select {
		case <-ctx.Done():
			return nil, false
		case <-time.After(sameFor / 3):
		}
	}
}

func errorsOf(r lsp.DiagnosticsResult) []lsp.Diagnostic {
	return slices.DeleteFunc(slices.Clone(r.Diagnostics), func(d lsp.Diagnostic) bool { return d.Severity != "error" })
}

// standingOf is r, and what of it the manager's bounds cut. It lists errors
// before the rest, so with anything else in the list only a file at its own bound
// lacks one.
func (t *toolkit) standingOf(r lsp.DiagnosticsResult) *standing {
	s := &standing{files: map[string]fileErrors{}, list: errorsOf(r)}
	cut := r.Omitted > 0 || r.NotKept > 0
	s.whole = r.FilesNotKept == 0 && (!cut || len(s.list) < len(r.Diagnostics))
	n := map[string]int{}
	for _, d := range s.list {
		e := s.files[d.File]
		if e.count == nil {
			e.count = map[errorKey]int{}
		}
		e.count[errorKey{d.Code, d.Message}]++
		n[d.File]++
		e.cut = cut && n[d.File] >= cmp.Or(t.p.o.LSP.MaxDiagnosticsPerFile, maxPerFile)
		s.files[d.File] = e
	}
	return s
}

// newErrorText is the text for the errors of now that before does not hold: those
// of the edited file first, then of its directory, then the rest. Where a list was
// cut an old error could pass for a new one, so nothing is told of a file whose
// own was, and only of the edited one when the workspace's was, or when other servers run.
func newErrorText(rel string, before, now *standing) string {
	whole := before.whole && now.whole && before.servers == now.servers
	left := map[string]map[errorKey]int{}
	var fresh []lsp.Diagnostic
	for _, d := range now.list {
		if before.files[d.File].cut || now.files[d.File].cut || d.File != rel && !whole {
			continue
		}
		if left[d.File] == nil {
			left[d.File] = maps.Clone(before.files[d.File].count)
			if left[d.File] == nil {
				left[d.File] = map[errorKey]int{}
			}
		}
		if k := (errorKey{d.Code, d.Message}); left[d.File][k] > 0 {
			left[d.File][k]--
		} else {
			fresh = append(fresh, d)
		}
	}
	if len(fresh) == 0 {
		return ""
	}
	far := func(d lsp.Diagnostic) int {
		switch {
		case d.File == rel:
			return 0
		case path.Dir(d.File) == path.Dir(rel):
			return 1
		}
		return 2
	}
	slices.SortStableFunc(fresh, func(a, b lsp.Diagnostic) int { return far(a) - far(b) })
	var b strings.Builder
	b.WriteString("errors the language server did not have when it was last looked at, those of this file first (made by this edit or by another change since; for your information):")
	for i, d := range fresh {
		l := fmt.Sprintf("\n%s:%d:%d: %s", one(d.File), d.Line, d.Column, clip(one(d.Message), maxShownLine))
		if i == maxNewErrors || b.Len()+len(l) > maxNewBytes {
			fmt.Fprintf(&b, "\n%d more: %s lists them", len(fresh)-i, toolDiagnostics)
			break
		}
		b.WriteString(l)
	}
	return b.String()
}
