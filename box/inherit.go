package box

import "slices"

// inheritChecks gives a derived place's session the checks its parent's session has in force
// that were fixed from the person's tree at the parent's make: the ecosystem-derived ones and the
// project's own (workspace.md), with their restore patterns and expected tests, and the notes of
// how they were derived. They are the person's, not read again from the child's tree.
//
// The rule keys on Check.Origin: a check made from the tree carries the words that say where it
// comes from (derived: "from the <ecosystem> project in ..."; a project's check, "from ..."), and
// nothing else sets it. A check without an origin (the box's configured ones, which the child's
// engine has by name already, or anything added to the parent's engine late) is not inherited:
// what is added to a parent after its make is the parent's. A check the child's engine has by name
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
		if _, ok := have[n]; !ok && c.Origin != "" {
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
	projNotes := slices.Clone(parent.projNotes)
	projText := slices.Clone(parent.projText)
	parent.mu.Unlock()
	s.mu.Lock()
	if len(s.projNotes) == 0 && len(s.projText) == 0 {
		// The peer reads the project's own text and notes as the parent fixed them at its make.
		s.projNotes, s.projText = projNotes, projText
	}
	s.ecoNotes = append(s.ecoNotes, notes...)
	s.missingChecks = append(s.missingChecks, missing...)
	s.mu.Unlock()
}
