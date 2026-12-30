package place

import (
	"slices"
	"strings"
	"testing"

	"github.com/ChristopherDavenport/agentworkspace/ecosystem"
)

// hostsOf is the hosts each ecosystem's fetch may reach.
func hostsOf(t *testing.T, all []ecosystem.Ecosystem) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	for _, e := range all {
		req, err := e.Dependencies(".", nil)
		if err != nil {
			t.Fatal(err)
		}
		out[e.Name()] = req.Hosts
	}
	return out
}

// TestEcosystemsAddsOnlyWhatIsAllowed: a host reaches the ecosystem it is given for and
// no other, the shipped hosts stay, and a later call with none has none of it.
func TestEcosystemsAddsOnlyWhatIsAllowed(t *testing.T) {
	get := func(allow map[string][]string) map[string][]string {
		all, err := Ecosystems(allow)
		if err != nil {
			t.Fatal(err)
		}
		return hostsOf(t, all)
	}
	shipped := get(nil)
	const host = "storage.example.com"
	got := get(map[string][]string{"go": {host, host, shipped["go"][0]}})
	if len(got) != len(shipped) {
		t.Errorf("%d ecosystems, want the %d shipped", len(got), len(shipped))
	}
	for name, hosts := range got {
		want := shipped[name]
		if name == "go" {
			want = append(slices.Clone(want), host)
		}
		if !slices.Equal(hosts, want) {
			t.Errorf("%s may reach %q, want %q", name, hosts, want)
		}
	}
	if after := get(nil); !slices.Equal(after["go"], shipped["go"]) {
		t.Errorf("the shipped go hosts became %q", after["go"])
	}
}

func TestEcosystemsRefusesWhatIsNoPlainHost(t *testing.T) {
	const form = "want one host name"
	for _, tc := range []struct{ host, err string }{
		{"", form},
		{"*", form},
		{"*.example.com", form},
		{"https://example.com", form},
		{"example.com:443", form},
		{"example.com/bucket", form},
		{"user@example.com", form},
		{"example.com.", form},
		{"example..com", form},
		{"-a.example.com", form},
		{"Example.com", form},
		{"intranet", form},
		{"a.example.com b.example.com", form},
		{"example.com\n", form},
		{"127.1", form},
		{"0x7f.0.0.0x1", form},
		{strings.Repeat("a.", 130) + "com", form},
		{"10.0.0.1", "IP address"},
		{"::1", "IP address"},
		{"[::1]", "IP address"},
		{"localhost", "private network"},
		{"LOCALHOST", "private network"},
		{"a.localhost", "private network"},
		{"metadata.google.internal", "private network"},
		{"printer.local", "private network"},
		{"db.default.svc.cluster.local", "private network"},
		{"db.default.svc", "private network"},
		{"localhost.localdomain", "private network"},
		{"gіthub.com", form}, // a Cyrillic i: its xn-- form is what is taken, and shown
	} {
		if _, err := Ecosystems(map[string][]string{"go": {tc.host}}); err == nil || !strings.Contains(err.Error(), tc.err) {
			t.Errorf("%q: error %v, want it to hold %q", tc.host, err, tc.err)
		}
	}
	for name, allow := range map[string]map[string][]string{
		"is not an ecosystem: want one of": {"golang": {"a.example.com"}},
		"names no host":                    {"go": {}},
	} {
		if _, err := Ecosystems(allow); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%v: error %v, want it to hold %q", allow, err, name)
		}
	}
}

// TestAPublicNameLikeAPrivateOneIsTaken: only the ending counts.
func TestAPublicNameLikeAPrivateOneIsTaken(t *testing.T) {
	for _, h := range []string{"local.example.com", "internal.example.com", "svc.example.com", "mylocal.example", "xn--gthub-n4a.com"} {
		if err := CheckFetchHost(h); err != nil {
			t.Errorf("%s: %v", h, err)
		}
	}
}
