// Package taskwrap gives a wrapper of an agenttool task exactly the optional
// interfaces of the task it wraps (agenttool.TaskAnswerer, TaskOutput and
// TaskNotifier), which callers find by type assertion. A type has no method
// only some of its values have, so there is a type for each combination, and
// this is the one place that lists them.
package taskwrap

import "github.com/ChristopherDavenport/agenttool"

// Task is a wrapper of a task, without the optional interfaces.
type Task interface {
	agenttool.Task
	// TaskAbout says nothing for a task that does not, so every wrapper has it.
	agenttool.TaskAbout
	// TaskRef gives nil for a task that has none, as TaskAbout says nothing.
	agenttool.TaskRef
	// Wrapper is what made the wrapper, which it compares to tell its own.
	Wrapper() any
}

// With is w with each of a, o and n that is not nil, and none that is. The
// result is w, or a pointer, so it is comparable whatever a, o and n are.
func With(w Task, a agenttool.TaskAnswerer, o agenttool.TaskOutput, n agenttool.TaskNotifier) Task {
	switch {
	case a != nil && o != nil && n != nil:
		return &struct {
			Task
			agenttool.TaskAnswerer
			agenttool.TaskOutput
			agenttool.TaskNotifier
		}{w, a, o, n}
	case a != nil && o != nil:
		return &struct {
			Task
			agenttool.TaskAnswerer
			agenttool.TaskOutput
		}{w, a, o}
	case a != nil && n != nil:
		return &struct {
			Task
			agenttool.TaskAnswerer
			agenttool.TaskNotifier
		}{w, a, n}
	case o != nil && n != nil:
		return &struct {
			Task
			agenttool.TaskOutput
			agenttool.TaskNotifier
		}{w, o, n}
	case a != nil:
		return &struct {
			Task
			agenttool.TaskAnswerer
		}{w, a}
	case o != nil:
		return &struct {
			Task
			agenttool.TaskOutput
		}{w, o}
	case n != nil:
		return &struct {
			Task
			agenttool.TaskNotifier
		}{w, n}
	}
	return w
}
