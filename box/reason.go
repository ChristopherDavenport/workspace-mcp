package box

import "errors"

// The reasons a refusal of the peer-place tools and of a place token carries, as a fixed
// code a client reads without matching text. A tool's refusal carries it in the failure
// record of its result (the member "reason"; connect.Reason reads it over the wire and in
// process), a refused child connection carries it in the error ConnectDerived returns (the
// sentinels below answer errors.Is) and in the response header ReasonHeader. The sentences
// are unchanged. A reason names no handle, place id, token or verifier.
const (
	// ReasonUnknownHandle: no derived place of this session has the handle (another
	// session's handle is answered as unknown too).
	ReasonUnknownHandle = "unknown-handle"
	// ReasonHeld: the place's work waits to be brought (its peer returned).
	ReasonHeld = "held"
	// ReasonInUse: a session holds the place now.
	ReasonInUse = "in-use"
	// ReasonGone: the place is over (dropped, expired, or its parent ended).
	ReasonGone = "gone"
	// ReasonBrought: the place's work was brought; nothing is left to open.
	ReasonBrought = "brought"
	// ReasonVerifierTaken: another derived place has the verifier.
	ReasonVerifierTaken = "verifier-taken"
	// ReasonVerifierMalformed: the verifier is not 64 lowercase hex characters.
	ReasonVerifierMalformed = "verifier-malformed"
	// ReasonVerifierEmpty: the verifier is the hash of an empty token.
	ReasonVerifierEmpty = "verifier-empty"
	// ReasonRecordWriteFailed: the record of the parent's children could not be written,
	// so nothing was changed (reissue) or no place was derived (derive).
	ReasonRecordWriteFailed = "record-write-failed"
	// ReasonCap: the session holds as many derived places as it may.
	ReasonCap = "cap"
	// ReasonNotServed: the server's maker keeps no peers' places.
	ReasonNotServed = "not-served"
	// ReasonNotDerivable: the place cannot be derived from (a derived place, mode rw, not
	// running) or the maker holds as many places as it may.
	ReasonNotDerivable = "not-derivable"
	// ReasonUnknownToken: no derived place has this token (a place token connect only).
	ReasonUnknownToken = "unknown-token"
	// ReasonNotReturned: the place's work is not held yet: its peer has not returned.
	ReasonNotReturned = "not-returned"
	// ReasonKept: the maker holds the place and this process cannot open it; drop it.
	ReasonKept = "kept"
	// ReasonWrongBearer: the session was opened with another credential (HTTP header only).
	ReasonWrongBearer = "wrong-bearer"
)

// ReasonHeader is the response header that carries the reason of a refused request whose
// bearer is a known place token (403), or whose session was opened with another bearer.
const ReasonHeader = "X-Workspace-Reason"

// reasonError is an error with a stable reason code. errors.Is matches another reasonError
// of the same code (the sentinels), and what it wraps as usual.
type reasonError struct {
	code string
	err  error
}

func (e *reasonError) Error() string { return e.err.Error() }
func (e *reasonError) Unwrap() error { return e.err }

// Reason is the code, ReasonHeld and the others.
func (e *reasonError) Reason() string { return e.code }

func (e *reasonError) Is(target error) bool {
	t, ok := target.(*reasonError)
	return ok && t.code == e.code
}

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

// The sentinels of the reasons, for errors.Is on what Server.ConnectDerived returns (its error
// also answers errors.Is(err, ErrSecret)). Their own text is a short name; a refusal has the
// sentence of its own.
var (
	ErrUnknownHandle     = &reasonError{ReasonUnknownHandle, errors.New("unknown handle")}
	ErrHeld              = &reasonError{ReasonHeld, errors.New("held")}
	ErrInUse             = &reasonError{ReasonInUse, errors.New("in use")}
	ErrGone              = &reasonError{ReasonGone, errors.New("gone")}
	ErrBrought           = &reasonError{ReasonBrought, errors.New("brought")}
	ErrVerifierTaken     = &reasonError{ReasonVerifierTaken, errors.New("verifier taken")}
	ErrVerifierMalformed = &reasonError{ReasonVerifierMalformed, errors.New("verifier malformed")}
	ErrVerifierEmpty     = &reasonError{ReasonVerifierEmpty, errors.New("verifier empty")}
	ErrRecordWriteFailed = &reasonError{ReasonRecordWriteFailed, errors.New("record write failed")}
	ErrCap               = &reasonError{ReasonCap, errors.New("cap")}
	ErrNotServed         = &reasonError{ReasonNotServed, errors.New("not served")}
	ErrNotDerivable      = &reasonError{ReasonNotDerivable, errors.New("not derivable")}
	ErrUnknownToken      = &reasonError{ReasonUnknownToken, errors.New("unknown token")}
	ErrNotReturned       = &reasonError{ReasonNotReturned, errors.New("not returned")}
	ErrKept              = &reasonError{ReasonKept, errors.New("kept")}
)
