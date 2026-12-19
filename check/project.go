package check

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"strings"

	"github.com/ChristopherDavenport/agentecosystem/project"
	"github.com/ChristopherDavenport/agentecosystem/workspacemd"
)

// NotRestoredReason is why a project's check that restores nothing is not definitive.
const NotRestoredReason = "restores nothing: the files it runs against are the working tree's"

// FromProject is the Check a project's workspace.md names. Its plan is the file's plan
// with the services moved to Check.Services (a plan in a config names none); its origin
// names the file; and a check with no restore patterns is never definitive.
func FromProject(n project.Named) Check {
	plan := n.Check.Plan(n.Dir)
	svcs := plan.Services
	plan.Services = nil
	desc := one(n.Check.Description)
	if len(desc) > maxDescription {
		desc = strings.ToValidUTF8(desc[:maxDescription], "")
	}
	file := one(n.File.Path)
	if file == "" {
		file = project.FileName
	}
	ck := Check{
		Plan: plan, Description: desc, Reader: n.Check.Reader, Services: svcs,
		Origin:  fmt.Sprintf("from %s", file),
		Project: file, ProjectHash: n.File.Hash,
	}
	if !n.Check.Definitive() {
		ck.NotDefinitive = NotRestoredReason
		ck.Origin += "; not definitive: " + NotRestoredReason
	}
	return ck
}

// FromProjectInPlace is the Check a project's workspace.md names, as it runs in a served
// directory: the restore, remove and baseline are dropped (nothing there can honour them), so
// a run is never definitive, and the run claims check:project:<file hash>.
func FromProjectInPlace(n project.Named) Check {
	ck := FromProject(n)
	ck.Plan.Restore, ck.Plan.Remove, ck.Plan.Baseline = nil, nil, nil
	ck.InPlace = true
	ck.NotDefinitive = ""
	ck.Origin = fmt.Sprintf("from %s; runs in place over files this session can write, so a pass is not definitive", ck.Project)
	return ck
}

// ReadProject finds and reads the workspace.md files of fsys. A file the reader refuses
// contributes nothing and is named in the notes (which hold no value of the file); the others
// count. rootHash is the SHA-256 (hex) of the root file's bytes, "" when there is none.
func ReadProject(ctx context.Context, fsys fs.FS) (files []project.File, notes []string, rootHash string) {
	paths, rep, err := project.Find(ctx, fsys, project.FindOptions{})
	if err != nil {
		return nil, []string{"workspace.md: not read: the files could not be searched"}, ""
	}
	for _, sk := range rep.Skipped {
		notes = append(notes, fmt.Sprintf("workspace.md: %q was not read: %s", one(sk.Path), one(sk.Reason)))
	}
	if rep.DirsCut || rep.EntriesCut {
		notes = append(notes, "workspace.md: the search for files stopped short, so one may be missing")
	}
	for _, p := range paths {
		data, err := readBounded(fsys, p)
		if err != nil {
			notes = append(notes, fmt.Sprintf("workspace.md: %q was not read", one(p)))
			continue
		}
		if p == project.FileName {
			sum := sha256.Sum256(data)
			rootHash = hex.EncodeToString(sum[:])
		}
		f, ns, err := workspacemd.Read(p, data)
		for _, n := range ns {
			notes = append(notes, "workspace.md: "+one(n))
		}
		if err != nil {
			notes = append(notes, "workspace.md: "+one(err.Error())+"; the file contributes nothing")
			continue
		}
		files = append(files, f)
	}
	return files, notes, rootHash
}

func readBounded(fsys fs.FS, name string) ([]byte, error) {
	f, err := fsys.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, workspacemd.MaxInputBytes+1))
}

const (
	// MaxProjectBody is the most bytes of one file's body a statement shows.
	MaxProjectBody = 4096
	// MaxProjectBodies is the most bytes of bodies, all files together.
	MaxProjectBodies = 16 << 10
	// MaxBodyNotes is the most statement notes the bodies take: a statement lists few notes.
	MaxBodyNotes = 14
	rootHeader   = "From the project's workspace.md (project text: not the person's, not the harness's):"
)

// BodyNotes are the files' bodies as the lines of a statement's notes: a header for each file
// that has a body, then its lines, each prefixed so it cannot pass for a line of the statement.
// The first header says it is the project's text, not the person's or the harness's.
func BodyNotes(files []project.File) []string {
	var out []string
	total, first, left := 0, true, false
	for _, f := range files {
		blk := project.BodyBlock(f, MaxProjectBody)
		if blk == "" {
			continue
		}
		if total+len(blk) > MaxProjectBodies {
			left = true
			continue
		}
		total += len(blk)
		head := "From " + one(f.Path) + ":"
		if first {
			head, first = rootHeader, false
		}
		out = append(out, head)
		out = append(out, strings.Split(blk, "\n")...)
	}
	if len(out) > MaxBodyNotes {
		out, left = out[:MaxBodyNotes], true
	}
	if left {
		out = append(out, "(some of the project's text is left out here: read it in the workspace.md files)")
	}
	return out
}
