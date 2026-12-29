package check

import (
	"context"
	"fmt"
	"io/fs"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/ChristopherDavenport/agentecosystem/checks"
)

// Derived is a check an ecosystem has for a project, as agentecosystem derives it.
type Derived = checks.Derived

// Expected are the tests of a package that a derived check holds a run to.
type Expected = checks.Expected

// EcosystemOptions say which checks DiscoverEcosystem derives.
type EcosystemOptions struct {
	// Enabled are the ecosystems (go, rust, typescript, python), or "all". None is none.
	Enabled []string
	// Kinds restricts the kinds ("test", "vet"); none is every kind.
	Kinds []string
}

// DiscoverEcosystem derives the checks of the projects in fsys by their marker files. It
// reads directory entries alone and runs nothing. fsys is the tree to derive from: a
// place's as it was made, or the served directory.
func DiscoverEcosystem(ctx context.Context, fsys fs.FS, o EcosystemOptions) ([]Derived, checks.Report, error) {
	if len(o.Enabled) == 0 {
		return nil, checks.Report{}, nil
	}
	return checks.Discover(ctx, fsys, checks.Options{Enabled: o.Enabled, Kinds: o.Kinds})
}

// SkippedNotes say which projects were found and get no check, and why. A directory is the
// tree's text: each note is one cleaned line.
func SkippedNotes(rep checks.Report) []string {
	var out []string
	for _, s := range rep.Skipped {
		out = append(out, "ecosystem checks: no check for "+ClipNote(one(s)))
	}
	return out
}

// FromDerived is the Check a derived one makes. In a made place (inPlace false) the
// plan is the ecosystem's, the tests restored from the pin, and the ecosystem's setup
// (the install of a Node or a uv project) goes before its build step; in place the setup is dropped
// and never run, since it may delete what the person has there (npm ci removes
// node_modules), and the restore, the remove and the baseline are dropped, since nothing there can honour them, and the
// words say the check runs the tests as they are now and a pass is not definitive.
// refuse_writes stays off in both: restoring protects the tests, and a user who wants the
// write guard names the same check in config with refuse_writes.
func FromDerived(d Derived, inPlace bool) Check {
	plan := d.Default.Plan
	dir := d.Dir
	if dir == "" {
		dir = "."
	}
	// A directory and an ecosystem name come from the tree or a library: one line, cleaned,
	// the directory quoted.
	origin := fmt.Sprintf("from the %s project in %q", one(d.Ecosystem), one(dir))
	var notes []string
	var setup int
	if inPlace {
		plan.Restore, plan.Remove, plan.Baseline = nil, nil, nil
		origin += "; runs your tests as they are now; nothing is restored, so a pass is not definitive"
		if len(d.Default.Setup) > 0 {
			origin += "; nothing is installed first (a made place runs " + ClipNote(one(strings.Join(d.Default.Setup[0].Argv, " "))) + ")"
		}
	} else {
		if setup = len(d.Default.Setup); setup > 0 {
			plan.Build = append(slices.Clone(d.Default.Setup), plan.Build...)
		}
		for _, n := range d.Notes {
			notes = append(notes, one(n))
		}
		if len(d.Default.Tests) > 0 {
			origin += "; your tests are restored from the commit you started at: " + strings.Join(d.Default.Tests, ", ")
		}
	}
	notes = append(notes, cleanAll(d.Default.ExpectNotes)...)
	desc := d.Default.Description
	if len(desc) > maxDescription {
		desc = clipStart(desc, maxDescription)
	}
	return Check{
		Plan: plan, Description: desc, Reader: d.Default.Reader,
		Ecosystem: one(d.Ecosystem), Origin: origin,
		Setup: setup, Unproven: cleanAll(d.Default.Unproven),
		Expect: d.Default.Expect, ExpectNotes: cleanAll(d.Default.ExpectNotes), Manifests: d.Default.Manifests, Notes: notes, InPlace: inPlace,
	}
}

// Merge is the configured checks with the derived ones added: a configured check
// replaces a derived one of the same name. A derived check that does not pass CheckChecks
// is left out and named in skipped.
func Merge(configured map[string]Check, derived []Derived, inPlace bool) (merged map[string]Check, skipped []string) {
	merged = maps.Clone(configured)
	if merged == nil {
		merged = map[string]Check{}
	}
	for _, d := range derived {
		if _, ok := merged[d.Name]; ok {
			continue
		}
		ck := FromDerived(d, inPlace)
		if err := CheckChecks(map[string]Check{d.Name: ck}); err != nil {
			skipped = append(skipped, strconv.Quote(one(d.Name)))
			continue
		}
		merged[d.Name] = ck
	}
	slices.Sort(skipped)
	return merged, skipped
}

func cleanAll(in []string) []string {
	var out []string
	for _, n := range in {
		out = append(out, one(n))
	}
	return out
}
