// Package workerr classifies failures tied permanently to one input item.
// Infrastructure and network failures must remain unmarked so their item is
// retried without advancing a durable cursor.
package workerr

import (
	"errors"
	"fmt"
)

type permanentError struct{ error }

func (e *permanentError) Permanent() bool { return true }
func (e *permanentError) Unwrap() error   { return e.error }

// Permanent wraps err as an input-specific failure that retries cannot fix.
func Permanent(err error) error {
	if err == nil || IsPermanent(err) {
		return err
	}
	return &permanentError{error: err}
}

// Permanentf formats an input-specific permanent failure.
func Permanentf(format string, args ...any) error {
	return Permanent(fmt.Errorf(format, args...))
}

// IsPermanent reports whether any error in the wrapping chain is marked as
// tied permanently to the current item.
func IsPermanent(err error) bool {
	var marked interface {
		error
		Permanent() bool
	}
	return errors.As(err, &marked) && marked.Permanent()
}
