package homun

import "errors"

type failureIDError struct {
	id  string
	err error
}

func (e *failureIDError) Error() string {
	return e.err.Error()
}

func (e *failureIDError) Unwrap() error {
	return e.err
}

// WithFailureID wraps err with an explicit failure identifier for SameFailure
// shrinking and programmatic inspection via FailureIDOf.
// Returns nil if err is nil, and returns err unchanged if id is empty.
func WithFailureID(id string, err error) error {
	if err == nil {
		return nil
	}
	if id == "" {
		return err
	}
	return &failureIDError{id: id, err: err}
}

// FailureIDOf extracts the failure identifier attached to err via WithFailureID,
// unwrapping through standard error chains.
func FailureIDOf(err error) (string, bool) {
	if fe, ok := errors.AsType[*failureIDError](err); ok {
		return fe.id, true
	}
	return "", false
}
