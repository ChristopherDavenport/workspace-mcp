package command

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	workspace "github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/checkout"
	"github.com/ChristopherDavenport/agentworkspace/container"

	"github.com/ChristopherDavenport/workspace-mcp/box"
	lang "github.com/ChristopherDavenport/workspace-mcp/language"
	"github.com/ChristopherDavenport/workspace-mcp/tools"
	"github.com/ChristopherDavenport/workspace-mcp/unit"
)

// usageError is a fault of what the box was given, which the command answers with
// exit status 2.
type usageError struct{ err error }

func (e *usageError) Error() string { return e.err.Error() }
func (e *usageError) Unwrap() error { return e.err }

// BoxServerOptions say what NewBoxServer makes a box server of: what the box
// command's flags say.
type BoxServerOptions struct {
	// Config is the box config file (required), and Dir the location the places are
	// made over, absolute.
	Config, Dir string
	// MaxRead is the read limit asked of each place's offering; zero is the tools'.
	MaxRead int64
	// AllowRW and AllowPersistent let a session's make choose them.
	AllowRW, AllowPersistent bool
	// Self is the program the places run as their offering and the egress sidecars as
	// theirs: a static linux build of this program. Empty is this process's own
	// executable, which is right for the command and wrong for a test binary.
	Self string
	// Stderr is where what a result does not show is logged; nil is nowhere.
	Stderr io.Writer
}

// BoxServer is a box server and what it holds open.
type BoxServer struct {
	// Server serves sessions: Connect gives each client a session of its own, and every
	// session of one BoxServer is held by this process, which is what a peer's derived
	// place needs (its redeem secret opens it at the server that made it).
	Server *box.Server
	// Units are the box's units, nil when it has none.
	Units *unit.Set

	cfg     boxConfig
	closers []func() error
	closed  bool
}

// NewBoxServer makes the box server the box command serves, for a program that
// serves it itself, such as a harness that gives each peer a session of its own: it
// calls Server.Connect for each. A fault of what it was given is a usage error. The
// caller closes the BoxServer, which ends the sessions and settles their places.
func (o Options) NewBoxServer(ctx context.Context, b BoxServerOptions) (*BoxServer, error) {
	bs := &BoxServer{}
	fail := func(err error, usage bool) (*BoxServer, error) {
		err = errors.Join(err, bs.Close())
		if usage {
			return nil, &usageError{err}
		}
		return nil, err
	}
	if b.Config == "" {
		return fail(errors.New("--config is required: the place's image is named there"), true)
	}
	cfg, err := loadBoxConfig(b.Config)
	if err != nil {
		return fail(fmt.Errorf("--config %s: %w", b.Config, err), true)
	}
	bs.cfg = cfg
	self := b.Self
	if self == "" {
		if self, err = os.Executable(); err != nil {
			return fail(err, false)
		}
	}
	// The units come first: their secrets are read and taken out of this
	// process's environment before anything is started.
	if len(cfg.Servers) > 0 {
		if in, err := within(b.Config, b.Dir); err != nil || in {
			if err == nil {
				err = errors.New("it declares servers, so it must be outside --dir, where the tools could rewrite it")
			}
			return fail(fmt.Errorf("--config %s: %w", b.Config, err), true)
		}
		list, err := boxUnits(cfg.Servers)
		if err != nil {
			return fail(err, false)
		}
		units, err := unit.New(list, unit.Options{
			Proxy:   &container.ProxySidecar{Binary: self, Args: o.words("box", "egress")},
			LockDir: cfg.LockDir,
			Labels:  o.unitLabels(),
			Docker:  o.docker,
		})
		if err != nil {
			return fail(err, true)
		}
		bs.Units = units
	}
	plan, nw, names, err := o.boxPlan(cfg, b.Dir, self)
	if err != nil {
		return fail(err, true)
	}
	plan.Docker = o.docker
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
			return fail(fmt.Errorf("--dir %s: %w", b.Dir, err), false)
		}
		bs.closers = append(bs.closers, local.Close)
		ws, files = local, tools.NewFiles(local)
	}
	sets, err := o.sets(ws, files)
	if err != nil {
		return fail(err, false)
	}
	// The language set is relayed from the place like the standard one: the box
	// builds it here to know its definitions, and the place's program serves it.
	// Nothing in this process asks a server anything.
	if len(cfg.LanguageServers) > 0 {
		prov, err := lang.New(lang.Options{Enabled: cfg.LanguageServers, MaxRunning: cfg.LanguageServersMax, AllowStart: o.AllowStart})
		if err != nil {
			return fail(err, true)
		}
		bs.closers = append(bs.closers, prov.Close)
		sets = append(sets, prov.Builder())
	}
	opts := o.boxOptions(cfg, boxFlags{dir: b.Dir, maxRead: b.MaxRead, allowRW: b.AllowRW, allowPersistent: b.AllowPersistent}, m, nw, names, sets)
	if err := checkRequest(opts.Request); err != nil {
		return fail(err, true)
	}
	// The maker's own words of a refused check are the server's log, not the model's.
	opts.OnError = func(ref string, err error) {
		if b.Stderr != nil {
			fmt.Fprintf(b.Stderr, "%s: check %s: %v\n", o.name()+" box", ref, err)
		}
	}
	// A nil *unit.Set in the interface would not be nil.
	if bs.Units != nil {
		opts.Units = bs.Units
	}
	srv, err := box.NewServer(opts)
	if err != nil {
		return fail(err, false)
	}
	bs.Server = srv
	return bs, nil
}

// CloseUnits closes the box's units, before the server is closed: a session's close
// waits for its requests, a unit's start among them, which this cancels.
func (b *BoxServer) CloseUnits() error {
	if b.Units == nil {
		return nil
	}
	return b.Units.Close()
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
