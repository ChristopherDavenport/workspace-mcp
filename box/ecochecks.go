package box

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	workspace "github.com/ChristopherDavenport/agentworkspace"

	"github.com/ChristopherDavenport/workspace-mcp/check"
	"github.com/ChristopherDavenport/workspace-mcp/internal/clean"
)

// foundCheck and resumedCheck are why a pass is not definitive of a check read from a place
// found again, or from a place made from a branch (Request.From).
const (
	foundCheck   = "what this check runs was read from this place's own files when it was opened again, which an earlier session could have changed"
	resumedCheck = "what this check runs was read from the branch this place was made from, which an agent may have changed"
)

// deriveChecks completes the session's check set from the place's projects, at make and
// before any call of the model: the checks an ecosystem has (go-test, go-vet for a Go
// module) found by their marker files through the place's own files, and added to the
// configured ones, which win by name. For a place just made the tree read is the one it was
// made from, and the checks are recorded; where that is a branch an agent may have changed
// (Request.From), no pass of one is definitive, and the record says so too. A place found
// again (persistent, derived or reopened) may hold an agent's changes: its checks are the
// recorded ones, whole, of the ecosystems and kinds enabled now, and its tree is searched
// only to say what differs.
// With no record they are derived from the tree as found, and no pass of one is definitive.
// A place started below its location is not read: its paths are not the plan's.
func (s *session) deriveChecks(ctx context.Context, made workspace.Made, found bool) []check.Derived {
	eco := s.srv.o.EcosystemChecks
	if s.engine == nil || len(eco.Enabled) == 0 {
		return nil
	}
	var notes []string
	defer func() {
		s.mu.Lock()
		s.ecoNotes = append(s.ecoNotes, notes...)
		s.mu.Unlock()
	}()
	if made.Workdir != "" {
		notes = append(notes, "ecosystem checks: not derived, because this place starts below its location, where a plan's paths would not be the project's")
		return nil
	}
	var rec keptRecord
	if found {
		rec, _ = s.srv.keptChecks(made.ID)
	}
	recorded := rec.Version == keptVersion
	tree, rep, err := check.DiscoverEcosystem(ctx, s.v.FS(), check.EcosystemOptions{Enabled: eco.Enabled, Kinds: eco.Kinds})
	if err != nil {
		if !recorded {
			notes = append(notes, "ecosystem checks: not derived: the place's files could not be searched for projects")
			return nil
		}
		notes = append(notes, "ecosystem checks: the place's files could not be searched for projects, so one added since the place was first made is not named")
	}
	ds, why := tree, ""
	switch {
	case recorded:
		ds = slices.DeleteFunc(slices.Clone(rec.Checks), func(d check.Derived) bool {
			return !slices.Contains(eco.Enabled, "all") && !slices.Contains(eco.Enabled, d.Ecosystem) ||
				len(eco.Kinds) > 0 && !slices.Contains(eco.Kinds, d.Default.Kind)
		})
		var since []string
		since, rep.Skipped = sinceMade(ds, tree, rep.Skipped, err == nil && !rep.DirsCut && !rep.EntriesCut && !rep.ChecksCut)
		notes = append(notes, since...)
	case found:
		why = foundCheck
	case len(s.srv.o.Request.From) > 0:
		why = resumedCheck
	}
	if why != "" {
		for i := range ds {
			ds[i].Default.Unproven = append(ds[i].Default.Unproven, why)
		}
	}
	cfg, _ := s.engine.Snapshot()
	merged, skipped := check.Merge(cfg, ds, false)
	var add = map[string]check.Check{}
	for n, c := range merged {
		if _, ok := cfg[n]; !ok {
			add[n] = c
		}
	}
	if _, err := s.engine.Add(add); err != nil {
		notes = append(notes, "ecosystem checks: not derived: "+one1(err.Error()))
		return nil
	}
	if !found {
		s.srv.keepChecks(made.ID, ds)
	}
	notes = append(notes, check.SkippedNotes(rep)...)
	if err == nil && len(ds) == 0 && len(tree) == 0 && len(rep.Skipped) == 0 {
		notes = append(notes, fmt.Sprintf("ecosystem checks: no project of the enabled ecosystems (%s) was found", strings.Join(eco.Enabled, ", ")))
	}
	if found && !recorded {
		notes = append(notes, "ecosystem checks: the projects were read from this place's own tree, not from the tree as pinned")
	}
	if len(skipped) > 0 {
		notes = append(notes, "ecosystem checks: left out, not valid checks: "+strings.Join(skipped, ", "))
	}
	if rep.DirsCut || rep.EntriesCut || rep.ChecksCut {
		notes = append(notes, "ecosystem checks: the search for projects stopped short, so a project may be missing")
	}
	for _, u := range rep.Unknown {
		notes = append(notes, "ecosystem checks: no checks are shipped for "+one1(u))
	}
	return ds
}

// sinceMade says how the tree of a place found again differs from the checks recorded for it:
// a project that has none gets none; a recorded check whose project the search now skips is
// said to run all the same, with why it was skipped; and, when the search saw the whole tree,
// a recorded check whose project marker is otherwise gone is named. unsaid are the entries of
// skipped it did not speak for. It adds and removes no check.
func sinceMade(recorded, tree []check.Derived, skipped []string, whole bool) (notes, unsaid []string) {
	type project struct{ eco, dir string }
	has, there := map[project]bool{}, map[project]bool{}
	for _, d := range tree {
		there[project{d.Ecosystem, d.Dir}] = true
	}
	said := map[int]bool{}
	for _, d := range recorded {
		p := project{d.Ecosystem, d.Dir}
		has[p] = true
		if there[p] {
			continue
		}
		switch at, ok := isSkipped(skipped, d); {
		case at >= 0:
			said[at] = true
			notes = append(notes, fmt.Sprintf("ecosystem checks: %s; the check recorded when this place was first made (%q) is the one that runs", check.ClipNote(one1(clean.Text(skipped[at]))), d.Name))
		case !ok && whole:
			notes = append(notes, fmt.Sprintf("ecosystem checks: check %q was recorded for this place and its project marker is gone", d.Name))
		}
	}
	for _, d := range tree {
		if p := (project{d.Ecosystem, d.Dir}); !has[p] {
			has[p] = true
			notes = append(notes, fmt.Sprintf("ecosystem checks: the %s project in %q has no check here: none was recorded for it when this place was first made", p.eco, one1(clean.Text(cmp.Or(p.dir, ".")))))
		}
	}
	for i, s := range skipped {
		if !said[i] {
			unsaid = append(unsaid, s)
		}
	}
	return notes, unsaid
}

// isSkipped says whether the search found d's project and gives it no check. at is the entry
// of skipped that says why, or -1 when there is none: a list is cut short, with a line
// "and N more", and d's project may be in the rest. Only Node and Python projects are
// skipped, listed as `the root: why` or `"dir": why`. An entry does not name its ecosystem,
// so in a directory with both the reason may be the other's.
func isSkipped(skipped []string, d check.Derived) (at int, ok bool) {
	if d.Ecosystem != "typescript" && d.Ecosystem != "python" {
		return -1, false
	}
	dir := "the root: "
	if d.Dir != "" {
		dir = strconv.Quote(d.Dir) + ": "
	}
	at = slices.IndexFunc(skipped, func(s string) bool { return strings.HasPrefix(s, dir) })
	return at, at >= 0 || slices.ContainsFunc(skipped, func(s string) bool { return strings.HasPrefix(s, "and ") })
}

func one1(s string) string { return strings.Join(strings.Fields(s), " ") }

// keptRecord is what the box keeps of a place at its first make: the derived checks, whole,
// so that a place found again runs what it started with and not what its files say after
// earlier sessions' edits.
type keptRecord struct {
	// Version says the record holds the checks: an empty Checks then means there was no
	// project. A record without it (an earlier version's, or one of a make that derived
	// nothing) says nothing of the checks.
	Version int             `json:"version,omitempty"`
	Checks  []check.Derived `json:"checks,omitempty"`
	// Project is what the place's workspace.md files held when it was first made.
	Project *keptProject `json:"project,omitempty"`
}

const (
	keptVersion    = 1
	maxKeptBytes   = 256 << 10 // the lists of expected tests of one place that are kept
	maxKeptRecords = 256
	maxKeptAge     = 7 * 24 * time.Hour
)

// newKeptRecord is the record of ds. A list of expected tests past maxKeptBytes in all is
// not kept: that check is not held to a list in a place found again, and says so.
func newKeptRecord(ds []check.Derived) keptRecord {
	rec := keptRecord{Version: keptVersion, Checks: slices.Clone(ds)}
	total := 0
	for i := range rec.Checks {
		d := &rec.Checks[i].Default
		if len(d.Expect) == 0 {
			continue
		}
		b, _ := json.Marshal(d.Expect)
		if total+len(b) <= maxKeptBytes {
			total += len(b)
			continue
		}
		n := 0
		for _, e := range d.Expect {
			n += len(e.Tests)
		}
		d.Expect = nil
		d.ExpectNotes = []string{fmt.Sprintf("the list of the person's tests recorded for this place (%d tests) was too large to keep, so a run is not held to it", n)}
	}
	return rec
}

func (r *Server) keptPath(id string) string {
	return filepath.Join(r.o.StateDir, "box-kept", id+".json")
}

// keepChecks records the derived checks of a place made now, in memory and, when the box
// has a state directory, on disk.
func (r *Server) keepChecks(id string, ds []check.Derived) {
	r.storeKept(id, newKeptRecord(ds))
}

// storeKept keeps rec, in memory and, when the box has a state directory, on disk.
func (r *Server) storeKept(id string, rec keptRecord) {
	r.mu.Lock()
	if r.kept == nil {
		r.kept = map[string]keptRecord{}
	}
	r.kept[id] = rec
	r.mu.Unlock()
	if r.o.StateDir == "" || !placeIDRE.MatchString(id) {
		return
	}
	if os.MkdirAll(filepath.Dir(r.keptPath(id)), 0o700) != nil {
		return
	}
	b, _ := json.Marshal(rec)
	_ = os.WriteFile(r.keptPath(id), b, 0o600)
}

// keptChecks is what was recorded when the place was first made.
func (r *Server) keptChecks(id string) (keptRecord, bool) {
	r.mu.Lock()
	rec, ok := r.kept[id]
	r.mu.Unlock()
	if ok {
		return rec, true
	}
	if r.o.StateDir == "" || !placeIDRE.MatchString(id) {
		return keptRecord{}, false
	}
	b, err := os.ReadFile(r.keptPath(id))
	if err != nil {
		return keptRecord{}, false
	}
	if json.Unmarshal(b, &rec) != nil || rec.Version != keptVersion && rec.Project == nil {
		return keptRecord{}, false
	}
	return rec, true
}

// forgetChecks removes the record when the place has ended.
func (r *Server) forgetChecks(id string) {
	r.mu.Lock()
	delete(r.kept, id)
	r.mu.Unlock()
	if r.o.StateDir != "" && placeIDRE.MatchString(id) {
		_ = os.Remove(r.keptPath(id))
	}
}

// keptFileRE names the files of box-kept: a place's record, by its id.
var keptFileRE = regexp.MustCompile(`^([0-9a-f]{12})\.json$`)

// pruneKept removes the records of places that are over, and the oldest past 256: a place
// that ended without the box seeing it leaves its record behind, as the maker's own sweep or
// a crash does. With Options.PlaceExists set, a place's record goes when the place no longer
// exists, however old it is: it is written at the first make, and a persistent place found
// again needs it. Without it, a record goes when it is older than a week. The record an earlier version kept of a place's derived
// places (<id>.peers.json) is removed unread.
func (r *Server) pruneKept() {
	if r.o.StateDir == "" {
		return
	}
	dir := filepath.Join(r.o.StateDir, "box-kept")
	ents, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	type rec struct {
		name string
		mod  time.Time
	}
	var keep []rec
	for _, e := range ents {
		fi, err := e.Info()
		if err != nil || !fi.Mode().IsRegular() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		m := keptFileRE.FindStringSubmatch(e.Name())
		over := time.Since(fi.ModTime()) > maxKeptAge
		if m != nil && r.o.PlaceExists != nil {
			over = !r.o.PlaceExists(m[1])
		}
		if over || strings.HasSuffix(e.Name(), ".peers.json") {
			_ = os.Remove(filepath.Join(dir, e.Name()))
			continue
		}
		keep = append(keep, rec{e.Name(), fi.ModTime()})
	}
	slices.SortFunc(keep, func(a, b rec) int { return b.mod.Compare(a.mod) })
	for i := maxKeptRecords; i < len(keep); i++ {
		_ = os.Remove(filepath.Join(dir, keep[i].name))
	}
}

var placeIDRE = regexp.MustCompile(`^[0-9a-f]{12}$`)

// normWorkdir is a place's workdir with the spellings of the location itself ("", ".", "./",
// "a/..") taken for none: a harness that gives its working directory as "." starts the place at
// its location, not below it.
func normWorkdir(w string) string {
	if w == "" {
		return ""
	}
	if c := path.Clean(w); c != "." {
		return w
	}
	return ""
}
