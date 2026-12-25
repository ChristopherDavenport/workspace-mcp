package box

// A project's own file, workspace.md (agentworkspace's docs/proposals/behaviours.md,
// "Where a machine's rules come from"; the format is agentecosystem's
// docs/workspace-md.md): the checks it declares, the compose file its services come from
// and a body of context. In a made place cloned from the person's directory the file is the
// one the place's pin holds, so the agent cannot have written it; where an agent could have
// (rw mode, a resumed branch) its checks and services are not in force, and its body is
// still shown, as project text.

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/ChristopherDavenport/agentecosystem/project"
	workspace "github.com/ChristopherDavenport/agentworkspace"

	"github.com/ChristopherDavenport/workspace-mcp/check"
	"github.com/ChristopherDavenport/workspace-mcp/internal/clean"
)

const (
	// maxProjectBody is the most bytes of one file's body the statement shows.
	// maxKeptProject is the most bytes of the validated files that are kept with a place.
	maxKeptProject = 256 << 10
)

// keptProject is what the box read of a place's workspace.md files when the place was first
// made, kept so that a place found again is not read from a tree the agent may have edited.
type keptProject struct {
	// Files are the files that were read and valid, as plain data.
	Files []project.File `json:"files,omitempty"`
	// InForce is whether the files' checks are in force; Why says why not.
	InForce bool   `json:"in_force,omitempty"`
	Why     string `json:"why,omitempty"`
	// Notes are what reading left out, in the box's words.
	Notes []string `json:"notes,omitempty"`
	// Dropped says the files were too large to keep whole: only their bodies are kept, and a
	// found place has no project checks.
	Dropped bool `json:"dropped,omitempty"`
	// Named are the project checks that were in force at the first make, as Merge named
	// them against the checks derived and configured then (with the files' bodies and
	// checks taken out: a Named holds the file's path and hash only), and MergeNotes are
	// what Merge said. A place found again adds exactly these and never merges again, since
	// the checks offered now may differ (an ecosystem no longer enabled) and a name refused
	// then must stay refused.
	Named      []project.Named `json:"named,omitempty"`
	MergeNotes []string        `json:"merge_notes,omitempty"`
}

// projectFile reads the place's workspace.md files (at a fresh make) or takes what was recorded
// (at a place found again), adds the checks they declare to the engine and prepares the body and
// the notes of the statement. derived and configured are the names the shipped checks and the
// person's configuration have: a project may take neither.
func (s *session) projectFile(ctx context.Context, made workspace.Made, found bool, mode workspace.MakeMode, derivedChecks []check.Derived, configured []string) {
	derived := derivedNames(derivedChecks)
	o := s.srv.o
	if o.ProjectFileOff || s.engine == nil {
		return
	}
	var kp, fresh keptProject // fresh: what this make read, whole
	// unproven: no checks were recorded for this place found again, so the environment the
	// ecosystems give a project's check is read from its tree as found.
	unproven := false
	if found {
		rec, ok := s.srv.keptChecks(made.ID)
		if !ok || rec.Project == nil {
			s.setProject([]string{"workspace.md: not read: this place was not read from the tree as pinned, and the box has no record of what its files held there"}, nil)
			return
		}
		kp = *rec.Project
		unproven = rec.Version != keptVersion && len(o.EcosystemChecks.Enabled) > 0
		kp.Notes = append(slices.Clone(kp.Notes), "workspace.md: the files are as they were recorded from the tree as pinned, not as they are in this place's own tree")
	} else {
		var rootHash string
		kp, rootHash = s.readProject(ctx, made, mode)
		s.mu.Lock()
		pre, preHash := s.preProject, s.preHash
		s.mu.Unlock()
		if pre && preHash != rootHash {
			kp.Notes = append(kp.Notes, "workspace.md changed while the place was made: its checks are from the copy in the place, its services from the file as it was read just before the make")
		}
		if kp.InForce && o.Services.Read == nil && o.Services.Project == nil {
			for _, f := range kp.Files {
				if f.Path == project.FileName && f.ServicesFile != "" {
					kp.Notes = append(kp.Notes, fmt.Sprintf("workspace.md names services (%s), but this box lists no images for services (services.images), so none were started", one1(clean.Text(f.ServicesFile))))
				}
			}
		}
		if kp.InForce && len(kp.Files) > 0 {
			kp.Named, kp.MergeNotes = project.Merge(kp.Files, derived, configured)
			for i := range kp.Named {
				kp.Named[i].File.Body, kp.Named[i].File.Checks, kp.Named[i].File.LanguageServers = "", nil, nil
			}
		}
		fresh = kp
		if b, _ := json.Marshal(kp); len(b) > maxKeptProject {
			// Too large to keep whole: the bodies stay, the checks do not survive a find.
			for i := range kp.Files {
				kp.Files[i].Checks, kp.Files[i].LanguageServers = nil, nil
			}
			kp.Named, kp.MergeNotes = nil, nil
			kp.Dropped = true
		}
		stored := kp // the record is a copy: what this make shows below may hold more
		s.srv.keepProject(made.ID, &stored)
		if kp.Dropped {
			again, _ := s.readProject(ctx, made, mode) // this make still has them
			kp.Files = again.Files
			kp.Named, kp.MergeNotes = fresh.Named, fresh.MergeNotes
		}
	}
	notes := slices.Clone(kp.Notes)
	switch {
	case !kp.InForce && len(kp.Files) > 0:
		notes = append(notes, "workspace.md: its checks and services are not in force: "+kp.Why)
	case kp.Dropped && found:
		notes = append(notes, "workspace.md: its checks are not in force here: the files were too large to keep with the place")
	case kp.InForce && len(kp.Files) > 0:
		named, mnotes := kp.Named, kp.MergeNotes
		for _, n := range mnotes {
			notes = append(notes, "workspace.md: "+one1(clean.Text(n)))
		}
		add := map[string]check.Check{}
		for _, n := range named {
			ck := check.FromProject(n, derivedChecks)
			if unproven {
				ck.Unproven = append(ck.Unproven, foundCheck)
			}
			if err := check.CheckChecks(map[string]check.Check{n.Name: ck}); err != nil {
				notes = append(notes, fmt.Sprintf("workspace.md: check %q is left out: it is not a valid check here", one1(clean.Text(n.Name))))
				continue
			}
			add[n.Name] = ck
		}
		if _, err := s.engine.Add(add); err != nil {
			notes = append(notes, "workspace.md: its checks are not in force: "+one1(clean.Text(err.Error())))
		}
	}
	texts, leftOut := check.ProjectTexts(kp.Files)
	if leftOut > 0 {
		notes = append(notes, fmt.Sprintf("workspace.md: the text of %d more files is left out of this statement: read the files", leftOut))
	}
	s.setProject(notes, texts)
}

func (s *session) setProject(notes []string, texts []workspace.ProjectText) {
	s.mu.Lock()
	s.projNotes, s.projText = notes, texts
	s.mu.Unlock()
}

// readProject finds and reads the workspace.md files of the place's tree and decides whether
// their checks are in force. Nothing runs and nothing outside the place's files is read.
func (s *session) readProject(ctx context.Context, made workspace.Made, mode workspace.MakeMode) (keptProject, string) {
	kp := keptProject{InForce: true}
	switch {
	case mode == workspace.ModeRW:
		kp.InForce, kp.Why = false, "this place is your own directory: a workspace.md here could have been written by an earlier session, so its checks and services are not in force"
	case len(s.srv.o.Request.From) > 0:
		kp.InForce, kp.Why = false, "this place resumes earlier work from a branch an agent wrote, so a workspace.md in it could be the agent's: its checks and services are not in force"
	case made.Workdir != "":
		kp.InForce, kp.Why = false, "this place starts below its location, where a plan's paths would not be the project's"
	}
	files, notes, rootHash := check.ReadProject(ctx, s.v.FS())
	kp.Files, kp.Notes = files, notes
	return kp, rootHash
}

// keepProject adds the project record to the place's kept record.
func (r *Server) keepProject(id string, kp *keptProject) {
	rec, _ := r.keptChecks(id)
	rec.Project = kp
	r.storeKept(id, rec)
}
