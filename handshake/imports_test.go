package handshake

import (
	"go/parser"
	"go/token"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestImportsAreTheStandardLibraryAndWire checks the package's own files
// import the standard library and agentworkspace's mcpworkspace/wire, and
// nothing else, so a relay can name the handshake without what a server
// or a client brings.
func TestImportsAreTheStandardLibraryAndWire(t *testing.T) {
	const wirePath = "github.com/ChristopherDavenport/agentworkspace/mcpworkspace/wire"
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		t.Fatal("no source files found")
	}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(token.NewFileSet(), name, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, imp := range f.Imports {
			path, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				t.Fatal(err)
			}
			// A standard library path has no dot in its first element.
			first, _, _ := strings.Cut(path, "/")
			if !strings.Contains(first, ".") || path == wirePath {
				continue
			}
			t.Errorf("%s imports %s; the handshake imports the standard library and %s only", name, path, wirePath)
		}
	}
}
