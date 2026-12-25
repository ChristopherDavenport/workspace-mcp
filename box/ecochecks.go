package box

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	workspace "github.com/ChristopherDavenport/agentworkspace"

	"github.com/ChristopherDavenport/workspace-mcp/check"
)

// foundNodeCheck is why a pass of a Node check is not definitive in a place found again.
const foundNodeCheck = "what this check runs was read from this place's own package.json and lockfile when the place was opened again, which an earlier session could have changed"

// deriveChecks completes the session's check set from the place's projects, at make and
// before any call of the model: the checks an ecosystem has (go-test, go-vet for a Go
// module) found by their marker files through the place's own files, and added to the
// configured ones, which win by name. The tree read is the place's as it is when it is made,
// which for a place just made from the person's tree is the tree as pinned. Any other place
// (a persistent one found again, a derived or a reopened one) may hold an agent's changes: it is
// read as found, held to the tests recorded for it, and the statement says so. A place started below its location is not read: its paths are not the
// plan's.
func (s *session) deriveChecks(ctx context.Context, made workspace.Made, found bool) (derived []check.Derived) {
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
	ds, rep, err := check.DiscoverEcosystem(ctx, s.v.FS(), check.EcosystemOptions{Enabled: eco.Enabled, Kinds: eco.Kinds})
	if err != nil {
		notes = append(notes, "ecosystem checks: not derived: the place's files could not be searched for projects")
		return nil
	}
	if found {
		for i := range ds {
			// A Node check's commands are read from package.json, not fixed as the others' are.
			if ds[i].Ecosystem == "typescript" {
				ds[i].Default.Unproven = append(ds[i].Default.Unproven, foundNodeCheck)
			}
		}
		// The list of tests is the one recorded when the place was first made: the files now
		// may have lost tests the model deleted in an earlier session, which the run restores.
		if rec, ok := s.srv.keptChecks(made.ID); ok {
			for i := range ds {
				g, had := rec.Guard[ds[i].Name]
				switch {
				case !had:
				case g.Off:
					ds[i].Default.Expect = nil
					ds[i].Default.ExpectNotes = []string{fmt.Sprintf("the list of the person's tests recorded for this place (%d tests) was too large to keep, so a run is not held to it", g.Count)}
				default:
					ds[i].Default.Expect = g.Expect
				}
			}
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
	} else if rec, ok := s.srv.keptChecks(made.ID); ok {
		have, _ := s.engine.Snapshot()
		for _, n := range rec.Names {
			if _, there := have[n]; !there {
				notes = append(notes, fmt.Sprintf("ecosystem checks: check %q was recorded for this place and its project marker is gone", n))
				s.mu.Lock()
				s.missingChecks = append(s.missingChecks, n)
				s.mu.Unlock()
			}
		}
	}
	notes = append(notes, check.SkippedNotes(rep)...)
	if len(ds) == 0 && len(rep.Skipped) == 0 {
		notes = append(notes, fmt.Sprintf("ecosystem checks: no project of the enabled ecosystems (%s) was found", strings.Join(eco.Enabled, ", ")))
	}
	if found {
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

func one1(s string) string { return strings.Join(strings.Fields(s), " ") }

// keptRecord is what the box keeps of a place at its first make: the derived checks, and the
// tests each held a run to, so that a place found again is held to the tests it started
// with and not to those its files list after earlier sessions' edits.
type keptRecord struct {
	Names []string             `json:"names"`
	Guard map[string]keptGuard `json:"guard,omitempty"`
	// Project is what the place's workspace.md files held when it was first made.
	Project *keptProject `json:"project,omitempty"`
}

// keptGuard is one check's list of expected tests, or the count and hash of a list too
// large to keep (Off: a found place is not held to a list).
type keptGuard struct {
	Expect []check.Expected `json:"expect,omitempty"`
	Off    bool             `json:"off,omitempty"`
	Count  int              `json:"count,omitempty"`
	Hash   string           `json:"hash,omitempty"`
}

const (
	maxKeptBytes   = 256 << 10 // the lists of one place that are kept whole
	maxKeptRecords = 256
	maxKeptAge     = 7 * 24 * time.Hour
)

func newKeptRecord(ds []check.Derived) keptRecord {
	rec := keptRecord{Guard: map[string]keptGuard{}}
	total := 0
	for _, d := range ds {
		rec.Names = append(rec.Names, d.Name)
		if len(d.Default.Expect) == 0 {
			continue
		}
		b, _ := json.Marshal(d.Default.Expect)
		if total+len(b) > maxKeptBytes {
			sum := sha256.Sum256(b)
			n := 0
			for _, e := range d.Default.Expect {
				n += len(e.Tests)
			}
			rec.Guard[d.Name] = keptGuard{Off: true, Count: n, Hash: hex.EncodeToString(sum[:])}
			continue
		}
		total += len(b)
		rec.Guard[d.Name] = keptGuard{Expect: d.Default.Expect}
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
	if json.Unmarshal(b, &rec) != nil || rec.Names == nil && rec.Guard == nil && rec.Project == nil {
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

// pruneKept removes the records older than a week, and the oldest past 256: a place that
// ended without the box seeing it leaves its record behind. With Options.PlaceExists set,
// it also removes the records of a place that no longer exists, which the maker's own sweep
// removed or a crash left behind. The record an earlier version kept of a place's derived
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
		gone := m != nil && r.o.PlaceExists != nil && !r.o.PlaceExists(m[1])
		if gone || strings.HasSuffix(e.Name(), ".peers.json") || time.Since(fi.ModTime()) > maxKeptAge {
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
