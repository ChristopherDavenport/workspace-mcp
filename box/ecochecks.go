package box

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	workspace "github.com/ChristopherDavenport/agentworkspace"

	"github.com/ChristopherDavenport/workspace-mcp/check"
)

// deriveChecks completes the session's check set from the place's projects, at make and
// before any call of the model: the checks an ecosystem has (go-test, go-vet for a Go
// module) found by their marker files through the place's own files, and added to the
// configured ones, which win by name. The tree read is the place's as it is when it is made,
// which for a place just made from the person's tree is the tree as pinned. A persistent
// place found again may hold an earlier session's changes; it is read as found, and the
// statement says so. A place started below its location is not read: its paths are not the
// plan's.
func (s *session) deriveChecks(ctx context.Context, made workspace.Made, found bool) {
	eco := s.srv.o.EcosystemChecks
	if s.engine == nil || s.child != nil || len(eco.Enabled) == 0 {
		return
	}
	var notes []string
	defer func() {
		s.mu.Lock()
		s.ecoNotes = append(s.ecoNotes, notes...)
		s.mu.Unlock()
	}()
	if made.Workdir != "" {
		notes = append(notes, "ecosystem checks: not derived, because this place starts below its location, where a plan's paths would not be the project's")
		return
	}
	ds, rep, err := check.DiscoverEcosystem(ctx, s.v.FS(), check.EcosystemOptions{Enabled: eco.Enabled, Kinds: eco.Kinds})
	if err != nil {
		notes = append(notes, "ecosystem checks: not derived: the place's files could not be searched for projects")
		return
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
		return
	}
	var derivedNames []string
	for _, d := range ds {
		derivedNames = append(derivedNames, d.Name)
	}
	if !found {
		s.srv.keepChecks(made.ID, derivedNames)
	} else if was, ok := s.srv.keptChecks(made.ID); ok {
		have, _ := s.engine.Snapshot()
		for _, n := range was {
			if _, there := have[n]; !there {
				notes = append(notes, fmt.Sprintf("ecosystem checks: check %q existed when this place was first made and its project marker is gone", n))
				s.mu.Lock()
				s.missingChecks = append(s.missingChecks, n)
				s.mu.Unlock()
			}
		}
	}
	if len(ds) == 0 {
		notes = append(notes, fmt.Sprintf("ecosystem checks: no project of the enabled ecosystems (%s) was found", strings.Join(eco.Enabled, ", ")))
	}
	if found {
		notes = append(notes, "ecosystem checks: this place was found again, so its projects were read from its tree as found, not from the tree as pinned")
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
}

func one1(s string) string { return strings.Join(strings.Fields(s), " ") }

// keepChecks records the derived checks of a place made now, in memory and, when the box
// has a state directory, on disk.
func (r *Server) keepChecks(id string, names []string) {
	r.mu.Lock()
	if r.kept == nil {
		r.kept = map[string][]string{}
	}
	r.kept[id] = slices.Clone(names)
	r.mu.Unlock()
	if r.o.StateDir == "" || !placeIDRE.MatchString(id) {
		return
	}
	dir := filepath.Join(r.o.StateDir, "box-kept")
	if os.MkdirAll(dir, 0o700) != nil {
		return
	}
	b, _ := json.Marshal(names)
	_ = os.WriteFile(filepath.Join(dir, id+".json"), b, 0o600)
}

// keptChecks are the derived check names recorded when the place was first made.
func (r *Server) keptChecks(id string) ([]string, bool) {
	r.mu.Lock()
	n, ok := r.kept[id]
	r.mu.Unlock()
	if ok {
		return n, true
	}
	if r.o.StateDir == "" || !placeIDRE.MatchString(id) {
		return nil, false
	}
	b, err := os.ReadFile(filepath.Join(r.o.StateDir, "box-kept", id+".json"))
	if err != nil {
		return nil, false
	}
	var names []string
	if json.Unmarshal(b, &names) != nil {
		return nil, false
	}
	return names, true
}

var placeIDRE = regexp.MustCompile(`^[0-9a-f]{12}$`)
