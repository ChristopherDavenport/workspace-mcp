// Package place says where a workspace's tools act, as the place statement of
// agentworkspace's RFC 0001 §13 has it: Render writes a statement as the plain
// text a model reads, Declared reads the ecosystems a project declares from its
// files, and Observe reads the toolchains on the place's path. The statement
// itself, its members and the merge of a maker's word with the place's own are
// agentworkspace's (Place, MergePlace).
//
// Render is fixed: the same statement renders the same text in every program
// that uses this package, so the same place reads the same to every model. A
// statement's text that a project or the place itself wrote (a note, a version,
// a name) is made one line, stripped of control characters and capped, so
// nothing in it can add a line to the model's instructions.
package place

import (
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	workspace "github.com/ChristopherDavenport/agentworkspace"
)

// textCap is the most bytes of one text a statement's text is cut to.
const textCap = 200

// heading is the first line of a rendered statement.
const heading = "The place you work in:"

// Render is p as the plain text a model reads: the heading, then one line
// per member present, in the RFC's order (isolation, network, files, secrets,
// limits, ecosystems, toolchains, notes), each naming its source in brackets.
// An absent member is left out, and a statement with no member renders "".
// Render reads p and does not change it, and it gives the same text for the
// same statement.
func Render(p workspace.Place) string {
	var lines []string
	add := func(s string) { lines = append(lines, s) }

	if i := p.Isolation; i != nil {
		parts := []string{"runtime " + clean(string(i.Runtime))}
		if i.User != "" {
			parts = append(parts, "user "+clean(i.User))
		}
		if i.Reach != "" {
			parts = append(parts, "reach "+clean(string(i.Reach)))
		}
		add(label("Isolation", i.Source) + ": " + strings.Join(parts, "; ") + ".")
	}
	if n := p.Network; n != nil {
		add(label("Network", n.Source) + ": " + network(n))
	}
	if f := p.Files; f != nil {
		if len(f.Mounts) == 0 {
			add(label("Files", f.Source) + ": none.")
		} else {
			var mounts []string
			for _, m := range f.Mounts {
				mounts = append(mounts, clean(m.Path)+" ("+clean(string(m.Access))+", "+clean(string(m.Role))+")")
			}
			add(label("Files", f.Source) + ": " + strings.Join(mounts, ", ") + ".")
		}
	}
	if s := p.Secrets; s != nil {
		if len(s.Names) == 0 {
			add(label("Secrets", s.Source) + ": none.")
		} else {
			var names []string
			for _, n := range s.Names {
				names = append(names, clean(n))
			}
			add(label("Secrets", s.Source) + ": names " + strings.Join(names, ", ") + "; the values are not shown.")
		}
	}
	if l := p.Limits; l != nil {
		var parts []string
		if l.CPUs != 0 {
			parts = append(parts, "cpus "+strconv.FormatFloat(l.CPUs, 'f', -1, 64))
		}
		if l.MemoryBytes != 0 {
			parts = append(parts, "memory "+strconv.FormatInt(l.MemoryBytes, 10)+" bytes")
		}
		if l.PIDs != 0 {
			parts = append(parts, "pids "+strconv.Itoa(l.PIDs))
		}
		if len(parts) == 0 {
			add(label("Limits", l.Source) + ": none stated.")
		} else {
			add(label("Limits", l.Source) + ": " + strings.Join(parts, ", ") + ".")
		}
	}
	for _, e := range p.Ecosystems {
		add(ecosystemLine(e))
	}
	// Toolchains are observed, and a line names one source, so the items of
	// each source share a line in the order they came.
	var sources []workspace.Source
	bySource := map[workspace.Source][]string{}
	for _, t := range p.Toolchains {
		if _, ok := bySource[t.Source]; !ok {
			sources = append(sources, t.Source)
		}
		bySource[t.Source] = append(bySource[t.Source], clean(t.Name)+" "+clean(t.Version))
	}
	for _, s := range sources {
		add(label("Toolchains", s) + ": " + strings.Join(bySource[s], "; ") + ".")
	}
	for _, n := range p.Notes {
		text := clean(n.Text)
		if text == "" {
			continue
		}
		add(label("Note", n.Source) + ": " + sentence(text))
	}

	if len(lines) == 0 {
		return ""
	}
	return heading + "\n" + strings.Join(lines, "\n")
}

// network is the network member's text, after its label.
func network(n *workspace.Network) string {
	switch n.Mode {
	case workspace.NetworkNone:
		return "none; nothing outside the place is reachable."
	case workspace.NetworkAllow:
		var hosts []string
		for _, h := range n.Hosts {
			hosts = append(hosts, clean(h))
		}
		return "allow to the hosts " + strings.Join(hosts, ", ") + "; nothing else is reachable."
	case workspace.NetworkHost:
		return "host; the place shares the user's own network."
	}
	return clean(string(n.Mode)) + "."
}

// ecosystemLine is one ecosystem's line: its name, how it was detected, its
// caches, whether it runs offline and its after-fetch step. A cache's warm or
// cold state is stated only for an observed ecosystem, since a made or declared
// one does not know it, and offline is stated for a made one either way.
func ecosystemLine(e workspace.Ecosystem) string {
	var parts []string
	if e.Detected != "" {
		parts = append(parts, "detected by "+clean(e.Detected))
	}
	if len(e.Caches) > 0 {
		var caches []string
		for _, c := range e.Caches {
			s := clean(c.Path) + " (" + clean(string(c.Access))
			if e.Source == workspace.SourceObserved {
				if c.Warm {
					s += ", warm"
				} else {
					s += ", cold"
				}
			}
			caches = append(caches, s+")")
		}
		parts = append(parts, "caches "+strings.Join(caches, ", "))
	}
	switch {
	case e.Source == workspace.SourceMade && e.Offline:
		parts = append(parts, "offline yes")
	case e.Source == workspace.SourceMade:
		parts = append(parts, "offline no")
	case e.Offline:
		parts = append(parts, "offline yes")
	}
	if e.AfterFetch != "" {
		parts = append(parts, "after fetch: "+clean(e.AfterFetch))
	}
	line := label("Ecosystem "+clean(e.Name), e.Source)
	if len(parts) == 0 {
		return line + "."
	}
	return line + ": " + strings.Join(parts, "; ") + "."
}

// label is a member's name with its source in brackets, such as "Network
// [made]".
func label(member string, src workspace.Source) string {
	return member + " [" + clean(string(src)) + "]"
}

// sentence is text with a full stop after it, unless it already ends one.
func sentence(text string) string {
	if strings.ContainsAny(text[len(text)-1:], ".!?") {
		return text
	}
	return text + "."
}

// clean is s as one line of a statement's text: control characters, format
// characters and runs of white space become single spaces, invalid UTF-8
// becomes the replacement character, and the result is cut to textCap bytes
// at a character's end. It is idempotent, and "" when nothing is left.
func clean(s string) string {
	s = strings.ToValidUTF8(s, "\uFFFD")
	words := strings.FieldsFunc(s, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r) || unicode.Is(unicode.Cf, r)
	})
	out := strings.Join(words, " ")
	if len(out) <= textCap {
		return out
	}
	end := 0
	for i := range out {
		_, size := utf8.DecodeRuneInString(out[i:])
		if i+size > textCap {
			break
		}
		end = i + size
	}
	return strings.TrimRight(out[:end], " ")
}
