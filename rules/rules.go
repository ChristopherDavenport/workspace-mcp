// Package rules says how a policy rule's specifier is matched against a call of
// a tool this module serves: bash(git status:*) by the command, write(docs/**) by
// the path, check(check:run:*) by the subject the tool's facts claim names.
//
// It is a table and not something a server states. A rule then means the same
// whether or not the server runs, a deny among them, which could not be read
// while the server that explains it is away, and no server's word decides what a
// person's rule covers.
//
// What a call is matched as, its subjects (a bash line's commands, where a path
// leads), is the tool's own facts claim, which agentpolicy reads.
package rules

import (
	"encoding/json"
	"strings"

	"github.com/ChristopherDavenport/agentpolicy"
)

// bySubject are the tools matched by their claim's subject.
var bySubject = []string{
	"check", "check_status", "check_output",
	"services", "service_logs", "service_restart",
	"language_server", "definition", "references", "hover", "symbols", "rename", "diagnostics",
	"make", "return", "abandon", "status", "discards", "sweep", "fetch",
	"derive", "reopen", "bring", "land", "drop", "derived",
}

// Matchers are the matchers of the named tools, of every tool this module serves
// when none is named, for agentpolicy.Build. A name it does not know is left out,
// and a rule with a specifier for it is then an error of Build's.
func Matchers(names ...string) map[string]agentpolicy.ToolMatcher {
	all := map[string]agentpolicy.ToolMatcher{
		"bash": {Match: agentpolicy.GlobMatcher("command")},
		// What a start runs is claimed as bash's.
		"background": {Match: agentpolicy.GlobMatcher("action")},
	}
	// A search is matched on where it looks, "." when it does not say.
	for _, name := range []string{"read", "write", "edit", "glob", "grep", "ls"} {
		all[name] = agentpolicy.ToolMatcher{Match: Path}
	}
	for _, name := range bySubject {
		all[name] = agentpolicy.ToolMatcher{Match: Subject}
	}
	if len(names) == 0 {
		return all
	}
	out := make(map[string]agentpolicy.ToolMatcher, len(names))
	for _, name := range names {
		if m, ok := all[name]; ok {
			out[name] = m
		}
	}
	return out
}

var pathGlob = agentpolicy.GlobMatcher("path")

// Path matches a call's path, relative to the workspace, as a glob
// ([agentpolicy.GlobMatcher]). A specifier that starts with ci: is matched
// without regard to case, for a rule about secrets: .ENV is .env to some file
// systems.
func Path(spec string, args json.RawMessage) bool {
	rest, ci := strings.CutPrefix(spec, "ci:")
	if !ci {
		return pathGlob(spec, args)
	}
	// A map, and not a struct: the key is path spelled so, and a null path is "",
	// both as the glob without ci: reads it.
	var a map[string]json.RawMessage
	var path string
	if json.Unmarshal(args, &a) != nil || json.Unmarshal(a["path"], &path) != nil {
		return false
	}
	lower, _ := json.Marshal(map[string]string{"path": strings.ToLower(path)})
	return pathGlob(strings.ToLower(rest), lower)
}

// Subject matches a claim's subject: a specifier that ends in :* is a prefix of
// it, the colon included, so a:* is not ab; any other is the whole.
func Subject(spec string, args json.RawMessage) bool {
	var a struct {
		Subject *string `json:"subject"`
	}
	if json.Unmarshal(args, &a) != nil || a.Subject == nil {
		return false
	}
	if p, ok := strings.CutSuffix(spec, "*"); ok && strings.HasSuffix(p, ":") {
		return strings.HasPrefix(*a.Subject, p)
	}
	return *a.Subject == spec
}
