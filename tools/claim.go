package tools

import (
	"context"
	"encoding/json"

	"github.com/ChristopherDavenport/agenttool"
)

// FileFacts is the facts claim of a tool of another package that takes one
// file in the argument field, the claim read makes for its path: the file as
// the workspace names it, and the link it leads to when that is another path,
// with the arguments carrying the stamp of them. A call that names no file
// claims def (such as "." for the whole workspace). name is the tool's own
// name, which the stamp is bound to. The tool checks the stamp when it runs
// with Files.CheckFile. A tool that adds subjects of its own wraps it; the stamp
// binds the file's facts alone.
func FileFacts(f *Files, name, field, def string) func(context.Context, json.RawMessage) (agenttool.Facts, error) {
	return pathFacts(f, name, field, def)
}

// CheckFile is the side of the stamp a tool of another package that took
// FileClaim makes when it runs: a call that carries a stamp runs only if the
// facts of file, read now, are the ones it was allowed on. A call with no
// stamp is not checked.
func (f *Files) CheckFile(name, def, file, stamp string) error {
	return f.checkTouched(name, def, file, stamp)
}

// ExactArgs is t, refusing, when it runs, arguments with a key that is one of
// the fields of Args in another case, as every tool of this package does.
func ExactArgs[Args any](t agenttool.Tool) agenttool.Tool { return exactArgs[Args](t) }
