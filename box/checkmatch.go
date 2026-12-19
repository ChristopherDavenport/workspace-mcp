package box

import (
	"fmt"
	"path"
	"slices"
	"strings"

	workspace "github.com/ChristopherDavenport/agentworkspace"
)

// A faithful copy of agentworkspace's checkout pattern matching for a plan's
// Restore patterns (checkout/plan.go: parsePattern and matches, which are
// unexported), so the box refuses a write to exactly the paths a run restores.
// A change there must be made here, and the table in checkmatch_test.go is the
// maker's grammar: a literal path, **/name (a file name at any depth) or dir/**
// (everything under a directory), and no other wildcard.

// patternKind is how a restore pattern matches.
type patternKind int

const (
	patternLiteral patternKind = iota // a/b/c
	patternName                       // **/name
	patternUnder                      // dir/**
)

// restorePattern is one parsed pattern.
type restorePattern struct {
	text string
	kind patternKind
	body string
}

// parsePattern reads a pattern as the maker does: it refuses any wildcard
// other than **/ with a file name or /** after a directory, a .git element,
// and the placeholder {out}.
func parsePattern(field, p string) (restorePattern, error) {
	if strings.Contains(p, workspace.PlanOut) {
		return restorePattern{}, fmt.Errorf("%s %q: %s is for commands and environment only", field, p, workspace.PlanOut)
	}
	kind, body := patternLiteral, p
	switch {
	case strings.HasPrefix(p, "**/"):
		kind, body = patternName, strings.TrimPrefix(p, "**/")
		if strings.Contains(body, "/") {
			return restorePattern{}, fmt.Errorf("%s %q: **/ takes a file name, with no /", field, p)
		}
	case strings.HasSuffix(p, "/**"):
		kind, body = patternUnder, strings.TrimSuffix(p, "/**")
	}
	if body == "" || strings.ContainsAny(body, "*?[]{}") {
		return restorePattern{}, fmt.Errorf("%s %q: want a path, **/name or dir/**, with no other wildcard", field, p)
	}
	if slices.Contains(strings.Split(body, "/"), ".git") {
		return restorePattern{}, fmt.Errorf("%s %q names a .git element", field, p)
	}
	return restorePattern{text: p, kind: kind, body: body}, nil
}

// matches reports whether the location-relative path p is named by the pattern.
func (q restorePattern) matches(p string) bool {
	switch q.kind {
	case patternName:
		return path.Base(p) == q.body
	case patternUnder:
		return strings.HasPrefix(p, q.body+"/")
	}
	return p == q.body
}

// parsePatterns parses a plan's restore patterns.
func parsePatterns(field string, ps []string) ([]restorePattern, error) {
	out := make([]restorePattern, 0, len(ps))
	for _, p := range ps {
		q, err := parsePattern(field, p)
		if err != nil {
			return nil, err
		}
		out = append(out, q)
	}
	return out, nil
}
