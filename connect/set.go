package connect

import (
	"context"

	"github.com/ChristopherDavenport/workspace-mcp/internal/bind"
)

// Set is an executor's tools bound as agenttool tools, for a session
// (bind.Set).
type Set = bind.Set

// Bound is one of a Set's tools (bind.Bound).
type Bound = bind.Bound

// Bind binds x's tools (bind.Bind).
func Bind(ctx context.Context, x Executor) (*Set, error) {
	return bind.Bind(ctx, x)
}
