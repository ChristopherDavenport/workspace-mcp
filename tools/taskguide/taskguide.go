// Package taskguide holds what a harness tells the model about work that runs
// as a task (agenttool RFC 0002, What the model is told): the guidance a
// call that hands back a task gives as its immediate result, and the
// names and descriptions of the task tools. Every producer
// of tasks in a harness uses these words, so they are changed in one place.
//
// The wording was tried against a real model: without "arrives by
// itself" and "do not poll", models polled, slept, or waited for a task
// they had no need to wait for.
//
// There is no tool to wait with: end the turn, and the task's end comes as
// a message. The task_wait tool, and task_output's wait_seconds, once held
// a call open for a task's end, and a model with them waited in a loop of
// calls, each a request that sent the whole conversation again, for a
// result that was coming to it anyway. Waiting is ending the turn: the
// task's end starts the next one.
//
// Experimental: it follows agenttool RFC 0002 and changes with it.
package taskguide

import "fmt"

// The task tools' names.
const (
	ListTool   = "tasks"
	OutputTool = "task_output"
	CancelTool = "task_cancel"
)

// Started is the guidance for work running as the task id, for a call's
// immediate result. what names the work in a few words, capitalised, as
// the start of a sentence: "Background process [3]", "The task
// sub-agent".
func Started(what, id string) string {
	return fmt.Sprintf("%s is running as task %s. "+
		"Its result comes to you by itself as a message when it ends, and wakes you if your turn has ended. "+
		"Go on with other work; when what is left needs the result, say so and end your turn: that is how you wait, so do not poll it or sleep. "+
		"Only to look at its output early or to stop it: %s, %s.",
		what, id, OutputTool, CancelTool)
}

// StartedNoOutput is Started for work whose task keeps no output the
// model can read: a task served over MCP, which has no channel for its
// output (agenttool RFC 0002). It names only the stop tool, so the model
// is not told to read output that is not there.
func StartedNoOutput(what, id string) string {
	return fmt.Sprintf("%s is running as task %s. "+
		"Its result comes to you by itself as a message when it ends, and wakes you if your turn has ended. "+
		"Go on with other work; when what is left needs the result, say so and end your turn: that is how you wait, so do not poll it or sleep. "+
		"Only to stop it: %s.",
		what, id, CancelTool)
}

// shared ends every task tool's description.
const shared = " Results of tasks arrive by themselves as messages when they end, whatever you do, and wake you if your turn has ended; " +
	"to wait for one, end your turn. Use this only to look early or to stop one. Never call it in a loop."

// The task tools' descriptions.
const (
	ListDesc   = "List the tasks your calls started (background processes, background sub-agents, any tool's long work): id, tool, state, how long." + shared
	OutputDesc = "Read a task's new output since your last read of it (or its status message when it keeps no output), as it stands now." + shared
	CancelDesc = "Stop a task. Its end is delivered as cancelled." + shared
)
