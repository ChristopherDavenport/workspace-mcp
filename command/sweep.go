package command

// The box command's sweep at start: what a box that died left behind, its
// places and its units' containers and networks, is settled by the next one.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	workspace "github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/container"
)

// unitLabel is the docker label a box's units' containers and egress sidecars
// carry, with the program's name as its value. The sweep removes only what
// carries it.
const unitLabel = "io.github.christopherdavenport.workspace-mcp.box.unit"

// sweepTimeout bounds the sweep at start, the units' and the places' together.
const sweepTimeout = 2 * time.Minute

func (o Options) unitLabels() map[string]string {
	return map[string]string{unitLabel: o.name()}
}

// sweepStart settles what dead boxes left: first the units' containers, their
// egress and networks, then m's places. container.Sweep takes only what this
// lock directory's owner made, that carries the unit label and whose lock no
// live process holds, so a running box's units and other programs' containers
// are left. It writes to w a line for each thing a person should know and for
// each failure, and fails nothing: the box serves whatever happens here.
func (o Options) sweepStart(ctx context.Context, m workspace.Maker, lockDir string, w io.Writer) {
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
	if ctx.Err() == nil {
		swept, err := m.Sweep(ctx)
		failed := false
		for _, s := range swept {
			failed = failed || s.Err != ""
			if line := sweptLine(s); line != "" {
				say("%s", line)
			}
		}
		// A failed place's error is in its line.
		if err != nil && !failed && ctx.Err() == nil {
			say("the places: %v", err)
		}
	}
	if err := ctx.Err(); err != nil {
		say("cut short (%v); the next start sweeps again", context.Cause(ctx))
	}
}

// sweptLine is what a person should know of what the sweep did with one place,
// or "" when it did nothing: a place kept or busy.
func sweptLine(s workspace.Swept) string {
	var parts []string
	if r := s.Returned; r != nil {
		for _, repo := range r.Repos {
			if repo.Branch != "" && repo.Err == "" {
				parts = append(parts, fmt.Sprintf("%s is on branch %s", repo.Path, repo.Branch))
			}
			if repo.Bundle != "" {
				parts = append(parts, fmt.Sprintf("%s has a bundle kept at %s", repo.Path, repo.Bundle))
			}
			if repo.Clone != "" {
				parts = append(parts, fmt.Sprintf("%s has its clone kept at %s", repo.Path, repo.Clone))
			}
		}
	}
	if s.Err != "" {
		parts = append(parts, s.Err)
	}
	var what string
	switch s.Action {
	case "returned":
		what = "was recovered and returned"
	case "abandoned":
		what = "had its abandon finished"
	case "unmade":
		what = "was never finished being made, and was removed"
	case "failed":
		what = "could not be settled"
	default:
		return ""
	}
	line := fmt.Sprintf("the place %s %s", s.ID, what)
	if len(parts) > 0 {
		line += ": " + strings.Join(parts, "; ")
	}
	return line
}

// oneLine is s with its lines joined, as a joined error or docker's standard
// error has several.
func oneLine(s string) string {
	return strings.Join(strings.FieldsFunc(s, func(r rune) bool { return r == '\n' || r == '\r' }), "; ")
}

// afterSweep is a maker whose Make and Persistent wait for the sweep at start.
// A Make beside a Sweep of the same state directory is not safe in every
// instant: between Make's making a place's directory and its locking it, a
// sweep takes it for one a dead Make left, and removes it. And a place a dead
// box left over the location refuses a make until it is swept.
type afterSweep struct {
	workspace.Maker
	swept      <-chan struct{}
	ending     <-chan struct{} // closed when the box is ending
	persistent func(context.Context, string) (workspace.Made, bool, error)
}

// wait waits for the sweep. A box that is ending cuts the sweep short, and
// what waited for it is refused.
func (a afterSweep) wait(ctx context.Context) error {
	select {
	case <-a.swept:
	case <-a.ending:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case <-a.ending:
		return errors.New("the box is ending")
	default:
		return nil
	}
}

func (a afterSweep) Make(ctx context.Context, req workspace.MakeRequest) (workspace.Made, error) {
	if err := a.wait(ctx); err != nil {
		return workspace.Made{}, err
	}
	return a.Maker.Make(ctx, req)
}

func (a afterSweep) Persistent(ctx context.Context, location string) (workspace.Made, bool, error) {
	if err := a.wait(ctx); err != nil {
		return workspace.Made{}, false, err
	}
	return a.persistent(ctx, location)
}
