package check

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"path"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/ChristopherDavenport/agentecosystem/project"
	"github.com/ChristopherDavenport/agentecosystem/workspacemd"
	workspace "github.com/ChristopherDavenport/agentworkspace"

	"github.com/ChristopherDavenport/workspace-mcp/internal/clean"
)

// NotRestoredReason is why a project's check that restores nothing is not definitive.
const NotRestoredReason = "restores nothing: the files it runs against are the working tree's"

// FromProject is the Check a project's workspace.md names. derived are the checks the
// ecosystems have for the tree: where a command runs in (or under) a detected project's
// directory, the environment the shipped check sets for that project wins over the
// file's own env for the same key (see LayerEcosystemEnv). Its plan is the file's plan
// with the services moved to Check.Services (a plan in a config names none); its origin
// names the file; and a check with no restore patterns is never definitive.
func FromProject(n project.Named, derived []Derived) Check {
	plan := n.Check.Plan(n.Dir)
	LayerEcosystemEnv(&plan, derived)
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
func FromProjectInPlace(n project.Named, derived []Derived) Check {
	ck := FromProject(n, derived)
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

// ProjectTexts are the files' bodies as the statement's project_text member: one item for
// each file with a body, the root file first and then by path, the body cleaned (newlines
// and tabs kept) and clipped to the member's bound on a rune boundary, Clipped saying so.
// Items stop when the count or the total bound is reached; leftOut is how many files' text
// was not added.
func ProjectTexts(files []project.File) (items []workspace.ProjectText, leftOut int) {
	sorted := slices.Clone(files)
	slices.SortStableFunc(sorted, func(a, b project.File) int {
		ar, br := a.Path == project.FileName, b.Path == project.FileName
		switch {
		case ar && !br:
			return -1
		case br && !ar:
			return 1
		}
		return strings.Compare(a.Path, b.Path)
	})
	total, full := 0, false
	for _, f := range sorted {
		text, clipped := bodyText(f.Body, workspace.MaxProjectTextBytes)
		if text == "" {
			continue
		}
		if full || len(items) >= workspace.MaxProjectTexts || total+len(text) > workspace.MaxProjectTextTotal {
			full = true
			leftOut++
			continue
		}
		total += len(text)
		items = append(items, workspace.ProjectText{Source: workspace.SourceDeclared, Path: f.Path, Text: text, Clipped: clipped})
	}
	return items, leftOut
}

// bodyText is a body cleaned for the member (CRLF to LF, no control or bidirectional
// character but newline and tab), cut to max bytes at a rune's end, with trailing white
// space dropped; "" when nothing is left.
func bodyText(body string, max int) (string, bool) {
	body = strings.ReplaceAll(strings.ToValidUTF8(body, ""), "\r\n", "\n")
	body = clean.Text(body)
	body = strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Cf, r) || r == '\u2028' || r == '\u2029' {
			return -1
		}
		return r
	}, body)
	clipped := false
	if len(body) > max {
		end := 0
		for i, r := range body {
			if i+utf8.RuneLen(r) > max {
				break
			}
			end = i + utf8.RuneLen(r)
		}
		body, clipped = body[:end], true
	}
	body = strings.TrimRight(body, " \t\n")
	if strings.TrimSpace(body) == "" {
		return "", false
	}
	return body, clipped
}

// LayerEcosystemEnv sets, on each command of plan that runs in or under the directory of a
// derived (shipped) check, the environment that check's plan sets, over the command's own
// for the same key: a project's env cannot undo what the ecosystem fixes (the Go checks
// pin GOTOOLCHAIN, GOFLAGS and GOENV). The deepest matching project is used. Keys the
// ecosystem does not set stay as the file wrote them.
func LayerEcosystemEnv(plan *workspace.Plan, derived []Derived) {
	shipped := func(d Derived) map[string]string {
		out := map[string]string{}
		for _, list := range [][]workspace.PlanCommand{d.Default.Plan.Build, d.Default.Plan.Run} {
			for _, c := range list {
				maps.Copy(out, c.Env)
			}
		}
		return out
	}
	under := func(dir, root string) bool {
		dir, root = path.Clean("/"+dir), path.Clean("/"+root)
		return dir == root || root == "/" || strings.HasPrefix(dir, root+"/")
	}
	layer := func(list []workspace.PlanCommand) {
		for i := range list {
			best := -1
			for j, d := range derived {
				if under(list[i].Dir, d.Dir) && (best < 0 || len(path.Clean("/"+d.Dir)) > len(path.Clean("/"+derived[best].Dir))) {
					best = j
				}
			}
			if best < 0 {
				continue
			}
			env := shipped(derived[best])
			if len(env) == 0 {
				continue
			}
			merged := maps.Clone(list[i].Env)
			if merged == nil {
				merged = map[string]string{}
			}
			maps.Copy(merged, env)
			list[i].Env = merged
		}
	}
	layer(plan.Build)
	layer(plan.Run)
}
