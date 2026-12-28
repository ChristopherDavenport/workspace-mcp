package connect

import (
	"errors"
)

// reasonError is a tool's error with the stable reason code its failure record carried.
type reasonError struct {
	code string
	err  error
}

func (e *reasonError) Error() string { return e.err.Error() }
func (e *reasonError) Unwrap() error { return e.err }

// Reason is the code, one of package box's Reason constants.
func (e *reasonError) Reason() string { return e.code }

// withReason is err with the reason the failure record in details carries, when it carries one and
// err has none already (in process the error has its own).
func withReason(details any, err error) error {
	if Reason(err) != "" {
		return err
	}
	f, ok := failureOf(details)
	if !ok || f.Reason == "" {
		return err
	}
	return &reasonError{code: f.Reason, err: err}
}

// Reason is the stable reason code of a refusal a box's places tools gave (derive, reopen,
// bring, land, drop, derived): box.ReasonInUse, box.ReasonGone and the others, or "" for an
// error that carries none. It reads the code the same over the wire, through an executor's
// Call, and in process; over the wire the session must have asked for the places set, or
// another (ConnectOptions.Sets). The error's text is never what to match.
func Reason(err error) string {
	var r interface{ Reason() string }
	if errors.As(err, &r) {
		return r.Reason()
	}
	return ""
}
