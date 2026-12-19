package box

import "github.com/ChristopherDavenport/workspace-mcp/check"

// The check engine's names, as the box's tests use them.
type (
	checkReport  = check.Report
	statusReport = check.StatusReport
	outputRead   = check.OutputRead
)

const (
	statePassed     = check.StatePassed
	stateFailed     = check.StateFailed
	stateRefused    = check.StateRefused
	stateCancelled  = check.StateCancelled
	toolCheck       = check.ToolCheck
	toolCheckStatus = check.ToolCheckStatus
	toolCheckOutput = check.ToolCheckOutput
	maxNoteBytes    = check.MaxNoteBytes
	maxOutputRead   = check.MaxOutputRead
)

var (
	keepNotes = check.KeepNotes
	clipNote  = check.ClipNote
)
