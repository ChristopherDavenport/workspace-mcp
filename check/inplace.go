package check

// Checks in place: the plan's commands run, in order, through the served
// workspace's Exec in the served directory, with no snapshot, no restore and no
// overlay. What a made place can honour and a place in place cannot is refused when
// the checks load (ValidateInPlace); what is honoured exactly is listed there.

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ChristopherDavenport/agentecosystem/project"
	workspace "github.com/ChristopherDavenport/agentworkspace"

	"github.com/ChristopherDavenport/workspace-mcp/internal/clean"
	"github.com/ChristopherDavenport/workspace-mcp/tools"
)

const (
	// DefaultPlanTimeout bounds both steps of a plan together when it gives no
	// timeout_seconds.
	DefaultPlanTimeout = 10 * time.Minute
	// MaxPlanTimeout is the longest timeout_seconds a plan in place may ask.
	MaxPlanTimeout = time.Hour
	// DefaultStepOutput bounds the output of a step, its commands together, when a
	// plan gives no max_output_bytes.
	DefaultStepOutput = 4 << 20
	// MaxStepOutput is the most max_output_bytes a plan in place may ask.
	MaxStepOutput = 64 << 20
)

// ValidateInPlace is CheckChecks and the rules of running in place. A plan's
// members are honoured exactly where they mean the same in place: the build and run
// steps (the commands of both run in order through the workspace, the build step
// stopping at its first failure), the commands' dir and env, timeout_seconds and
// max_output_bytes (each within its bound), and {out}, a directory of the run's own
// that every command can write. Refused, by the member's name, are restore and
// remove (nothing in place is out of the session's reach to restore from), a
// baseline (it fills a made place's caches) and refuse_writes (no tool of serve
// guards the files): the checks would claim a protection they do not give.
func ValidateInPlace(cs map[string]Check) error {
	if err := CheckChecks(cs); err != nil {
		return err
	}
	for _, name := range slices.Sorted(maps.Keys(cs)) {
		ck := cs[name]
		p := ck.Plan
		switch {
		case len(ck.Services) > 0:
			return fmt.Errorf("check %q: services need a made place, which can start them beside the run; a served directory starts nothing", name)
		case len(p.Restore) > 0:
			return fmt.Errorf("check %q: restore is for a made place, which can lay the person's files back from its pin; in place every file is one this session can write", name)
		case len(p.Remove) > 0:
			return fmt.Errorf("check %q: remove is for a made place, which runs over a copy of the tree; in place nothing is taken out of it", name)
		case p.Baseline != nil:
			return fmt.Errorf("check %q: baseline fills the caches of a made place; in place the caches are the ones the directory has", name)
		case ck.RefuseWrites:
			return fmt.Errorf("check %q: refuse_writes needs a place whose writes the box guards; serve guards none", name)
		case time.Duration(p.TimeoutSeconds)*time.Second > MaxPlanTimeout:
			return fmt.Errorf("check %q: timeout_seconds %d is over the bound of %d", name, p.TimeoutSeconds, int(MaxPlanTimeout/time.Second))
		case p.MaxOutputBytes > MaxStepOutput:
			return fmt.Errorf("check %q: max_output_bytes %d is over the bound of %d", name, p.MaxOutputBytes, int64(MaxStepOutput))
		}
	}
	return nil
}

// InPlace is a Source that runs plans in the served directory.
type InPlace struct {
	files    *tools.Files
	stateDir string
	kept     int

	mu   sync.Mutex // runs go in turn
	seq  int
	mine map[int]bool // the runs this process made, which it alone evicts
}

// InPlaceStateDir is the directory a served directory's runs keep their output in:
// under the user's cache directory, keyed by the directory, outside what the
// workspace serves.
func InPlaceStateDir(dir string) (string, error) {
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(abs))
	return filepath.Join(cache, "workspace-mcp", "checks", hex.EncodeToString(sum[:8])), nil
}

// NewInPlace is a Source over f's workspace, keeping the output of the last kept
// runs in stateDir (made private, and refused when it is not a directory of this
// user's). The workspace must be this machine's: the commands' {out} is a path on
// it.
func NewInPlace(f *tools.Files, stateDir string, kept int) (*InPlace, error) {
	if kept <= 0 {
		return nil, errors.New("check: kept runs must be positive")
	}
	if !filepath.IsAbs(stateDir) {
		return nil, fmt.Errorf("check: the state directory %q is not absolute", stateDir)
	}
	runs := filepath.Join(stateDir, "runs")
	if err := os.MkdirAll(runs, 0o700); err != nil {
		return nil, err
	}
	if err := os.Chmod(stateDir, 0o700); err != nil {
		return nil, err
	}
	return &InPlace{files: f, stateDir: stateDir, kept: kept, mine: map[int]bool{}}, nil
}

// errSeveralRepos is a plan whose commands run in more than one repository: no
// one tree is what a run of it is of.
var errSeveralRepos = errors.New("the commands run in several repositories")

// unnamed is why the commands of a plan have no one repository: at is the
// directory that has none, or the repositories there are.
type unnamed struct {
	at  string
	err error
}

func (u unnamed) Error() string { return u.at + ": " + u.err.Error() }
func (u unnamed) Unwrap() error { return u.err }

// Tree is a reading of the trees now, as the runs are named: by the git work tree
// that holds the directories of a plan's commands. It names each directory once.
func (p *InPlace) Tree(ctx context.Context) func(workspace.Plan) ([]workspace.RepoTree, error) {
	type named struct {
		top, name string
		err       error
	}
	seen := map[string]named{}
	return func(plan workspace.Plan) ([]workspace.RepoTree, error) {
		var tops []string
		var tree string
		for _, c := range slices.Concat(plan.Build, plan.Run) {
			dir := cmp.Or(c.Dir, ".")
			n, ok := seen[dir]
			if !ok {
				n.top, n.name, n.err = tools.GitTreeName(ctx, p.files, dir)
				seen[dir] = n
			}
			if n.err != nil {
				return nil, unnamed{dir, n.err}
			}
			if !slices.Contains(tops, n.top) {
				tops, tree = append(tops, n.top), n.name
			}
		}
		if len(tops) != 1 {
			slices.Sort(tops)
			return nil, unnamed{strings.Join(tops, ", "), errSeveralRepos}
		}
		return []workspace.RepoTree{{Path: tops[0], Tree: tree}}, nil
	}
}

// Run runs the plan in the served directory. Runs go in turn.
func (p *InPlace) Run(ctx context.Context, plan workspace.Plan) (workspace.RunResult, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return workspace.RunResult{}, err
	}
	dir, err := p.newRunDir()
	if err != nil {
		return workspace.RunResult{}, err
	}
	out := filepath.Join(dir, "out")
	if err := os.Mkdir(out, 0o700); err != nil {
		return workspace.RunResult{}, err
	}
	res := workspace.RunResult{Dir: dir, Unsplit: len(plan.Build) == 0}
	// The tree the run is of is named before it starts: what the commands write is
	// not part of what they ran over.
	if trees, err := p.Tree(ctx)(plan); err != nil {
		res.Notes = append(res.Notes, noTreeNote(err))
	} else {
		res.Trees = trees
	}

	timeout := DefaultPlanTimeout
	if plan.TimeoutSeconds > 0 {
		timeout = time.Duration(plan.TimeoutSeconds) * time.Second
	}
	bound := int64(DefaultStepOutput)
	if plan.MaxOutputBytes > 0 {
		bound = plan.MaxOutputBytes
	}
	rctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	deadline, _ := rctx.Deadline()

	step := func(name string, cmds []workspace.PlanCommand, stopOnFailure bool) workspace.StepResult {
		sr := workspace.StepResult{Ran: len(cmds) > 0}
		used := int64(0)
		stopped := false
		for i, c := range cmds {
			cr := workspace.CommandResult{}
			if !stopped && rctx.Err() == nil {
				file := filepath.Join(dir, fmt.Sprintf("%s-%d.out", name, i))
				cr = p.command(rctx, deadline, c, out, file, bound, &used)
				if cr.Ran && (cr.TimedOut || cr.Overflow || (stopOnFailure && cr.Exit != 0)) {
					stopped = true
				}
			}
			sr.Commands = append(sr.Commands, cr)
		}
		return sr
	}
	res.Build = step("build", plan.Build, true)
	// A build step that did not finish cleanly ends the plan: the run step does not run.
	buildOK := true
	for _, c := range res.Build.Commands {
		if !c.Ran || c.Exit != 0 || c.TimedOut || c.Overflow {
			buildOK = false
		}
	}
	if buildOK {
		res.Run = step("run", plan.Run, false)
	} else {
		res.Run = workspace.StepResult{Commands: make([]workspace.CommandResult, len(plan.Run))}
	}
	if err := ctx.Err(); err != nil {
		// The caller's own end: nothing of the run is kept.
		_ = os.RemoveAll(dir)
		return workspace.RunResult{}, err
	}
	p.evict()
	return res, nil
}

// noTreeNote is the note of a run that has no tree name for err, in one of the
// forms KeepNotes passes.
func noTreeNote(err error) string {
	var u unnamed
	errors.As(err, &u)
	switch {
	case errors.Is(err, errSeveralRepos):
		return "the run has no tree name: its commands are in several repositories: " + clean.Text(u.at)
	case errors.Is(err, tools.ErrNotRepo) && u.at == ".":
		return "the directory is not a git repository, so the run has no tree name"
	case errors.Is(err, tools.ErrNotRepo):
		return clean.Text(u.at) + " is not in a git repository, so the run has no tree name"
	case errors.Is(err, tools.ErrTreeIgnored):
		return clean.Text(u.at) + " is ignored by its repository, so the run has no tree name"
	case errors.Is(err, tools.ErrTreeWithheld):
		return "the repository's configuration would run a program or move its work tree, so the run has no tree name"
	}
	return "the run has no tree name: the tree could not be named"
}

// command runs one command of a plan, its output going to file, bounded by what
// is left of the step's bound.
func (p *InPlace) command(ctx context.Context, deadline time.Time, c workspace.PlanCommand, out, file string, bound int64, used *int64) workspace.CommandResult {
	f, err := os.OpenFile(file, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return workspace.CommandResult{}
	}
	defer f.Close()
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	w := &boundedWriter{w: f, used: used, bound: bound, cancel: cancel}
	args := make([]string, len(c.Argv))
	for i, a := range c.Argv {
		args[i] = strings.ReplaceAll(a, workspace.PlanOut, out)
	}
	var env []string
	if _, _, ok := p.files.LinkAbove(cmp.Or(c.Dir, ".")); ok {
		// A tool that looks above its directory (go for a go.work) finds what is
		// above the link, not above where it leads.
		env = append(env, "PWD="+filepath.Join(p.files.Dir(), c.Dir))
	}
	for _, k := range slices.Sorted(maps.Keys(c.Env)) {
		env = append(env, k+"="+strings.ReplaceAll(c.Env[k], workspace.PlanOut, out))
	}
	o, err := p.files.Workspace().Exec(cctx, workspace.Command{
		Args: args, Dir: c.Dir, Env: env, Stream: w, Timeout: time.Until(deadline),
	})
	cr := workspace.CommandResult{Output: file, Bytes: w.n.Load()}
	switch {
	case err != nil && o == nil:
		// It did not start: no such program, a directory outside the workspace.
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, tools.ErrOutside) || errors.Is(err, workspace.ErrOutside) || errors.Is(err, fs.ErrInvalid) {
			return workspace.CommandResult{}
		}
		return workspace.CommandResult{}
	case w.overflow.Load():
		cr.Ran, cr.Overflow = true, true
	case o != nil && o.TimedOut, ctx.Err() != nil && errors.Is(ctx.Err(), context.DeadlineExceeded):
		cr.Ran, cr.TimedOut = true, true
	case o != nil:
		cr.Ran, cr.Exit = true, o.ExitCode
	}
	return cr
}

// boundedWriter writes what a command prints to its file, up to the step's bound,
// and then ends the command: the output past the bound is not kept and the step is
// over.
type boundedWriter struct {
	w        io.Writer
	used     *int64
	bound    int64
	cancel   context.CancelFunc
	n        atomicInt64
	overflow atomicBool
}

func (b *boundedWriter) Write(p []byte) (int, error) {
	room := b.bound - *b.used
	if room <= 0 {
		b.overflow.Store(true)
		b.cancel()
		return len(p), nil
	}
	keep := p
	if int64(len(keep)) > room {
		keep = keep[:room]
		b.overflow.Store(true)
		b.cancel()
	}
	n, err := b.w.Write(keep)
	*b.used += int64(n)
	b.n.Add(int64(n))
	if err != nil {
		return n, err
	}
	return len(p), nil
}

// staleRun is how old a run another process made must be, since it last wrote
// anything, for this one to remove it: far past the longest run a plan may take.
const staleRun = 24 * time.Hour

// newRunDir makes the directory of the next run. Another process serving the same
// directory shares the state directory, so the number is taken by making the
// directory, and a number that is taken (the directory exists) is passed over. So
// is one below the highest there is: the other may have had it and evicted it, and
// a run's number must not come to name another run. Eviction leaves the highest; a
// cancelled run takes its own away, which only a third process started then can
// see as free.
func (p *InPlace) newRunDir() (string, error) {
	runs := filepath.Join(p.stateDir, "runs")
	for range 1000 {
		last, err := lastRun(runs)
		if err != nil {
			return "", err
		}
		p.seq = max(p.seq, last) + 1
		dir := filepath.Join(runs, strconv.Itoa(p.seq))
		if err := os.Mkdir(dir, 0o700); errors.Is(err, fs.ErrExist) {
			continue
		} else if err != nil {
			return "", err
		}
		// The other may have taken this number and gone past it since it was chosen.
		if last, err = lastRun(runs); err == nil && last <= p.seq {
			p.mine[p.seq] = true
			return dir, nil
		}
		_ = os.Remove(dir)
		if err != nil {
			return "", err
		}
	}
	return "", errors.New("check: no free run number")
}

// runNumbers is the runs in runs, lowest first.
func runNumbers(runs string) ([]int, error) {
	ents, err := os.ReadDir(runs)
	if err != nil {
		return nil, err
	}
	var nums []int
	for _, e := range ents {
		if n, err := strconv.Atoi(e.Name()); err == nil && strconv.Itoa(n) == e.Name() {
			nums = append(nums, n)
		}
	}
	slices.Sort(nums)
	return nums, nil
}

// lastRun is the highest number of a run in runs, 0 when there is none.
func lastRun(runs string) (int, error) {
	nums, err := runNumbers(runs)
	if len(nums) == 0 {
		return 0, err
	}
	return nums[len(nums)-1], err
}

// evict removes the output of the runs older than the last kept, of the runs this
// process made and those that nothing has written to for a day. A run of another
// process that may still be writing is not removed, nor counted: it would push out
// the run this process has just made.
func (p *InPlace) evict() {
	runs := filepath.Join(p.stateDir, "runs")
	nums, err := runNumbers(runs)
	if err != nil {
		return
	}
	at := func(n int) string { return filepath.Join(runs, strconv.Itoa(n)) }
	nums = slices.DeleteFunc(nums, func(n int) bool {
		if p.mine[n] {
			return false
		}
		info, err := os.Stat(at(n))
		return err != nil || time.Since(newest(at(n), info.ModTime())) < staleRun
	})
	for len(nums) > p.kept {
		_ = os.RemoveAll(at(nums[0]))
		delete(p.mine, nums[0])
		nums = nums[1:]
	}
}

// newest is the latest of t and the modification times of what dir holds.
func newest(dir string, t time.Time) time.Time {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return t
	}
	for _, e := range ents {
		if info, err := e.Info(); err == nil && info.ModTime().After(t) {
			t = info.ModTime()
		}
	}
	return t
}

// DefaultKeptRuns is how many runs' output an in-place check keeps when none is said:
// checkout's own default for a made place.
const DefaultKeptRuns = 8

// InPlaceOptions say how NewInPlaceEngine keeps and tells a check's runs.
type InPlaceOptions struct {
	// Dir is the served directory on this machine, which names the state directory when
	// StateDir is empty (InPlaceStateDir).
	Dir string
	// StateDir is where the runs keep their output, absolute and outside the served
	// directory; empty is under the user's cache directory.
	StateDir string
	// KeptRuns is how many runs' output are kept; zero is DefaultKeptRuns.
	KeptRuns int
	// ClipBytes is how much of the end of a command's output a result carries; zero is
	// the engine's.
	ClipBytes int
	// OnError is told the text of an error a result does not show, under its reference.
	OnError func(ref string, err error)
	// Derived are checks derived from the served directory's projects (DiscoverEcosystem),
	// added to the configured ones in their in-place form. Their runs claim
	// check:derived:<ecosystem>, so a harness can ask before the first run.
	Derived []Derived
	// Project are the checks of the served directory's workspace.md files, already merged
	// (project.Merge) against the configured and shipped names. They run in place and are
	// never definitive; a check that names services is left out, in words for the statement.
	Project []project.Named
	// Find are the ecosystems ("all" for every one) whose checks check_status with a
	// dir finds; empty finds none.
	Find []string
}

// NewInPlaceEngine is the checks that serve offers: the engine over the served directory,
// with the words of its description, what a tree's name covers, and the result's
// not-definitive reason, so that a program that builds the set in process says what serve
// says. The checks are held to ValidateInPlace. The set is Engine.Set.
func NewInPlaceEngine(f *tools.Files, checks map[string]Check, o InPlaceOptions) (*Engine, error) {
	if err := ValidateInPlace(checks); err != nil {
		return nil, err
	}
	// The checks an ecosystem has, in their in-place form: restore, remove and baseline
	// dropped (they are the ecosystem's, not the user's, so they are not refused). A
	// configured check of the same name replaces a derived one.
	checks, _ = Merge(checks, o.Derived, true)
	var projectNotes []string
	for _, n := range o.Project {
		ck := FromProjectInPlace(n, o.Derived)
		if _, dup := checks[n.Name]; dup {
			continue
		}
		single := map[string]Check{n.Name: ck}
		if err := ValidateInPlace(single); err != nil {
			projectNotes = append(projectNotes, fmt.Sprintf("workspace.md: check %q is not offered: %s", clean.Text(n.Name), strings.Join(strings.Fields(clean.Text(err.Error())), " ")))
			continue
		}
		checks[n.Name] = ck
	}
	// A derived check runs a program of the host, found by the first word of its commands.
	// It is resolved now to an absolute path, so a program planted later in a directory of
	// the PATH that the model can write does not take its place, and one that resolves inside
	// the served directory (which the session can write) is refused.
	root := o.Dir
	if root == "" {
		root = f.Workspace().Descriptor().Root
	}
	dirs := ""
	for _, e := range f.Workspace().Env() {
		if v, ok := strings.CutPrefix(e, "PATH="); ok {
			dirs = v
		}
	}
	programs := map[string]string{}
	look := func(name string) (string, error) {
		abs, err := lookPath(dirs, name)
		programs[name] = abs
		return abs, err
	}
	var refused []string
	checks, refused = resolvePrograms(checks, look, root, linkedDirs(f, checks)...)
	var find func(context.Context, string) projectFound
	if len(o.Find) > 0 {
		lookUpShipped(o.Find, look)
		// Nothing is looked up after the start: a PATH entry the session can write may
		// hold a new program by then.
		known := func(name string) (string, error) {
			if abs := programs[name]; abs != "" {
				return abs, nil
			}
			return "", fs.ErrNotExist
		}
		find = func(ctx context.Context, dir string) projectFound { return findIn(ctx, f, o.Find, known, root, dir) }
	}
	state := o.StateDir
	if state == "" {
		var err error
		if state, err = InPlaceStateDir(o.Dir); err != nil {
			return nil, fmt.Errorf("checks: the state directory: %w", err)
		}
	}
	kept := o.KeptRuns
	if kept == 0 {
		kept = DefaultKeptRuns
	}
	src, err := NewInPlace(f, state, kept)
	if err != nil {
		return nil, fmt.Errorf("checks: %w", err)
	}
	real := root
	if r, err := filepath.EvalSymlinks(root); err == nil {
		real = r
	}
	e, err := New(Options{
		find:      find,
		links:     func(ck Check) map[string]string { return linksOf(f, ck) },
		Root:      func() string { return real },
		Checks:    checks,
		Late:      len(checks) == 0, // every derived check was left out: the notes say why
		Source:    src,
		KeptRuns:  kept,
		ClipBytes: o.ClipBytes,
		OnError:   o.OnError,
		Intro:     InPlaceIntro,
		Covers:    InPlaceCovers,
		Definitive: func(workspace.RunResult) (bool, string) {
			return false, "the check ran in place, over files this session can write"
		},
		Mark: func(_ string, _ Check, note bool) string {
			if note {
				return " (runs in place over files this session can write: not definitive; the checks file and its commands are out of reach of the file tools, not of bash, which runs as the same user here; one serve process shares its check state across all its sessions)"
			}
			return ""
		},
	})
	if err != nil {
		return nil, err
	}
	e.extra = append(e.extra, projectNotes...)
	e.extra = append(e.extra, refused...)
	return e, nil
}

// resolvePrograms gives each derived check's commands the absolute path of their program,
// as look gives it (an absolute PATH entry only, as the workspace's own lookup does:
// serve is local, so the host's file system is the one the commands run in). A derived
// check whose program is not found, or is inside root or one of linked, the directories
// outside root that its links lead to, is left out and named in refused,
// in words for the statement. A program with a slash is kept as it is, and a configured
// check is not touched: it is the user's own.
func resolvePrograms(cs map[string]Check, look func(string) (string, error), root string, linked ...string) (map[string]Check, []string) {
	out := map[string]Check{}
	var refused []string
	for _, n := range slices.Sorted(maps.Keys(cs)) {
		ck := cs[n]
		if (ck.Ecosystem == "" && ck.Project == "") || !ck.InPlace {
			out[n] = ck
			continue
		}
		var ran []string
		fail := ""
		resolve := func(cmds []workspace.PlanCommand) []workspace.PlanCommand {
			c := slices.Clone(cmds)
			for i := range c {
				if len(c[i].Argv) == 0 || strings.Contains(c[i].Argv[0], "/") {
					continue
				}
				abs, err := look(c[i].Argv[0])
				switch {
				case err != nil:
					fail = fmt.Sprintf("%s was not found on this machine's PATH", strconv.Quote(one(c[i].Argv[0])))
				case slices.ContainsFunc(linked, func(d string) bool { return inside(abs, d) }):
					fail = fmt.Sprintf("%s resolves to %s, in a directory the served one links to, which the session can write", strconv.Quote(one(c[i].Argv[0])), strconv.Quote(one(abs)))
				case inside(abs, root):
					fail = fmt.Sprintf("%s resolves to %s, inside the served directory, which the session can write", strconv.Quote(one(c[i].Argv[0])), strconv.Quote(one(abs)))
				default:
					argv := slices.Clone(c[i].Argv)
					argv[0] = abs
					c[i].Argv = argv
					if !slices.Contains(ran, abs) {
						ran = append(ran, abs)
					}
				}
			}
			return c
		}
		ck.Plan.Build = resolve(ck.Plan.Build)
		ck.Plan.Run = resolve(ck.Plan.Run)
		if fail != "" {
			what := "ecosystem checks"
			if ck.Project != "" {
				what = "workspace.md"
			}
			refused = append(refused, fmt.Sprintf("%s: %s is not offered: %s", what, strconv.Quote(one(n)), fail))
			continue
		}
		if len(ran) > 0 {
			ck.Origin += "; runs " + strings.Join(quoteAll(ran), ", ")
		}
		out[n] = ck
	}
	return out, refused
}

func quoteAll(ss []string) []string {
	out := make([]string, len(ss))
	for i, s := range ss {
		out[i] = strconv.Quote(one(s))
	}
	return out
}

// lookPath finds the executable regular file name in the absolute directories of path.
func lookPath(path, name string) (string, error) {
	for _, d := range filepath.SplitList(path) {
		if !filepath.IsAbs(d) {
			continue
		}
		p := filepath.Join(d, name)
		if real, err := filepath.EvalSymlinks(p); err == nil {
			p = real
		} else {
			continue
		}
		if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() && fi.Mode().Perm()&0o111 != 0 {
			return p, nil
		}
	}
	return "", fs.ErrNotExist
}

// linksOf is the followed links the check's commands run behind: the directory each leads
// to, with its links resolved, and the link's name.
func linksOf(f *tools.Files, ck Check) map[string]string {
	var out map[string]string
	for _, c := range slices.Concat(ck.Plan.Build, ck.Plan.Run) {
		if link, real, ok := f.LinkAbove(cmp.Or(c.Dir, ".")); ok {
			if out == nil {
				out = map[string]string{}
			}
			out[real] = link
		}
	}
	return out
}

// linkedDirs is where the links that cs run behind lead.
func linkedDirs(f *tools.Files, cs map[string]Check) []string {
	var out []string
	for _, ck := range cs {
		out = slices.AppendSeq(out, maps.Keys(linksOf(f, ck)))
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// inside says whether p is root or lies under it, both with their links resolved.
func inside(p, root string) bool {
	if r, err := filepath.EvalSymlinks(root); err == nil {
		root = r
	}
	rel, err := filepath.Rel(root, p)
	return err == nil && (rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))))
}

// The words of an in-place check set.
const (
	// InPlaceIntro leads the check tool's description.
	InPlaceIntro = "Run a named check in this directory: the person's commands, run in place through the workspace with the plan the server's own configuration gives. You name a check; you never give its plan. The result says definitive:false: the check ran over files this session can write, so a pass is not proof against edits to the tests or what they run. The result gives the run's number and each command's status and the end of its output; check_output reads the rest. The checks:"
	// InPlaceCovers says what a tree's name covers.
	InPlaceCovers = "Not defended: a test process that deliberately forges the test tool's event stream, and a test whose own body can skip being made to skip by source. Covers tracked files and untracked files git does not ignore in the repository that holds the directory the check's commands run in, as they were when the run began, by content; not files git ignores (fixtures, .env, what .gitignore, .git/info/exclude or core.excludesFile hide), not changes inside a nested repository or submodule, not a sibling repository reached by a replace or a go.work, not a change of mode alone; a file outside that was in neither the run nor the tree it names"
)
