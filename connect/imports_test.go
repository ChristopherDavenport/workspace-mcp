package connect

import (
	"bytes"
	"os/exec"
	"strings"
	"testing"
)

// TestOfferAndConnectDoNotDependOnEachOther checks neither package's build
// depends on the other, directly or through a package it imports, so a
// program can link the server alone or the client alone. go list -deps
// names what a package's build needs, and its tests are not in it.
func TestOfferAndConnectDoNotDependOnEachOther(t *testing.T) {
	const module = "github.com/ChristopherDavenport/workspace-mcp/"
	for _, pkg := range []struct{ name, other string }{{"offer", "connect"}, {"connect", "offer"}} {
		var stderr bytes.Buffer
		cmd := exec.Command("go", "list", "-deps", "-f", "{{.ImportPath}}", module+pkg.name)
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("go list -deps %s: %v: %s", pkg.name, err, stderr.String())
		}
		for _, dep := range strings.Fields(string(out)) {
			if dep == module+pkg.other {
				t.Errorf("%s's build depends on %s", pkg.name, pkg.other)
			}
		}
	}
}
