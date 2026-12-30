package box

import (
	"fmt"
	"regexp"
	"strings"

	workspace "github.com/ChristopherDavenport/agentworkspace"

	placetext "github.com/ChristopherDavenport/workspace-mcp/place"
)

// maxRefusedHosts is how many hosts a failed fetch names.
const maxRefusedHosts = 5

// refusedWithin is how many lines after its URL the refusal of a tool that prints them
// apart may stand: cargo's for a git dependency is the seventh.
const refusedWithin = 8

// refusedURL takes the host of a URL on a port an entry of fetch_allow opens. The host
// ends at the port or the path, so one with user information, whose host stands after
// the @, does not match.
const refusedURL = `https?://([A-Za-z0-9.-]+)(?::80|:443)?`

// refusal is how an ecosystem's tool prints that the proxy answered 403, seen by running
// each against one that does. None prints the proxy's own words.
type refusal struct {
	// url is the line that names the URL.
	url *regexp.Regexp
	// then is the later line that says it was refused; nil where url says both.
	then *regexp.Regexp
	// not is a line that holds words of a dependency's own, whatever else it holds.
	not *regexp.Regexp
}

var refusals = map[string]refusal{
	"go":  {url: regexp.MustCompile(`\bGet "` + refusedURL + `/[^"\s]*": Forbidden$`), not: regexp.MustCompile(`is deprecated:|retracted`)},
	"npm": {url: regexp.MustCompile(`^npm (?:error|ERR!) 403 403 Forbidden - GET ` + refusedURL + `/\S*$`)},
	// The spaces around pnpm's code are thin ones, which \s is not.
	"pnpm":  {url: regexp.MustCompile(`^[\s\p{Z}]*ERR_PNPM_FETCH_403[\s\p{Z}]+GET ` + refusedURL + `/\S*: Forbidden - 403$`)},
	"cargo": {url: regexp.MustCompile("^\\s*(?:failed to download from `|unable to update )" + refusedURL + "/\\S*$"), then: regexp.MustCompile(`CONNECT tunnel failed, response 403\b`)},
	"uv":    {url: regexp.MustCompile("Failed to fetch: `" + refusedURL + "/[^`\\s]*`$"), then: regexp.MustCompile(`tunnel error: unsuccessful$`)},
}

// nameRefused adds to a failed fetch the hosts at which it may have been refused, and the
// setting that allows one, neither of which the tool's output says. The proxy's own record
// is its sidecar's log, which does not reach a FetchResult, so the hosts are read from the
// output. What the project holds can shape that output: hence only the tools' own forms,
// only hosts the ecosystem's fetch may not reach already, and words that claim no more.
func (s *Server) nameRefused(r *workspace.FetchResult, ecosystem string) {
	form, ok := refusals[ecosystem]
	if r.Failed == "" || !ok {
		return
	}
	seen := map[string]bool{} // the hosts not to name, or named
	known := false
	for _, e := range s.o.Ecosystems {
		if e.Name() != ecosystem {
			continue
		}
		req, err := e.Dependencies(".", nil)
		if err != nil {
			return
		}
		known = true
		for _, h := range req.Hosts {
			seen[h] = true
		}
	}
	if !known {
		return
	}
	var hosts []string
	more := 0
	last := "" // the host of the last URL line, until a line says it was refused
	left := 0  // how many lines that may still take
	for line := range strings.Lines(r.Output) {
		line = strings.TrimRight(line, "\r\n")
		if form.not != nil && form.not.MatchString(line) {
			continue
		}
		if m := form.url.FindStringSubmatch(line); m != nil {
			last, left = strings.ToLower(m[1]), refusedWithin
		} else if left--; left < 0 {
			last = ""
		}
		if last == "" || form.then != nil && !form.then.MatchString(line) {
			continue
		}
		h := last
		last = ""
		if seen[h] || placetext.CheckFetchHost(h) != nil {
			continue
		}
		seen[h] = true
		if len(hosts) == maxRefusedHosts {
			more++
			continue
		}
		hosts = append(hosts, h)
	}
	if len(hosts) == 0 {
		return
	}
	named := strings.Join(hosts, ", ")
	if more > 0 {
		named += fmt.Sprintf(" and %d more", more)
	}
	r.Failed += fmt.Sprintf(`. By its output, which the project's files can shape, the fetch may have been refused at %s, which a %s fetch may not reach. Only the person can allow a host, under "%s" in fetch_allow of their box config, and should allow only one they know; a place made after that reaches it.`,
		named, ecosystem, ecosystem)
}
