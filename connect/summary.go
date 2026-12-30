package connect

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode"
)

// Summary is what was brought back in a few plain lines: each repository's
// landing or failure, the discards, the lost worktrees, the review items, the
// notes and what the checks say of it. "nothing to return" when there is none.
// The box's words are in it: a terminal cleans it first.
func (r BoxReturned) Summary() string {
	var lines []string
	for _, rp := range r.Repos {
		var line string
		if rp.Err == "" {
			head := rp.Head
			if len(head) > 12 {
				head = head[:12]
			}
			switch {
			case rp.Held:
				line = fmt.Sprintf("%s: held at %s", rp.Path, head)
			case rp.Branch == "":
				// Nothing landed: the repository's work is where it began.
				line = fmt.Sprintf("%s: no new work (at %s)", rp.Path, head)
			case rp.Commits == 1:
				line = fmt.Sprintf("%s: landed on %s at %s (1 commit)", rp.Path, rp.Branch, head)
			default:
				line = fmt.Sprintf("%s: landed on %s at %s (%d commits)", rp.Path, rp.Branch, head, rp.Commits)
			}
		} else {
			line = fmt.Sprintf("%s: not landed: %s", rp.Path, rp.Err)
			if rp.Retryable {
				line += " (retryable)"
			}
		}
		if rp.Bundle != "" {
			line += " bundle kept at " + rp.Bundle
		}
		if rp.Clone != "" {
			line += " clone kept at " + rp.Clone
		}
		lines = append(lines, line)
	}
	if r.Discards.Total > 0 {
		lines = append(lines, fmt.Sprintf("discarded %d files outside the repositories (%d bytes)", r.Discards.Total, r.Discards.Bytes))
	}
	if len(r.LostWorktrees) > 0 {
		lines = append(lines, "lost worktrees: "+strings.Join(r.LostWorktrees, ", "))
	}
	for _, item := range r.Review {
		lines = append(lines, fmt.Sprintf("review: %s: %s", item.Path, item.Reason))
	}
	lines = append(lines, r.Notes...)
	lines = append(lines, checkLines(r.Checks)...)
	if len(lines) == 0 {
		return "nothing to return"
	}
	return strings.Join(lines, "\n")
}

// checkLines are the lines a return says of its checks, one for each, and one
// for the heads it carried that no check covers. The words are the box's, made
// one short line each.
func checkLines(cs []BoxCheck) []string {
	var lines []string
	uncovered := map[string]bool{}
	for _, c := range cs {
		var line string
		switch c.State {
		case "none":
			line = fmt.Sprintf("check %s: not run, so the returned work is not verified by it", shortLine(c.Check))
		default:
			line = fmt.Sprintf("check %s: %s (run %d)", shortLine(c.Check), shortLine(c.State), c.LastRun)
			switch c.TreeIsRun {
			case "true":
				line += " on the tree returned"
			case "false":
				line += ", but the tree returned is not the tree it ran on: the work changed after it"
			default:
				line += "; whether the tree returned is the tree it ran on is not known"
			}
		}
		if len(c.Manifests) > 0 {
			var names []string
			for _, m := range c.Manifests {
				names = append(names, shortLine(m))
			}
			line += "; " + strings.Join(names, ", ") + " changed since the session started, so a pass may rest on that"
		}
		lines = append(lines, line)
		for _, u := range c.Uncovered {
			uncovered[shortLine(u.Path)] = true
		}
	}
	if len(uncovered) > 0 {
		lines = append(lines, "carried but not covered by any check: "+strings.Join(slices.Sorted(maps.Keys(uncovered)), ", "))
	}
	return lines
}

// shortLine is s with each control character made a space, cut to 120 bytes:
// it is the box's text, shown on a person's terminal.
func shortLine(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
	if len(s) > 120 {
		s = strings.ToValidUTF8(s[:120], "") + "..."
	}
	return s
}
