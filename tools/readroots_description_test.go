package tools

import (
	"strings"
	"testing"
)

// The reading tools name the read roots in their descriptions only when the
// workspace has some, so a command line or a served workspace with none is
// not told of roots it cannot use.
func TestReadingToolsNameReadRootsOnlyWhenTheWorkspaceHasThem(t *testing.T) {
	const phrase = "read roots"
	plain := newWS(t, t.TempDir())
	withRoots, _, _, _ := rooted(t)
	for _, tc := range []struct {
		name string
		desc func(*Files) string
	}{
		{"read", func(f *Files) string { return Read(f).Description() }},
		{"glob", func(f *Files) string { return Glob(f).Description() }},
		{"grep", func(f *Files) string { return Grep(f).Description() }},
		{"ls", func(f *Files) string { return LS(f).Description() }},
	} {
		if d := tc.desc(plain); strings.Contains(d, phrase) {
			t.Errorf("%s over a workspace with no read roots names them: %q", tc.name, d)
		}
		if d := tc.desc(withRoots); !strings.Contains(d, phrase) {
			t.Errorf("%s over a workspace with read roots does not name them: %q", tc.name, d)
		}
	}
}
