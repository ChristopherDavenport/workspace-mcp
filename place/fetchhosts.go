package place

import (
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"regexp"
	"slices"
	"strings"

	"github.com/ChristopherDavenport/agentecosystem"
	"github.com/ChristopherDavenport/agentworkspace/ecosystem"
)

// Ecosystems is the shipped ecosystems, in name order, with the hosts of allow, by
// ecosystem, added to those each one's fetch may reach. allow is the person's own
// setting (the box config's fetch_allow) and never a project's file: a host in it is
// open to whatever a fetch runs. A name that is not a shipped ecosystem with a fetch,
// and a host that is not a plain public DNS name (CheckFetchHost), is an error.
func Ecosystems(allow map[string][]string) ([]ecosystem.Ecosystem, error) {
	if len(allow) == 0 {
		return agentecosystem.Defaults()
	}
	configs, err := agentecosystem.Shipped()
	if err != nil {
		return nil, err
	}
	names := slices.Sorted(maps.Keys(configs))
	for _, name := range slices.Sorted(maps.Keys(allow)) {
		c, ok := configs[name]
		switch {
		case !ok:
			return nil, fmt.Errorf("%q is not an ecosystem: want one of %s", name, strings.Join(names, ", "))
		case c.Fetch == nil:
			return nil, fmt.Errorf("the ecosystem %s has no fetch", name)
		case len(allow[name]) == 0:
			return nil, fmt.Errorf("%s names no host", name)
		}
		for _, h := range allow[name] {
			if err := CheckFetchHost(h); err != nil {
				return nil, fmt.Errorf("%s: %q: %w", name, h, err)
			}
			if !slices.Contains(c.Fetch.Hosts, h) {
				c.Fetch.Hosts = append(c.Fetch.Hosts, h)
			}
		}
	}
	out := make([]ecosystem.Ecosystem, 0, len(names))
	for _, name := range names {
		e, err := agentecosystem.FromConfig(name, configs[name])
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, nil
}

// hostName is a DNS name of two labels or more in lower case, whose last label starts
// with a letter: so no wildcard, scheme, port, path or address, however written.
var hostName = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]([a-z0-9-]{0,61}[a-z0-9])?$`)

// notPublic are the endings of names that mean this machine or a private network.
var notPublic = []string{"localhost", "localdomain", "local", "internal", "svc"}

// CheckFetchHost refuses a host that is not one plain DNS name a fetch could be let
// through to: a wildcard, a scheme, a port, a path, an IP address, and a name that by its
// ending is this machine's or a private network's. It looks at the name alone and asks no
// DNS. That a public name leads to a private address is the fetch proxy's to refuse, which
// checks the address each time it connects.
func CheckFetchHost(h string) error {
	bare := strings.TrimSuffix(strings.TrimPrefix(h, "["), "]")
	if _, err := netip.ParseAddr(bare); err == nil {
		return errors.New("an IP address is not taken: name the host")
	}
	last := strings.ToLower(h[strings.LastIndexByte(h, '.')+1:])
	if slices.Contains(notPublic, last) {
		return fmt.Errorf("a name ending in %s is this machine's or a private network's, which a fetch may not reach", last)
	}
	if len(h) > 253 || !hostName.MatchString(h) {
		return errors.New("want one host name in lower case, such as storage.example.com, with no wildcard, scheme, port or path")
	}
	return nil
}
