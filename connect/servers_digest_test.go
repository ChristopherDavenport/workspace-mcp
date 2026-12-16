package connect

import (
	"strings"
	"testing"
)

// TestAChangedServersDeclarationIsAnotherExecutor: a later connection whose
// declaration of servers differs is not the executor the session started with.
func TestAChangedServersDeclarationIsAnotherExecutor(t *testing.T) {
	first := shape{serversDigest: "sha256:aa"}
	if why := first.differs(first); why != "" {
		t.Errorf("the same declaration differs: %s", why)
	}
	for _, digest := range []string{"sha256:bb", ""} {
		if why := first.differs(shape{serversDigest: digest}); !strings.Contains(why, "declaration of its MCP servers changed") {
			t.Errorf("digest %q: %q", digest, why)
		}
	}
}
