package check

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/ChristopherDavenport/agentecosystem/checks"
	workspace "github.com/ChristopherDavenport/agentworkspace"

	"github.com/ChristopherDavenport/workspace-mcp/tools"
)

const (
	maxFoundProjects = 16
	findTimeout      = 10 * time.Second
)

// projectFound is what a search for one directory's project found.
type projectFound struct {
	dir    string           // the project's, "." the root; "" when none was found
	checks map[string]Check // by name
	notes  []string         // why none was found, or what was left out
}

func nothing(why string) projectFound { return projectFound{notes: []string{why}} }

// findIn looks for dir's project, asking git about dir before anything of the
// project is read. Its checks run the programs look gives.
func findIn(ctx context.Context, f *tools.Files, enabled []string, look func(string) (string, error), root, dir string) projectFound {
	fsys := f.Workspace().FS()
	if fi, err := fs.Stat(fsys, dir); err != nil || !fi.IsDir() {
		return nothing("there is no such directory in the workspace")
	}
	switch _, err := tools.GitTop(ctx, f, dir); {
	case errors.Is(err, tools.ErrTreeIgnored):
		return nothing("the repository ignores the directory, so no checks are looked for")
	case errors.Is(err, tools.ErrTreeWithheld):
		return nothing("the repository's configuration would run a program or move its work tree, so no checks are looked for")
	case errors.Is(err, tools.ErrNotRepo), errors.Is(err, tools.ErrOutside):
		return nothing("the directory is in no git repository of the workspace, so no checks are looked for")
	case errors.Is(err, tools.ErrNoGit):
		return nothing("git is not installed, so no checks are looked for")
	case err != nil:
		return nothing("the directory could not be looked at")
	}
	ds, rep, err := checks.Locate(ctx, fsys, dir, checks.Options{Enabled: enabled})
	if err != nil {
		return nothing("the directory could not be looked at")
	}
	out := projectFound{checks: map[string]Check{}, notes: SkippedNotes(rep)}
	if len(ds) == 0 {
		if len(out.notes) == 0 {
			return nothing("no project of the enabled ecosystems holds the directory")
		}
		return out
	}
	out.dir = path.Clean(ds[0].Dir)
	// The directory goes into the run's subject, which a rule must read as it is.
	if one(out.dir) != out.dir || strings.ContainsAny(out.dir, "*?():") {
		return nothing("the project's directory cannot be named in a permission rule, so its checks are not added")
	}
	found := time.Now().UTC().Format("2006-01-02 15:04")
	for _, d := range ds {
		ck := FromDerived(d, true)
		ck.Found = out.dir + ":" + d.Default.Kind
		ck.Origin += "; found when its directory was asked about, at " + found + " UTC, its tests listed then and not at the start"
		out.checks[d.Name] = ck
	}
	if err := ValidateInPlace(out.checks); err != nil {
		return nothing("the checks are not offered: " + one(err.Error()))
	}
	var refused []string
	out.checks, refused = resolvePrograms(out.checks, look, root, linkedDirs(f, out.checks)...)
	out.notes = append(out.notes, refused...)
	return out
}

// lookUpShipped looks up the programs of the shipped checks of the ecosystems.
func lookUpShipped(ecosystems []string, look func(string) (string, error)) {
	for eco, defs := range checks.Shipped() {
		if !slices.Contains(ecosystems, eco) && !slices.Contains(ecosystems, "all") {
			continue
		}
		for _, d := range defs {
			for _, c := range slices.Concat(d.Plan.Build, d.Plan.Run) {
				if len(c.Argv) > 0 && !strings.Contains(c.Argv[0], "/") {
					_, _ = look(c.Argv[0])
				}
			}
		}
	}
}

// runsIn says whether a command of p runs in dir itself.
func runsIn(p workspace.Plan, dir string) bool {
	return slices.ContainsFunc(slices.Concat(p.Build, p.Run), func(c workspace.PlanCommand) bool {
		return path.Clean(c.Dir) == dir
	})
}

// derivedIn says whether cs hold a check derived from a project in dir.
func derivedIn(cs map[string]Check, dir string) bool {
	for _, c := range cs {
		if c.Ecosystem != "" && c.Project == "" && runsIn(c.Plan, dir) {
			return true
		}
	}
	return false
}

// find searches for the project of dir, a clean path, unless dir's own is known,
// and keeps its checks. No lock is held for the search.
func (e *Engine) find(ctx context.Context, dir string) projectFound {
	if !fs.ValidPath(dir) {
		return nothing("dir is a path inside the workspace, relative to its root")
	}
	if cs, _ := e.snapshot(); derivedIn(cs, dir) {
		return projectFound{}
	}
	ctx, cancel := context.WithTimeout(ctx, findTimeout)
	defer cancel()
	f := e.o.find(ctx, dir)
	if f.dir == "" && ctx.Err() != nil {
		return nothing("looking for the directory's checks took too long, so none were added")
	}
	return e.keep(f)
}

// keep adds the checks of a project the engine does not know, making room by
// dropping the oldest found one with no check running.
func (e *Engine) keep(f projectFound) projectFound {
	e.mu.Lock()
	defer e.mu.Unlock()
	if f.dir == "" || derivedIn(e.checks, f.dir) {
		return f
	}
	var names []string
	for _, n := range slices.Sorted(maps.Keys(f.checks)) {
		_, has := e.checks[n]
		if at, was := e.bound[n]; has || was && at != f.dir {
			f.notes = append(f.notes, n+" is already the name of another check, so this one is not added")
			continue
		}
		names = append(names, n)
	}
	if len(names) == 0 {
		return f
	}
	if len(e.found) == maxFoundProjects {
		_, _, running := e.st.snapshot()
		i := slices.IndexFunc(e.found, func(ns []string) bool {
			return !slices.ContainsFunc(ns, func(n string) bool { return running[n] })
		})
		if i < 0 {
			f.notes = append(f.notes, "every found project has a check running, so none of this one's were added")
			return f
		}
		for _, n := range e.found[i] {
			delete(e.checks, n)
			delete(e.told, n)
			e.st.forget(n)
		}
		f.notes = append(f.notes, "dropped to make room, and found again by asking for their directory: "+strings.Join(e.found[i], ", "))
		e.found = slices.Delete(e.found, i, i+1)
	}
	for _, n := range names {
		e.checks[n], e.bound[n] = f.checks[n], f.dir
	}
	e.found = append(e.found, names)
	e.names = slices.Sorted(maps.Keys(e.checks))
	return f
}

// forget drops what is kept of a check's runs by name, but not a numbered run.
func (st *checkState) forget(name string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	delete(st.lastRun, name)
	delete(st.lastAttempt, name)
}
