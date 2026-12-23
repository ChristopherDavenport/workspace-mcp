package tools

import (
	"strings"
	"testing"
	"time"
)

// A URL's credentials do not show in the running output of a redacted
// process wherever its writes split them, and nothing else is lost.
func TestARedactedOutputHidesASplitURL(t *testing.T) {
	const in = "a https://user:s3cret@host/x\nhttp://localhost:5173/ up: yes\n"
	const want = "a https://***@host/x\nhttp://localhost:5173/ up: yes\n"
	for i := 0; i <= len(in); i++ {
		for j := i; j <= len(in); j++ {
			var out strings.Builder
			r := &proc{redact: true}
			r.teeTo(&out)
			for _, part := range []string{in[:i], in[i:j], in[j:]} {
				_, _ = r.Write([]byte(part))
				if strings.Contains(out.String(), "s3") {
					t.Fatalf("split at %d and %d shows %q", i, j, out.String())
				}
			}
			if out.String() != want {
				t.Fatalf("split at %d and %d gives %q, want %q", i, j, out.String(), want)
			}
		}
	}
}

// What may be a URL's credentials is held no longer than heldMost bytes.
func TestARedactedOutputHoldsLittle(t *testing.T) {
	var out strings.Builder
	r := &proc{redact: true}
	r.teeTo(&out)
	long := "://" + strings.Repeat("x", heldMost)
	_, _ = r.Write([]byte(long))
	if out.String() != long {
		t.Errorf("%d of %d bytes written", out.Len(), len(long))
	}
}

// The end of a long output cut inside a URL's credentials shows no part of
// them.
func TestAnExitNoticeCutInsideAURLShowsNoCredentials(t *testing.T) {
	url := "https://user:s3cret@host/"
	rest := strings.Repeat("x", NoticeTail-len("cret@host/"))
	out := "start " + url + rest
	r := &proc{out: []byte(out), total: int64(len(out)), redact: true, started: time.Now(), ended: time.Now()}
	n := r.exitNotice()
	if strings.Contains(n.Tail, "cret") || len(n.Tail) != NoticeTail || !strings.HasSuffix(n.Tail, "/"+rest) {
		t.Errorf("a tail of %d bytes starts %.40q", len(n.Tail), n.Tail)
	}
}

// A report, and a task's message, show no part of a URL's credentials,
// whether the output is cut inside them or ends there, and a later report
// has what an earlier one held back.
func TestAReportCutInsideAURLShowsNoCredentials(t *testing.T) {
	const url = "https://user:s3cret@host/"
	rest := strings.Repeat("x", processShow-len("cret@host/"))
	for _, tc := range []struct {
		name string
		out  string
		lost int64 // bytes of the output no longer kept
		want string
	}{
		{"cut to what a report shows", "start " + url + rest, 0, "@host/" + rest},
		{"the kept output starts inside one", "s3cret@host/ up", 9, "***@host/ up"},
		{"the output ends inside one", "see https://user:s3cret", 0, "see https"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &proc{out: []byte(tc.out), total: tc.lost + int64(len(tc.out)), redact: true, started: time.Now(), done: make(chan struct{})}
			if line := r.lastOutputLine(); strings.Contains(line, "cret") {
				t.Errorf("the message is %.60q", line)
			}
			got := r.report(true)
			if strings.Contains(got, "cret") || !strings.HasSuffix(got, tc.want) {
				t.Errorf("the report is %.200q", got)
			}
			_, _ = r.Write([]byte("@h/ done"))
			if got := r.report(true); strings.Contains(got, "cret") || !strings.HasSuffix(got, "@h/ done") {
				t.Errorf("the next report is %.200q", got)
			}
		})
	}
}

// What new output starts with is no credential when what came before it was
// shown, not dropped.
func TestAReportOfNewOutputKeepsItsFirstWord(t *testing.T) {
	r := &proc{redact: true, started: time.Now(), done: make(chan struct{})}
	const word = "git@github.com:org/repo.git"
	for range 2 {
		_, _ = r.Write([]byte(word + "\n"))
		if got := r.report(true); !strings.HasSuffix(got, "\n"+word) {
			t.Errorf("the report is %q", got)
		}
	}
	_, _ = r.Write([]byte(word))
	if n := r.exitNotice(); n.Tail != word {
		t.Errorf("the end is %q", n.Tail)
	}
}
