// Package clean cleans text that a server or a project wrote before a model reads it.
package clean

import (
	"strings"
	"unicode/utf8"
)

// Text is s without what could forge or hide the structure of a result: C0 controls but
// tab and newline, DEL, C1 controls, and the characters that change the direction text is
// read in (U+061C, U+200E, U+200F, U+202A to U+202E and U+2066 to U+2069). A byte that is
// not UTF-8 becomes U+FFFD: a terminal set for 8-bit controls takes a raw 0x9b as the
// start of a sequence.
func Text(s string) string {
	if !strings.ContainsFunc(s, Unwanted) && utf8.ValidString(s) {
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
	case r == 0x061c, r == 0x200e, r == 0x200f, r >= 0x202a && r <= 0x202e, r >= 0x2066 && r <= 0x2069:
		return true
	}
	return false
}

// Partial is how many bytes at the end of b begin a character that b does not finish.
func Partial(b []byte) int {
	for i := len(b) - 1; i >= 0 && i > len(b)-utf8.UTFMax; i-- {
		if utf8.RuneStart(b[i]) {
			if utf8.FullRune(b[i:]) {
				return 0
			}
			return len(b) - i
		}
	}
	return 0
}

// Range is s, bytes read from a place in a longer text, without the characters it
// begins or ends inside.
func Range(s string) string {
	for range utf8.UTFMax - 1 {
		if s != "" && !utf8.RuneStart(s[0]) {
			s = s[1:]
		}
	}
	return s[:len(s)-Partial([]byte(s[max(0, len(s)-utf8.UTFMax):]))]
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
