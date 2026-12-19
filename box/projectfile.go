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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"slices"
	"strings"

	"github.com/ChristopherDavenport/agentecosystem/project"
	"github.com/ChristopherDavenport/agentecosystem/workspacemd"
	workspace "github.com/ChristopherDavenport/agentworkspace"

	"github.com/ChristopherDavenport/workspace-mcp/check"
	"github.com/ChristopherDavenport/workspace-mcp/internal/clean"
)

const (
	// maxProjectBody is the most bytes of one file's body the statement shows.
	maxProjectBody = 4096
	// maxProjectBodies is the most bytes of bodies, all files together.
	maxProjectBodies = 16 << 10
	// maxBodyNotes is the most statement notes the bodies take: a statement lists few notes.
	maxBodyNotes = 14
	// maxKeptProject is the most bytes of the validated files that are kept with a place.
	maxKeptProject = 256 << 10
)

// rootHeader leads the first body shown; it says whose text it is.
const rootHeader = "From the project's workspace.md (project text: not the person's, not the harness's):"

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
}

// projectFile reads the place's workspace.md files (at a fresh make) or takes what was recorded
// (at a place found again), adds the checks they declare to the engine and prepares the body and
// the notes of the statement. derived and configured are the names the shipped checks and the
// person's configuration have: a project may take neither.
func (s *session) projectFile(ctx context.Context, made workspace.Made, found bool, mode workspace.MakeMode, derived, configured []string) {
	o := s.srv.o
	if o.ProjectFileOff || s.engine == nil || s.child != nil {
		return
	}
	var kp keptProject
	if found {
		rec, ok := s.srv.keptChecks(made.ID)
		if !ok || rec.Project == nil {
			s.setProject([]string{"workspace.md: not read: this place was found again and the box has no record of what its files held when it was made"}, nil)
			return
		}
		kp = *rec.Project
		kp.Notes = append(slices.Clone(kp.Notes), "workspace.md: this place was found again, so the files are as they were when it was first made, not as they are now")
	} else {
		var rootHash string
		kp, rootHash = s.readProject(ctx, made, mode)
		s.mu.Lock()
		pre, preHash := s.preProject, s.preHash
		s.mu.Unlock()
		if pre && preHash != rootHash {
			kp.Notes = append(kp.Notes, "workspace.md changed while the place was made: the checks are from the place's copy, the services from the earlier one")
		}
		if kp.InForce && o.Services.Read == nil && o.Services.Project == nil {
			for _, f := range kp.Files {
				if f.Path == project.FileName && f.ServicesFile != "" {
					kp.Notes = append(kp.Notes, fmt.Sprintf("workspace.md names services (%s), but this box lists no images for services (services.images), so none were started", one1(clean.Text(f.ServicesFile))))
				}
			}
		}
		if b, _ := json.Marshal(kp); len(b) > maxKeptProject {
			// Too large to keep whole: the bodies stay, the checks do not survive a find.
			for i := range kp.Files {
				kp.Files[i].Checks, kp.Files[i].LanguageServers = nil, nil
			}
			kp.Dropped = true
		}
		s.srv.keepProject(made.ID, &kp)
		if kp.Dropped {
			again, _ := s.readProject(ctx, made, mode) // this make still has them
			kp.Files = again.Files
		}
	}
	notes := slices.Clone(kp.Notes)
	switch {
	case !kp.InForce && len(kp.Files) > 0:
		notes = append(notes, "workspace.md: its checks and services are not in force: "+kp.Why)
	case kp.Dropped && found:
		notes = append(notes, "workspace.md: its checks are not in force in this place found again: the files were too large to keep with it")
	case kp.InForce && len(kp.Files) > 0:
		named, mnotes := project.Merge(kp.Files, derived, configured)
		for _, n := range mnotes {
			notes = append(notes, "workspace.md: "+one1(clean.Text(n)))
		}
		add := map[string]check.Check{}
		for _, n := range named {
			ck := check.FromProject(n)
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
	s.setProject(notes, bodyNotes(kp.Files))
}

func (s *session) setProject(notes, body []string) {
	s.mu.Lock()
	s.projNotes, s.projBody = notes, body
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
	fsys := s.v.FS()
	paths, rep, err := project.Find(ctx, fsys, project.FindOptions{})
	if err != nil {
		kp.Notes = append(kp.Notes, "workspace.md: not read: the place's files could not be searched")
		return kp, ""
	}
	for _, sk := range rep.Skipped {
		kp.Notes = append(kp.Notes, fmt.Sprintf("workspace.md: %q was not read: %s", one1(clean.Text(sk.Path)), one1(clean.Text(sk.Reason))))
	}
	if rep.DirsCut || rep.EntriesCut {
		kp.Notes = append(kp.Notes, "workspace.md: the search for files stopped short, so one may be missing")
	}
	rootHash := ""
	for _, p := range paths {
		data, err := readBounded(fsys, p)
		if p == project.FileName && err == nil {
			sum := sha256.Sum256(data)
			rootHash = hex.EncodeToString(sum[:])
		}
		if err != nil {
			kp.Notes = append(kp.Notes, fmt.Sprintf("workspace.md: %q was not read", one1(clean.Text(p))))
			continue
		}
		f, notes, err := workspacemd.Read(p, data)
		for _, n := range notes {
			kp.Notes = append(kp.Notes, "workspace.md: "+one1(clean.Text(n)))
		}
		if err != nil {
			kp.Notes = append(kp.Notes, "workspace.md: "+one1(clean.Text(err.Error()))+"; the file contributes nothing")
			continue
		}
		kp.Files = append(kp.Files, f)
	}
	return kp, rootHash
}

// readBounded reads name from fsys, at most workspacemd.MaxInputBytes (a larger file is
// returned whole enough for Read to refuse it).
func readBounded(fsys fs.FS, name string) ([]byte, error) {
	f, err := fsys.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, workspacemd.MaxInputBytes+1))
}

// bodyNotes are the files' bodies as the lines of a statement's notes: a header for each
// file that has a body and its lines, each prefixed so it cannot pass for a line of the
// statement. All together they are at most maxProjectBodies bytes and maxBodyNotes lines.
func bodyNotes(files []project.File) []string {
	var out []string
	total, first, left := 0, true, false
	for _, f := range files {
		blk := project.BodyBlock(f, maxProjectBody)
		if blk == "" {
			continue
		}
		if total+len(blk) > maxProjectBodies {
			left = true
			continue
		}
		total += len(blk)
		head := "From " + one1(clean.Text(f.Path)) + ":"
		if first {
			head, first = rootHeader, false
		}
		out = append(out, head)
		out = append(out, strings.Split(blk, "\n")...)
	}
	if len(out) > maxBodyNotes {
		out, left = out[:maxBodyNotes], true
	}
	if left {
		out = append(out, "(some of the project's text is left out here: read it in the workspace.md files of the place)")
	}
	return out
}

// keepProject adds the project record to the place's kept record.
func (r *Server) keepProject(id string, kp *keptProject) {
	rec, _ := r.keptChecks(id)
	rec.Project = kp
	r.storeKept(id, rec)
}
