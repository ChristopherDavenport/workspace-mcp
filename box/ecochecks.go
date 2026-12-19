package box

import (
	"context"
	"fmt"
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
