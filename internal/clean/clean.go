// Package clean cleans text that a server or a project wrote before a model reads it.
package clean

import "strings"

// Text is s without what could forge or hide the structure of a result: C0 controls but
// tab and newline, DEL, C1 controls, and the bidi controls U+202A to U+202E and U+2066
// to U+2069.
func Text(s string) string {
	if !strings.ContainsFunc(s, Unwanted) {
		return s
	}
	return strings.Map(func(r rune) rune {
		if Unwanted(r) {
			return -1
		}
		return r
	}, s)
}

// Unwanted says whether r is one of the characters Text drops.
func Unwanted(r rune) bool {
	switch {
	case r == '\t' || r == '\n':
		return false
	case r < 0x20, r == 0x7f, r >= 0x80 && r <= 0x9f:
		return true
	case r >= 0x202a && r <= 0x202e, r >= 0x2066 && r <= 0x2069:
		return true
	}
	return false
}

// Prefix is what every line of a block of such text begins with, so that only a
// tool's own words begin a line.
const Prefix = "  | "

// Block is text cleaned, its lines each prefixed.
func Block(text string) string {
	lines := strings.Split(strings.TrimRight(Text(text), "\n"), "\n")
	for i, l := range lines {
		lines[i] = Prefix + l
	}
	return strings.Join(lines, "\n")
}
