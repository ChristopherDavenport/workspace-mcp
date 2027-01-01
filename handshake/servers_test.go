package handshake

import (
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"slices"
	"testing"
)

// declaration is two servers, every member set.
func declaration() []DeclaredServer {
	return []DeclaredServer{
		{Name: "db", Description: "The <database> & its rows.", Command: "/usr/bin/db-mcp", Args: []string{"--ro", "--port=1"}, Env: map[string]string{"MODE": "ro", "A": "1"}},
		{Name: "docs", Command: "docs-mcp"},
	}
}

// TestServersDigestIsOfTheCanonicalForm pins the canonical form and one
// digest of it: a change to either changes what a client trusted.
func TestServersDigestIsOfTheCanonicalForm(t *testing.T) {
	const form = `[{"name":"db","description":"The \u003cdatabase\u003e \u0026 its rows.","command":"/usr/bin/db-mcp","args":["--ro","--port=1"],"env":[["A","1"],["MODE","ro"]]},{"name":"docs","description":"","command":"docs-mcp","args":[],"env":[]}]`
	const pinned = "sha256:92d483ecb22aab7e697012ad253a85114eec9f8d9ca211f10b24606dc988faf0"
	sum := sha256.Sum256([]byte(form))
	if want := "sha256:" + hex.EncodeToString(sum[:]); want != pinned {
		t.Errorf("the form's digest is %s, pinned %s", want, pinned)
	}
	if got := ServersDigest(declaration()); got != pinned {
		t.Errorf("digest %s, want %s", got, pinned)
	}
}

// TestServersDigestOfSecrets: the names of secrets are in the form, sorted, as
// its last member, and an empty list is as none.
func TestServersDigestOfSecrets(t *testing.T) {
	const form = `[{"name":"a","description":"","command":"c","args":[],"env":[],"secrets":["A","B"]}]`
	sum := sha256.Sum256([]byte(form))
	s := []DeclaredServer{{Name: "a", Command: "c", Secrets: []string{"B", "A"}}}
	if got, want := ServersDigest(s), "sha256:"+hex.EncodeToString(sum[:]); got != want {
		t.Errorf("digest %s, want %s, of %s", got, want, form)
	}
	if !slices.Equal(s[0].Secrets, []string{"B", "A"}) {
		t.Errorf("the caller's names were sorted: %q", s[0].Secrets)
	}
	none := []DeclaredServer{{Name: "a", Command: "c"}}
	empty := []DeclaredServer{{Name: "a", Command: "c", Secrets: []string{}}}
	if ServersDigest(none) != ServersDigest(empty) {
		t.Error("an empty list of secrets changes the digest")
	}
}

// TestServersDigestChangesWithEachMemberAndNotWithOrder: every member of a
// server, and the set of servers, change the digest; the order of the servers
// does not.
func TestServersDigestChangesWithEachMemberAndNotWithOrder(t *testing.T) {
	base := ServersDigest(declaration())
	reversed := declaration()
	slices.Reverse(reversed)
	if got := ServersDigest(reversed); got != base {
		t.Errorf("the order of the servers changes the digest: %s, not %s", got, base)
	}
	seen := map[string]string{base: "the declaration"}
	for _, tc := range []struct {
		name   string
		change func([]DeclaredServer) []DeclaredServer
	}{
		{"name", func(s []DeclaredServer) []DeclaredServer { s[0].Name = "db2"; return s }},
		{"description", func(s []DeclaredServer) []DeclaredServer { s[0].Description = ""; return s }},
		{"command", func(s []DeclaredServer) []DeclaredServer { s[0].Command = "/tmp/db-mcp"; return s }},
		{"an argument", func(s []DeclaredServer) []DeclaredServer { s[0].Args[0] = "--rw"; return s }},
		{"the order of the arguments", func(s []DeclaredServer) []DeclaredServer { slices.Reverse(s[0].Args); return s }},
		{"arguments joined", func(s []DeclaredServer) []DeclaredServer { s[0].Args = []string{"--ro --port=1"}; return s }},
		{"a variable's name", func(s []DeclaredServer) []DeclaredServer {
			env := maps.Clone(s[0].Env)
			delete(env, "A")
			env["B"] = "1"
			s[0].Env = env
			return s
		}},
		{"a variable's value", func(s []DeclaredServer) []DeclaredServer { s[0].Env["MODE"] = "rw"; return s }},
		{"a secret", func(s []DeclaredServer) []DeclaredServer { s[0].Secrets = []string{"T"}; return s }},
		{"a secret's name", func(s []DeclaredServer) []DeclaredServer { s[0].Secrets = []string{"U"}; return s }},
		{"two secrets", func(s []DeclaredServer) []DeclaredServer { s[0].Secrets = []string{"T", "U"}; return s }},
		{"a server removed", func(s []DeclaredServer) []DeclaredServer { return s[:1] }},
		{"a server added", func(s []DeclaredServer) []DeclaredServer {
			return append(s, DeclaredServer{Name: "z", Command: "z"})
		}},
		{"no server", func([]DeclaredServer) []DeclaredServer { return nil }},
	} {
		got := ServersDigest(tc.change(declaration()))
		if other, ok := seen[got]; ok {
			t.Errorf("changing %s gives the digest of %s", tc.name, other)
		}
		seen[got] = tc.name
	}
}
