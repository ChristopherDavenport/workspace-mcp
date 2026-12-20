package box

import "slices"

// inheritChecks gives a derived place's session the checks its parent's session has in force:
// the ecosystem-derived ones, with their restore patterns and expected tests, as they were
// fixed at the parent's make (they are the person's, not read again from the child's tree), and
// the notes of how they were derived. A check the child's engine has by name (a configured one)
// stays as it is. The child's runs are over the child's place and its own pin: boxSource runs a
// derived plan of a place with no pin over the tree as it is, and says it is not definitive.
func (s *session) inheritChecks(parent *session) {
	if s.engine == nil || parent == nil || parent == s || parent.engine == nil {
		return
	}
	have, _ := s.engine.Snapshot()
	theirs, _ := parent.engine.Snapshot()
	add := map[string]Check{}
	for n, c := range theirs {
		if _, ok := have[n]; !ok {
			add[n] = c
		}
	}
	if len(add) > 0 {
		if _, err := s.engine.Add(add); err != nil {
			return
		}
	}
	parent.mu.Lock()
	notes := slices.Clone(parent.ecoNotes)
	missing := slices.Clone(parent.missingChecks)
	parent.mu.Unlock()
	s.mu.Lock()
	s.ecoNotes = append(s.ecoNotes, notes...)
	s.missingChecks = append(s.missingChecks, missing...)
	s.mu.Unlock()
}
