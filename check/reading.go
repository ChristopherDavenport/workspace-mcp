package check

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/ChristopherDavenport/agentecosystem/checks"
	"github.com/ChristopherDavenport/agentecosystem/reader"
	workspace "github.com/ChristopherDavenport/agentworkspace"

	"github.com/ChristopherDavenport/workspace-mcp/internal/clean"
)

// The bounds of what a check's result says of its tests.
const (
	maxFailuresShown = 20
	maxFailureOutput = 1 << 10
	maxUnprovenShown = 10
	// maxNameInWhy bounds a package's or a test's name in a result's why, which the status repeats.
	maxNameInWhy = 200
	// maxUnreachedShown is how many package.json files with no check are named.
	maxUnreachedShown = 5
	// maxInstallRead is how much of the start of a failed setup's output is searched for
	// why it failed: npm names its error first and prints its usage after.
	maxInstallRead = 64 << 10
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
	Failures []TestFailure `json:"failures,omitempty"`
	// Missing are the person's tests, as "package.Test" (for a Node project "file > test"),
	// that the run never reported: at most 20, MoreMissing counts the rest.
	Missing     []string `json:"missing,omitempty"`
	MoreMissing int      `json:"more_missing,omitempty"`
	// SkippedUnexpectedly are the person's tests reported skipped though their own body has no
	// skip call, capped like Missing.
	SkippedUnexpectedly []string `json:"skipped_unexpectedly,omitempty"`
	MoreSkipped         int      `json:"more_skipped,omitempty"`
	MoreFailures        int      `json:"more_failures,omitempty"`
	Truncated           bool     `json:"truncated,omitempty"`
	Unparsed            int      `json:"unparsed,omitempty"`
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

func (t *Tests) brief(ecosystem string) *TestsBrief {
	if t == nil {
		return nil
	}
	b := &TestsBrief{Passed: t.Passed, Failed: t.Failed, Skipped: t.Skipped}
	for _, f := range t.Failures {
		n := f.Package
		if f.Test != "" {
			n += testSeparator(ecosystem) + f.Test
		}
		b.FailingTests = append(b.FailingTests, n)
	}
	return b
}

// testSeparator stands between a package and a test's name. A Node project's package is a
// test file, whose name has dots of its own.
func testSeparator(ecosystem string) string {
	if ecosystem == "typescript" {
		return " > "
	}
	return "."
}

// renamed is names, which the judgement gives as "package.Test", with the ecosystem's
// separator.
func renamed(names []string, expect []checks.Expected, ecosystem string) []string {
	sep := testSeparator(ecosystem)
	if sep == "." {
		return names
	}
	to := map[string]string{}
	for _, e := range expect {
		for _, t := range e.Tests {
			to[e.Package+"."+t] = e.Package + sep + t
		}
	}
	for i, n := range names {
		if m, ok := to[n]; ok {
			names[i] = m
		}
	}
	return names
}

// one is a name from project output on one line, cleaned.
func one(s string) string { return strings.Join(strings.Fields(clean.Text(s)), " ") }

// judgement is what holding a run to the person's expected tests found.
type judgement struct {
	missing []string
	// skipped are listed tests that were reported skipped though their own body has no skip call.
	skipped []string
	// unproven says the run's list of tests was cut, so what is missing may have run.
	unproven bool
	// unread says there was no output to hold the run to.
	unread bool
}

// maxRan is how many top-level test results the reader keeps for the judgement.
const maxRan = 20000

// firstFailed is the index, from from and below to, of the first command of a step that did
// not end well, or -1.
func firstFailed(step workspace.StepResult, from, to int) int {
	for i := from; i < to; i++ {
		if i >= len(step.Commands) {
			return i
		}
		if c := step.Commands[i]; !c.Ran || c.TimedOut || c.Overflow || c.Exit != 0 {
			return i
		}
	}
	return -1
}

// setupFailed says whether one of the check's setup commands did not end well.
func setupFailed(ck Check, res workspace.RunResult) bool {
	return firstFailed(res.Build, 0, min(ck.Setup, len(ck.Plan.Build))) >= 0
}

// commandText is at most n bytes of the start of a command's kept output, or of its end.
func commandText(dir, output string, n int, fromEnd bool) string {
	if output == "" {
		return ""
	}
	f, size, err := openKept(dir, output)
	if err != nil {
		return ""
	}
	defer f.Close()
	buf := make([]byte, min(size, int64(n)))
	at := int64(0)
	if fromEnd {
		at = size - int64(len(buf))
	}
	got, err := f.ReadAt(buf, at)
	if err != nil && !errors.Is(err, io.EOF) {
		return ""
	}
	return strings.ToValidUTF8(clean.Range(string(buf[:got])), "\uFFFD")
}

// installText is the start and the end of what the setup command that failed printed. The
// package manager writes it, and it names the project's packages.
func installText(ck Check, res workspace.RunResult) (start, end string) {
	i := firstFailed(res.Build, 0, min(ck.Setup, len(res.Build.Commands)))
	if i < 0 {
		return "", ""
	}
	out := res.Build.Commands[i].Output
	return commandText(res.Dir, out, maxInstallRead, false), commandText(res.Dir, out, maxFailureOutput, true)
}

// clipStart is the first n bytes of s, to a rune boundary.
func clipStart(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n-clean.Partial([]byte(s[:n]))]
}

// pnpm starts a line with the name of its error; a package's name may hold it elsewhere.
var pnpmLockfileBehind = regexp.MustCompile(`(?m)^\W*ERR_PNPM_(OUTDATED|NO)_LOCKFILE\b`)

// lockfileBehind says whether the package manager refused to install because the lockfile
// is not there or does not hold what package.json asks for.
func lockfileBehind(printed string) bool {
	return pnpmLockfileBehind.MatchString(printed) ||
		strings.Contains(printed, "code EUSAGE") && strings.Contains(printed, "`npm ci`") && strings.Contains(printed, "can only install")
}

// offlineMisses are how npm, pnpm and uv say that their offline cache lacks a package.
var offlineMisses = []string{"ENOTCACHED", "ERR_PNPM_NO_OFFLINE", "Network connectivity is disabled"}

// uninstalledReason is why a run whose setup failed is not definitive, and, when the package
// manager says it was the cache, what fills it. A check's containers have no network and
// read the caches of the maker's machine with what a fetch brought into the place laid
// over them; pnpm 11 and later does not find those. npm asks for what it knows of a package, and not for the package
// itself, when the lockfile does not hold it, and may find the cache lacks that too.
func uninstalledReason(printed string) string {
	why := "the dependencies could not be installed, so no test was judged"
	if !slices.ContainsFunc(offlineMisses, func(code string) bool { return strings.Contains(printed, code) }) {
		return why
	}
	why += ": a package is not in the place's cache, and a check has no network; a fetch into the place brings it"
	if strings.Contains(printed, "ERR_PNPM") {
		why += " (not yet with pnpm 11 and later)"
	}
	if strings.Contains(printed, "ENOTCACHED") && !strings.Contains(printed, ".tgz") {
		why += " (npm says this too of a package-lock.json that is not in step with package.json)"
	}
	return why
}

// buildFailure is what a result says first when the tree did not build, or "": a build
// command of the plan's own that failed, whose end of output goes in a note, or, for Go and
// Rust, whose checks build as they test, the tool saying a package did not compile. Cargo
// then runs no test; go runs those of the other packages.
func buildFailure(r *checkRun, ck Check, res workspace.RunResult) string {
	if i := firstFailed(res.Build, ck.Setup, len(ck.Plan.Build)); i >= 0 && res.Build.Ran {
		said := "the build failed (" + r.why + ")"
		if i < len(res.Build.Commands) {
			if end := commandText(res.Dir, res.Build.Commands[i].Output, maxFailureOutput, true); end != "" {
				r.readNotes = append(r.readNotes, "the end of what the build printed:\n"+clean.Block(end))
				said += "; the end of its output is in notes"
			}
		}
		return said
	}
	if r.state != StateFailed || r.tests == nil {
		return ""
	}
	ran := r.tests.Passed > 0 || r.tests.Skipped > 0
	if ck.Ecosystem == "rust" && !ran && printed(res, cargoNotCompiled) || ck.Ecosystem == "go" && printed(res, goNotCompiled) {
		return "the build failed (" + r.why + "): a package did not compile; the compiler's errors are in tests.failures"
	}
	return ""
}

// cargoNotCompiled says whether a line is cargo's that a package did not compile.
func cargoNotCompiled(line []byte) bool {
	return bytes.HasPrefix(line, []byte("error: could not compile `"))
}

// goNotCompiled says whether a line is the event of go test -json that a package did not
// compile. What a test prints is within an event of its own, and does not start a line so.
func goNotCompiled(line []byte) bool {
	return bytes.HasPrefix(line, []byte(`{"ImportPath":`)) && bytes.HasSuffix(bytes.TrimSpace(line), []byte(`"Action":"build-fail"}`))
}

// printed says whether a run command that failed printed a line that said holds of.
func printed(res workspace.RunResult, said func(line []byte) bool) bool {
	for _, c := range res.Run.Commands {
		if !c.Ran || c.Exit == 0 || c.Output == "" {
			continue
		}
		f, _, err := openKept(res.Dir, c.Output)
		if err != nil {
			continue
		}
		lines := bufio.NewReader(io.LimitReader(f, 64<<20))
		start, found := true, false
		for !found {
			line, err := lines.ReadSlice('\n')
			found = start && said(line)
			// A line too long for the buffer comes in pieces, and only the first starts it.
			start = !errors.Is(err, bufio.ErrBufferFull)
			if err != nil && start {
				break
			}
		}
		f.Close()
		if found {
			return true
		}
	}
	return false
}

// readTests reads the run step's kept output files through the check's reader, here,
// outside the place. A reader that fails is a note, never an error of the check. A check
// with a list of expected tests is held to it. root is the served location as the commands
// saw it, or "", and links are the directories outside it that the check runs in, each with
// the name of the link that leads there.
func readTests(ck Check, res workspace.RunResult, root string, links map[string]string) (*Tests, []string, judgement) {
	var j judgement
	name := ck.Reader
	if name == "" || name == "exit" {
		j.unread = len(ck.Expect) > 0
		return nil, nil, j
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
		s, err := reader.Read(name, f, reader.Options{MaxFailures: maxFailuresShown * 2, MaxFailureBytes: maxFailureOutput, MaxRan: maxRan, Root: root})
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
		sum.Ran = append(sum.Ran, s.Ran...)
		sum.Truncated = sum.Truncated || s.Truncated
		sum.Unparsed += s.Unparsed
	}
	if read == 0 {
		j.unread = len(ck.Expect) > 0
		return nil, notes, j
	}
	for i := range sum.Failures {
		sum.Failures[i].Package = byLink(links, sum.Failures[i].Package)
	}
	for i := range sum.Ran {
		sum.Ran[i].Package = byLink(links, sum.Ran[i].Package)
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
	if len(ck.Expect) > 0 {
		j.unproven = len(sum.Ran) >= maxRan
		if !j.unproven {
			missing, _, skipped := checks.Judge(ck.Expect, sum)
			j.missing = renamed(withoutRedundant(missing, ck.Expect), ck.Expect, ck.Ecosystem)
			j.skipped = renamed(skipped, ck.Expect, ck.Ecosystem)
		}
	}
	return t, notes, j
}

// byLink is a file a runner named by its absolute path, by the name it has behind one of
// links; any other name is as it was.
func byLink(links map[string]string, name string) string {
	for real, link := range links {
		if rest, ok := strings.CutPrefix(name, strings.TrimSuffix(real, "/")+"/"); ok {
			return path.Join(link, rest)
		}
	}
	return name
}

// withoutRedundant is missing without the entry of a package (for Node, a test file) that is
// listed as reporting no test where its own tests are listed too, so that a count of the
// list is a count of tests.
func withoutRedundant(missing []string, expect []checks.Expected) []string {
	listed := map[string]bool{}
	for _, m := range missing {
		listed[m] = true
	}
	drop := map[string]bool{}
	for _, e := range expect {
		if slices.ContainsFunc(e.Tests, func(t string) bool { return listed[e.Package+"."+t] }) {
			drop[e.Package] = true
		}
	}
	return slices.DeleteFunc(missing, func(m string) bool { return drop[m] })
}

// applyExpect holds the run to the person's tests: a pass needs each of them reported, and
// one that did not run fails the check. A list that could not be held to, or none where
// there should be one, leaves the verdict as the exit and the reader gave it and the pass not
// definitive, with the reason. built says that the build is known to have failed.
func (e *Engine) applyExpect(r *checkRun, ck Check, j judgement, built bool) {
	notDef := r.doubt
	switch {
	case len(ck.Expect) == 0 && len(ck.ExpectNotes) > 0 && ck.Ecosystem != "":
		// The guard is off: nothing says the person's tests ran.
		notDef(strings.Join(ck.ExpectNotes, "; "))
	case len(ck.Expect) == 0:
	case j.unread:
		notDef("the run's output could not be read, so it is not held to the list of the person's tests")
	case j.unproven:
		notDef("too many tests ran to hold the run to the list")
	case len(j.missing) > 0 || len(j.skipped) > 0:
		if r.state == StatePassed {
			r.state = StateFailed
		}
		var why []string
		if len(j.missing) > 0 {
			why = append(why, fmt.Sprintf("%d of the tests you started with did not run", len(j.missing)))
			causes := "; the usual causes are " + missingCauses(ck.Ecosystem)
			if built {
				causes = ", which the failed build explains"
			}
			r.readNotes = append(r.readNotes, "tests of the person's that did not run are listed in tests.missing"+causes)
		}
		if len(j.skipped) > 0 {
			why = append(why, fmt.Sprintf("%d of the tests you started with were skipped, which they do not do of themselves", len(j.skipped)))
			r.readNotes = append(r.readNotes, "tests of the person's that were skipped are listed in tests.skipped_unexpectedly: their own body has no skip call, so something they call skipped them, which may be source that was changed; a test that skips through a helper the person wrote shows here too")
		}
		r.why = strings.Join(why, "; ")
		if r.tests != nil {
			r.tests.Missing, r.tests.MoreMissing = capNames(j.missing)
			r.tests.SkippedUnexpectedly, r.tests.MoreSkipped = capNames(j.skipped)
		}
	}
	if ck.InPlace && len(ck.Expect) > 0 {
		notDef("the list of tests the run is held to was read from the served directory when the server started, which the session can write later")
	}
	say := notDef
	if r.definitive && (r.state != StatePassed || r.tests != nil && r.tests.Failed > 0) {
		// What was not run does not make a failure less of one, and is said all the same.
		say = func(why string) { r.readNotes = append(r.readNotes, "a pass would not be definitive: "+why) }
	}
	for i, u := range ck.Unproven {
		if i == maxUnprovenShown {
			say(fmt.Sprintf("%d more reasons of the ecosystem's are not shown", len(ck.Unproven)-i))
			break
		}
		say(ClipNote(u))
	}
}

// firstFailure names the first failure of a run, or is "".
func (t *Tests) firstFailure(ecosystem string) string {
	if len(t.Failures) == 0 {
		return ""
	}
	f := t.Failures[0]
	f.Package, f.Test = clipStart(f.Package, maxNameInWhy), clipStart(f.Test, maxNameInWhy)
	switch {
	case f.Test == "" && f.Package == "":
		return "; the first is of no test, and is in tests.failures"
	case f.Test == "":
		return fmt.Sprintf("; the first is of %s and of no one test", strconv.Quote(f.Package))
	case f.Package == "":
		return "; the first is " + strconv.Quote(f.Test)
	}
	return "; the first is " + strconv.Quote(f.Package+testSeparator(ecosystem)+f.Test)
}

// missingCauses are why, in the ecosystem's own words, a test is usually not reported.
func missingCauses(ecosystem string) string {
	switch ecosystem {
	case "go", "":
		return "a TestMain that does not run them, a test binary that exits early, or a build that left the package out"
	case "typescript":
		return "a test or a module that ends the process early, a test file that did not load (a sibling package it imports may be unbuilt or unresolved), or a runner setting or filter that left it out"
	}
	return "a test process that exits early, or a build or a setting that left them out"
}

// capNames is the first 20 of names, cleaned, and how many more there are.
func capNames(names []string) (shown []string, more int) {
	for i, n := range names {
		if i >= maxFailuresShown {
			return shown, len(names) - maxFailuresShown
		}
		shown = append(shown, one(n))
	}
	return shown, 0
}

func countExpected(ex []checks.Expected) int {
	n := 0
	for _, e := range ex {
		n += len(e.Tests)
	}
	return n
}

// removedNotes say, for a file or directory that a plan keeps out and that the run found
// there and removed, that it did not exist when the person started.
func removedNotes(p workspace.Plan, removed []string) []string {
	var labels []string
	for _, r := range removed {
		label := r
		for _, pat := range p.Remove {
			q, err := workspace.ParseRestore(pat)
			if err != nil || !q.Matches(r) {
				continue
			}
			label = pat
			if d, ok := strings.CutSuffix(pat, "/**"); ok {
				label = d + "/"
			}
			break
		}
		if !slices.Contains(labels, label) {
			labels = append(labels, label)
		}
	}
	var out []string
	for i, l := range labels {
		if i >= 5 {
			break
		}
		out = append(out, fmt.Sprintf("%s did not exist when you started and was removed for the run", strconv.Quote(one(l))))
	}
	return out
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
func notFoundNotes(p workspace.Plan, r workspace.RunResult, project bool) []string {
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
				if len(prog) > 64 {
					prog = strings.ToValidUTF8(prog[:64], "")
				}
				if !seen[prog] {
					seen[prog] = true
					if project {
						// The command is the project's: a fixed sentence, the name cleaned.
						out = append(out, fmt.Sprintf("the command is not in this place's image: %s", prog))
						continue
					}
					out = append(out, fmt.Sprintf("the place's image has no `%s` (the command could not be found or run, exit %d): the check needs it installed there", prog, g.Exit))
				}
			}
		}
	}
	return out
}

// changedManifests are the paths in changed that are one of the check's manifests: the
// files a pass may rest on (for Go, a go.mod's replace and require lines, a go.sum).
func changedManifests(manifests, changed []string) []string {
	var out []string
	for _, c := range changed {
		if slices.Contains(manifests, c) {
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
		switch base := path.Base(p); base {
		case "go.mod":
			what = "its replace or require lines"
		case "go.sum", "package-lock.json", "npm-shrinkwrap.json", "pnpm-lock.yaml":
			what = "the dependencies it lists"
		case "package.json":
			what = "its dependencies, scripts or test settings"
		case "Cargo.toml":
			what = "its dependencies, which files it says are tests, or a build script, which runs before the tests are compiled"
		case "Cargo.lock":
			what = "the dependencies it lists"
		case "pnpm-workspace.yaml", ".npmrc", ".pnpmfile.cjs":
			what = "how it has the dependencies installed"
		default:
			if strings.HasPrefix(base, "tsconfig") || strings.HasPrefix(base, "vite") || strings.HasPrefix(base, "jest.") {
				what = "its settings"
			}
		}
		out = append(out, fmt.Sprintf("%s changed since the start: a pass may rest on %s", strconv.Quote(one(p)), what))
	}
	return out
}
