package clean

import (
	"testing"
	"unicode/utf8"
)

func TestText(t *testing.T) {
	for _, tc := range []struct{ name, in, want string }{
		{"plain", "a\tb\nç é 語\n", "a\tb\nç é 語\n"},
		{"an escape sequence", "a\x1b[2Jb\r\a\x7f", "a[2Jb"},
		{"C1 controls", "a\u009b2Jb", "a2Jb"},
		{"a raw C1 byte", "a\x9b2Jb", "a\ufffd2Jb"},
		{"direction marks", "a\u061c\u200e\u200f\u202e\u2066b", "ab"},
		{"joiners are kept", "a\u200db", "a\u200db"},
	} {
		if got := Text(tc.in); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestRange(t *testing.T) {
	const s = "é語\U0001F600z"
	for from := range len(s) {
		for to := from; to <= len(s); to++ {
			got := Range(s[from:to])
			if !utf8.ValidString(got) || len(got) < to-from-6 {
				t.Errorf("[%d:%d]: %q", from, to, got)
			}
		}
	}
	if got := Range("plain"); got != "plain" {
		t.Errorf("%q", got)
	}
}
