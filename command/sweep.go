package command

// The box command's sweep at start: the containers, egress proxies and networks
// of units that a box that died left behind are removed by the next one.
//
// It does not sweep the maker's places. Their state directory is shared by
// every program of the user that makes checkouts, and recovering a dead run's
// place can take as long as a return, so it is the harness's to ask for, with
// the sweep tool.

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/ChristopherDavenport/agentworkspace/container"
)

// unitLabel is the docker label a box's units' containers and egress sidecars
// carry, with the program's name as its value.
const unitLabel = "io.github.christopherdavenport.workspace-mcp.box.unit"

// sweepTimeout bounds the sweep at start.
const sweepTimeout = 2 * time.Minute

func (o Options) unitLabels() map[string]string {
	return map[string]string{unitLabel: o.name()}
}

// sweepStart removes what dead boxes' units left. container.Sweep takes only
// what this lock directory's owner made and whose lock no live process holds,
// so a running box's units are left, and of the containers and sidecars only
// what carries this program's unit label, so places and other programs' are
// left. A network carries no label: one of this owner's with a free lock, no
// sidecar and no container is removed whatever made it, as nothing uses it.
//
// Nothing waits for it: a make's containers do not carry the label, and a
// container's lock is held before anything of it is made.
//
// It writes to w a line for what it removed and for a failure, and fails
// nothing: the box serves whatever happens here.
func (o Options) sweepStart(ctx context.Context, lockDir string, w io.Writer) {
	ctx, cancel := context.WithTimeout(ctx, sweepTimeout)
	defer cancel()
	name := o.name() + " box"
	say := func(format string, args ...any) {
		fmt.Fprintf(w, "%s: sweep: %s\n", name, oneLine(fmt.Sprintf(format, args...)))
	}
	var opts []container.Option
	if o.docker != nil {
		opts = append(opts, container.WithDocker(o.docker))
	}
	if lockDir != "" {
		opts = append(opts, container.WithLockDir(lockDir))
	}
	removed, err := container.Sweep(ctx, o.unitLabels(), nil, opts...)
	if len(removed) > 0 {
		say("removed the unit containers a box left: %s", strings.Join(removed, ", "))
	}
	if err != nil && ctx.Err() == nil {
		say("the units: %v", err)
	}
	if ctx.Err() != nil {
		say("cut short (%v); the next start sweeps again", context.Cause(ctx))
	}
}

// oneLine is s with its lines joined, as a joined error or docker's standard
// error has several.
func oneLine(s string) string {
	return strings.Join(strings.FieldsFunc(s, func(r rune) bool { return r == '\n' || r == '\r' }), "; ")
}
