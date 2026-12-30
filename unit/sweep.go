package unit

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ChristopherDavenport/agentworkspace/container"
)

// sweepTimeout bounds a sweep.
const sweepTimeout = 2 * time.Minute

// Sweep removes the containers, egress sidecars and networks that the units of a
// program that died left. The next one calls it, with the Options it makes its
// own units with. It needs no Set, and nothing need wait for it: a unit's lock is
// held before anything of it is made.
//
// It takes what LockDir's owner made, whose lock no live process holds, and of the
// containers and sidecars only those with every one of o.Labels: so o must have
// labels that only this program's units carry, and with none it removes nothing. A
// network carries no label: one of the owner's with a free lock, no sidecar and no
// container is removed whatever made it, as nothing uses it.
//
// say, which may be nil, is told a line for what was removed and one for what failed. When ctx is
// cancelled Sweep ends without a word: what is left is the next one's.
func Sweep(ctx context.Context, o Options, say func(string)) {
	if say == nil {
		say = func(string) {}
	}
	if len(o.Labels) == 0 {
		say("nothing is swept: the units carry no label to know them by")
		return
	}
	ctx, cancel := context.WithTimeout(ctx, sweepTimeout)
	defer cancel()
	removed, err := container.Sweep(ctx, o.Labels, nil, o.container()...)
	if len(removed) > 0 {
		say("removed the unit containers a dead session left: " + strings.Join(removed, ", "))
	}
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		say(fmt.Sprintf("the units' containers were not all swept in %v; the next start sweeps again", sweepTimeout))
	case ctx.Err() != nil:
	case err != nil:
		say("the units: " + oneLine(err.Error()))
	}
}

// container is what of o agentworkspace's container package is given.
func (o Options) container() []container.Option {
	var opts []container.Option
	if o.Docker != nil {
		opts = append(opts, container.WithDocker(o.Docker))
	}
	if o.LockDir != "" {
		opts = append(opts, container.WithLockDir(o.LockDir))
	}
	return opts
}

// oneLine is s with its lines joined, as a joined error or docker's standard
// error has several.
func oneLine(s string) string {
	return strings.Join(strings.FieldsFunc(s, func(r rune) bool { return r == '\n' || r == '\r' }), "; ")
}
