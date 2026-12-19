package check

import (
	"fmt"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/ChristopherDavenport/agentecosystem/reader"
	workspace "github.com/ChristopherDavenport/agentworkspace"

	"github.com/ChristopherDavenport/workspace-mcp/internal/clean"
)

// The bounds of what a check's result says of its tests.
const (
	maxFailuresShown = 20
	maxFailureOutput = 1 << 10
)

// Tests is what a check's reader made of the output of its run step, which project
// code wrote: counts, and the failing tests with the end of what each printed. Every
// text in it is cleaned, and an output's lines begin with "  | ", so that no line of
// project text reads as the tool's own.
type Tests struct {
	Passed  int `json:"passed"`
	Failed  int `json:"failed"`
	Skipped int `json:"skipped"`
	// Failures are the first failing tests, at most 20; MoreFailures counts the rest.
	Failures     []TestFailure `json:"failures,omitempty"`
	MoreFailures int           `json:"more_failures,omitempty"`
	Truncated    bool          `json:"truncated,omitempty"`
	Unparsed     int           `json:"unparsed,omitempty"`
}

// TestFailure is one failing test (or a package that failed outside any test).
type TestFailure struct {
	Package string `json:"package,omitempty"`
	Test    string `json:"test,omitempty"`
	// Output is the last 1 KiB of what it printed, in a block.
	Output string `json:"output,omitempty"`
}

// TestsBrief is what check_status says of a run's tests: counts and names, no output.
type TestsBrief struct {
	Passed       int      `json:"passed"`
	Failed       int      `json:"failed"`
	Skipped      int      `json:"skipped"`
	FailingTests []string `json:"failing_tests,omitempty"`
}

func (t *Tests) brief() *TestsBrief {
	if t == nil {
		return nil
	}
	b := &TestsBrief{Passed: t.Passed, Failed: t.Failed, Skipped: t.Skipped}
	for _, f := range t.Failures {
		n := f.Package
		if f.Test != "" {
			n += "." + f.Test
		}
		b.FailingTests = append(b.FailingTests, n)
	}
	return b
}

// one is a name from project output on one line, cleaned.
func one(s string) string { return strings.Join(strings.Fields(clean.Text(s)), " ") }

// readTests reads the run step's kept output files through the check's reader, here,
// outside the place. A reader that fails is a note, never an error of the check.
func readTests(ck Check, res workspace.RunResult) (*Tests, []string) {
	name := ck.Reader
	if name == "" || name == "exit" {
		return nil, nil
	}
	var sum reader.Summary
	var notes []string
	read := 0
	for _, c := range res.Run.Commands {
		if c.Output == "" || !c.Ran {
			continue
		}
		f, _, err := openKept(res.Dir, c.Output)
		if err != nil {
			notes = append(notes, "the output of a command could not be read for its tests")
			continue
		}
		s, err := reader.Read(name, f, reader.Options{MaxFailures: maxFailuresShown * 2, MaxFailureBytes: maxFailureOutput})
		f.Close()
		if err != nil {
			notes = append(notes, fmt.Sprintf("the %s reader could not read a command's output; its tests are not reported", name))
			continue
		}
		read++
		sum.Passed += s.Passed
		sum.Failed += s.Failed
		sum.Skipped += s.Skipped
		sum.Failures = append(sum.Failures, s.Failures...)
		sum.Truncated = sum.Truncated || s.Truncated
		sum.Unparsed += s.Unparsed
	}
	if read == 0 {
		return nil, notes
	}
	t := &Tests{Passed: sum.Passed, Failed: sum.Failed, Skipped: sum.Skipped, Truncated: sum.Truncated, Unparsed: sum.Unparsed}
	for i, f := range sum.Failures {
		if i >= maxFailuresShown {
			break
		}
		tf := TestFailure{Package: one(f.Package), Test: one(f.Test)}
		if f.Output != "" {
			tf.Output = clean.Block(clip(f.Output, maxFailureOutput))
		}
		t.Failures = append(t.Failures, tf)
	}
	if more := t.Failed - len(t.Failures); more > 0 {
		t.MoreFailures = more
	}
	return t, notes
}

// clip is the last n bytes of s, from a rune boundary.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	s = s[len(s)-n:]
	for len(s) > 0 && s[0]&0xC0 == 0x80 {
		s = s[1:]
	}
	return s
}

// notFoundNotes say, for a command that exited 127 or 126, that its program is not
// there: in a made place that is usually the image lacking the toolchain.
func notFoundNotes(p workspace.Plan, r workspace.RunResult) []string {
	var out []string
	seen := map[string]bool{}
	for _, st := range []struct {
		want []workspace.PlanCommand
		got  workspace.StepResult
	}{{p.Build, r.Build}, {p.Run, r.Run}} {
		for i, c := range st.want {
			if i >= len(st.got.Commands) || len(c.Argv) == 0 {
				continue
			}
			g := st.got.Commands[i]
			if g.Ran && (g.Exit == 127 || g.Exit == 126) && !g.TimedOut && !g.Overflow {
				prog := one(filepath.Base(c.Argv[0]))
				if !seen[prog] {
					seen[prog] = true
					out = append(out, fmt.Sprintf("the place's image has no `%s` (the command could not be found or run, exit %d): the check needs it installed there", prog, g.Exit))
				}
			}
		}
	}
	return out
}

// changedManifests are the paths in changed that are a manifest of the ecosystem: the
// files a pass may rest on (a go.mod's replace and require lines, a go.sum).
// TODO: agentecosystem's Default.Manifests replaces this list.
func changedManifests(ecosystem string, changed []string) []string {
	var names []string
	switch ecosystem {
	case "go":
		names = []string{"go.mod", "go.sum"}
	default:
		return nil
	}
	var out []string
	for _, c := range changed {
		if slices.Contains(names, path.Base(c)) {
			out = append(out, c)
		}
	}
	return out
}

// manifestNotes say, for each changed manifest, what a pass may rest on.
func manifestNotes(paths []string) []string {
	var out []string
	for _, p := range paths {
		what := "its dependency lines"
		switch path.Base(p) {
		case "go.mod":
			what = "its replace or require lines"
		case "go.sum":
			what = "the dependencies it lists"
		}
		out = append(out, fmt.Sprintf("%s changed since the start: a pass may rest on %s", strconv.Quote(one(p)), what))
	}
	return out
}
