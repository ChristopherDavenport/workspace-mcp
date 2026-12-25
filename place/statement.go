package place

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/ChristopherDavenport/agentecosystem"
	workspace "github.com/ChristopherDavenport/agentworkspace"
	"github.com/ChristopherDavenport/agentworkspace/ecosystem"
)

// CheckMade is nil when every member and every list item of p is made, the part
// a maker may hand in as its own word. Each member or item that is not made is
// named in the error, since an observed or declared item is the place's own word,
// which the server finds for itself. A made part has no toolchains at all, since
// toolchains are observed. CheckMade does not validate p; Validate does that.
func CheckMade(p workspace.Place) error {
	var errs []error
	member := func(name string, s workspace.Source) {
		if s != workspace.SourceMade {
			errs = append(errs, fmt.Errorf("%s: source %q is not made", name, s))
		}
	}
	if p.Isolation != nil {
		member("isolation", p.Isolation.Source)
	}
	if p.Network != nil {
		member("network", p.Network.Source)
	}
	if p.Files != nil {
		member("files", p.Files.Source)
	}
	if p.Secrets != nil {
		member("secrets", p.Secrets.Source)
	}
	if p.Limits != nil {
		member("limits", p.Limits.Source)
	}
	for _, e := range p.Ecosystems {
		member(fmt.Sprintf("ecosystem %q", e.Name), e.Source)
	}
	if len(p.Toolchains) > 0 {
		errs = append(errs, errors.New("a made part has no toolchains: they are observed"))
	}
	for _, n := range p.Notes {
		member("note", n.Source)
	}
	return errors.Join(errs...)
}

// Statement is the place statement a program serves over ws. The made part is
// checked first: it must Validate and pass CheckMade, so a maker's part that is
// not its own word is refused. With observe set, the place's own members join
// it: the ecosystems ws's directory declares (only a local workspace has one)
// and the toolchains on the place's path, which Observe finds with eco (the
// shipped ecosystems when eco is nil). The result is workspace.MergePlace of the
// made part and those members, so each keeps its own source. A nil made is no
// made part, and with observe unset and no made part the result is empty.
func Statement(ctx context.Context, ws workspace.Workspace, made *workspace.Place, observe bool, eco []ecosystem.Ecosystem) (workspace.Place, error) {
	var m workspace.Place
	if made != nil {
		if err := made.Validate(); err != nil {
			return workspace.Place{}, err
		}
		if err := CheckMade(*made); err != nil {
			return workspace.Place{}, err
		}
		m = *made
	}
	var other workspace.Place
	if observe {
		if eco == nil {
			var err error
			if eco, err = agentecosystem.Defaults(); err != nil {
				return workspace.Place{}, err
			}
		}
		other.Ecosystems = declaredIn(ctx, ws, eco)
		other.Toolchains = Observe(ctx, ws, eco)
	}
	return workspace.MergePlace(m, other), nil
}

// declaredIn is the ecosystems of eco the workspace's project declares. Only a
// local workspace (or one that Unwraps to it) has a directory this process can
// read, so any other gives none:
// a remote workspace's manifests are not seen here.
func declaredIn(ctx context.Context, ws workspace.Workspace, eco []ecosystem.Ecosystem) []workspace.Ecosystem {
	// A workspace that only adds to another, such as a local one with
	// declared servers, says which it is.
	if u, ok := ws.(interface{ Unwrap() workspace.Workspace }); ok {
		ws = u.Unwrap()
	}
	l, ok := ws.(*workspace.Local)
	if !ok {
		return nil
	}
	root, err := os.OpenRoot(l.Root())
	if err != nil {
		return nil
	}
	defer root.Close()
	return Declared(ctx, root, eco)
}
