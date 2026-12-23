package box

import "errors"

// The reasons a refusal of the places tools carries, as a fixed code a client reads without
// matching text, in the failure record of its result (the member "reason"; connect.Reason reads
// it over the wire and in process).
const (
	// ReasonInUse: a session holds the place, or the maker says it is not resting.
	ReasonInUse = "in-use"
	// ReasonGone: the place is over (dropped, landed or brought).
	ReasonGone = "gone"
	// ReasonCap: the server or the maker holds as many places as it may.
	ReasonCap = "cap"
	// ReasonNotServed: the server's maker does not support the call.
	ReasonNotServed = "not-served"
	// ReasonNotDerivable: the place cannot be derived from (no session holds it, mode rw,
	// not running), or the derived place would be wider than its source.
	ReasonNotDerivable = "not-derivable"
)

// reasonError is an error with a stable reason code.
type reasonError struct {
	code string
	err  error
}

func (e *reasonError) Error() string { return e.err.Error() }
func (e *reasonError) Unwrap() error { return e.err }

// Reason is the code, ReasonInUse and the others.
func (e *reasonError) Reason() string { return e.code }

// withReason is err with the reason code; nil stays nil.
func withReason(code string, err error) error {
	if err == nil {
		return nil
	}
	return &reasonError{code: code, err: err}
}

// reasonOf is the reason code err carries, or "".
func reasonOf(err error) string {
	var r interface{ Reason() string }
	if errors.As(err, &r) {
		return r.Reason()
	}
	return ""
}
