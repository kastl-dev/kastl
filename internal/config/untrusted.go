package config

import (
	"github.com/kastl-dev/kastl/internal/termsafe"
)

// untrustedError is an error whose message may contain text from the untrusted config
// (e.g. an unknown key in a YAML decode error, a path or a symlink target). Its message
// is neutralized for the terminal; the wrapped error stays available to errors.Is/As.
type untrustedError struct {
	err error
}

// Error returns the wrapped message with control and bidi characters made visible.
func (e untrustedError) Error() string {
	return termsafe.String(e.err.Error())
}

// Unwrap returns the wrapped error.
func (e untrustedError) Unwrap() error {
	return e.err
}

// untrusted wraps err so that its message is safe to print. It returns nil for nil.
func untrusted(err error) error {
	if err == nil {
		return nil
	}
	return untrustedError{err: err}
}
