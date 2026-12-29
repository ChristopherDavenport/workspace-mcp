package command

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"

	workspace "github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/checkout"
	"github.com/ChristopherDavenport/agentworkspace/container"

	"github.com/ChristopherDavenport/workspace-mcp/box"
	"github.com/ChristopherDavenport/workspace-mcp/tools"
	"github.com/ChristopherDavenport/workspace-mcp/unit"
)

// usageError is a fault of what the box was given, which the command answers with
// exit status 2.
type usageError struct{ err error }

func (e *usageError) Error() string { return e.err.Error() }
func (e *usageError) Unwrap() error { return e.err }

// BoxServerOptions say what NewBoxServer makes a box server of.
type BoxServerOptions struct {
	// Config is what the places are made from. The box command reads it from a file,
	// which it holds to more than NewBoxServer can: that no project could have written it.
	// NewBoxServer takes a copy of what such a file could say of it, so a later write to
	// anything it holds changes nothing, and refuses a value the copy would not keep.
	Config BoxConfig
	// Dir is the location the places are made over, absolute, and Workdir the directory
	// below it a session starts in, relative; "" is Dir itself.
	Dir, Workdir string
	// MaxRead is the read limit asked of each place's offering; zero is the tools'.
	MaxRead int64
	// Units are the MCP servers the box offers apart from the place, and UnitProxyImage
	// the image of their egress sidecars; "" is each unit's own. A secret's value is the
	// caller's to keep out of this process's environment, which docker, git and the
	// ecosystems' tools inherit: the box command takes its own out.
	Units          []unit.Unit
	UnitProxyImage string
	// MaxLimits, MaxPlaces and LooksSecret are the maker's (checkout.DockerOptions).
	MaxLimits   workspace.MakeLimits
	MaxPlaces   int
	LooksSecret func(path string) bool
	// Found, when set, is shown each running persistent place a make would take, before
	// it is taken, with what the place's own program, which is of the release that made the
	// place, printed when asked for its version, or why it could not be asked. An error
	// refuses the place.
	Found func(made workspace.Made, version string, err error) error
	// OnStartError, when set, is told why a unit did not start, before the client is
	// answered, whose answer says only that it did not. No secret the unit was given is in it.
	OnStartError func(name string, err error)
	// Self is the program the places run as their offering and the egress sidecars as
	// theirs: a static linux build of this program. Empty is this process's own
	// executable, which is right for the command and wrong for a test binary.
	Self string
	// Say is told the ecosystems the places get, before NewBoxServer returns. Warn is told
	// what a result does not show, the sweep of dead units' containers among it, from any
	// goroutine, until the BoxServer is closed. Each may be nil.
	Say, Warn func(line string)
}

// loadBox is what the config file at path says of a box server over dir. A fault of the
// file is a usage error.
func loadBox(path, dir string, say func(string)) (BoxServerOptions, error) {
	fail := func(err error) (BoxServerOptions, error) {
		return BoxServerOptions{}, &usageError{fmt.Errorf("--config %s: %w", path, err)}
	}
	file, err := loadBoxConfig(path)
	if err != nil {
		return fail(err)
	}
	if file.namesGoneMember() {
		say(goneMemberNote)
	}
	if what := file.own(); what != "" {
		in, err := within(path, dir)
		if err == nil && in {
			err = fmt.Errorf("it %s, so it must be outside --dir, where the tools could rewrite it", what)
		}
		if err != nil {
			return fail(err)
		}
	}
	units, err := boxUnits(file.Servers)
	return BoxServerOptions{Config: file.BoxConfig, Units: units}, err
}

// BoxServer is a box server and what it holds open.
type BoxServer struct {
	// Server serves sessions: Connect gives each client a session of its own, and every
	// session of one BoxServer is held by this process, which is what derive needs: its
	// source is a place a session of the same server holds.
	Server *box.Server
	// Units are the box's units, nil when it has none.
	Units *unit.Set

	// The config's state_dir and lock_dir, which the listener keeps its token out of.
	stateDir, lockDir string

	closers   []func() error
	closed    bool
	stopSweep context.CancelFunc
	swept     chan struct{} // closed when the sweep has ended; nil when none began
	ended     sync.Once     // CloseUnits
}

// NewBoxServer makes the box server the box command serves, for a program that
// serves it itself, such as a harness that gives each agent a session of its own: it
// calls Server.Connect for each. It makes no place and starts no unit. In the background,
// until CloseUnits, it removes what the units of a program that died left behind. A fault of
// what it was given is a usage error. The caller closes the BoxServer, which ends the
// sessions and settles their places.
func (o Options) NewBoxServer(ctx context.Context, b BoxServerOptions) (*BoxServer, error) {
	bs := &BoxServer{}
	fail := func(err error, usage bool) (*BoxServer, error) {
		err = errors.Join(err, bs.Close())
		if usage {
			return nil, &usageError{err}
		}
		return nil, err
	}
	if b.Say == nil {
		b.Say = func(string) {}
	}
	if b.Warn == nil {
		b.Warn = func(string) {}
	}
	// The copy is what is checked, so that what passed is what is used.
	var err error
	if b.Config, err = b.Config.copied(); err != nil {
		return fail(err, true)
	}
	if err := b.Config.check(); err != nil {
		return fail(err, true)
	}
	if b.MaxRead < 0 {
		return fail(fmt.Errorf("MaxRead %d is negative", b.MaxRead), true)
	}
	bs.stateDir, bs.lockDir = b.Config.StateDir, b.Config.LockDir
	self := b.Self
	if self == "" {
		if self, err = os.Executable(); err != nil {
			return fail(err, false)
		}
	}
	if len(b.Units) > 0 {
		uo := o.unitOptions(b.Config.LockDir)
		uo.Proxy = &container.ProxySidecar{Binary: self, Args: o.words("box", "egress"), Image: b.UnitProxyImage}
		units, err := unit.New(b.Units, uo)
		if err != nil {
			return fail(err, true)
		}
		bs.Units = units
	}
	plan, nw, eco, err := o.boxPlan(ctx, b, self)
	if err != nil {
		return fail(err, true)
	}
	m, err := checkout.NewDocker(plan)
	if err != nil {
		return fail(err, false)
	}
	// A program's own sets are asked for over the location, only for what
	// they define. The standard set needs no workspace for that.
	var (
		ws    workspace.Workspace
		files *tools.Files
	)
	if o.Sets != nil {
		local, err := workspace.NewLocal(b.Dir, tools.DefaultEnv(nil))
		if err != nil {
			return fail(fmt.Errorf("the location %s: %w", b.Dir, err), false)
		}
		bs.closers = append(bs.closers, local.Close)
		ws, files = local, tools.NewFiles(local)
	}
	sets, err := o.sets(ws, files)
	if err != nil {
		return fail(err, false)
	}
	// The language set and the flags that make the place's program run the servers are
	// the box's own to add when box.Options.Language names them.
	opts := o.boxOptions(b, m, nw, eco, sets)
	opts.Ecosystems = plan.Ecosystems
	if err := checkRequest(opts.Request); err != nil {
		return fail(err, true)
	}
	// The maker's own words of a refused check are the server's log, not the model's.
	opts.OnError = func(ref string, err error) { b.Warn(fmt.Sprintf("check %s: %v", ref, err)) }
	// A nil *unit.Set in the interface would not be nil.
	if bs.Units != nil {
		opts.Units = toldUnits{Set: bs.Units, failed: b.OnStartError}
	}
	srv, err := box.NewServer(opts)
	if err != nil {
		return fail(err, false)
	}
	bs.Server = srv
	// The person is told what a new place gets, and by which of the project's files.
	if len(eco) > 0 {
		found := make([]string, len(eco))
		for i, e := range eco {
			found[i] = e.Name + " (" + e.Detected + ")"
		}
		b.Say("ecosystems: " + strings.Join(found, ", "))
	}
	ctx, bs.stopSweep = context.WithCancel(ctx)
	bs.swept = make(chan struct{})
	go func() {
		defer close(bs.swept)
		unit.Sweep(ctx, o.unitOptions(b.Config.LockDir), func(line string) { b.Warn("sweep: " + line) })
	}()
	return bs, nil
}

// toldUnits are a box's units, whose failed starts are told to failed, which may be nil.
type toldUnits struct {
	*unit.Set
	failed func(name string, err error)
}

func (u toldUnits) StartServer(ctx context.Context, name string, stderr io.Writer) (workspace.Process, error) {
	p, err := u.Set.StartServer(ctx, name, stderr)
	if err != nil && u.failed != nil {
		u.failed(name, err)
	}
	return p, err
}

// CloseUnits cuts the sweep short and closes the box's units, before the server is
// closed: a session's close waits for its requests, a unit's start among them, which this
// cancels. A second call does nothing.
func (b *BoxServer) CloseUnits() (err error) {
	b.ended.Do(func() {
		if b.swept != nil {
			b.stopSweep()
			<-b.swept
		}
		if b.Units != nil {
			err = b.Units.Close()
		}
	})
	return err
}

// Close closes the units, then the server, which settles its sessions' places, then
// what the server was built over. It may be called twice.
func (b *BoxServer) Close() error {
	if b.closed {
		return nil
	}
	b.closed = true
	errs := []error{b.CloseUnits()}
	if b.Server != nil {
		errs = append(errs, b.Server.Close())
	}
	for i := len(b.closers) - 1; i >= 0; i-- {
		errs = append(errs, b.closers[i]())
	}
	return errors.Join(errs...)
}
