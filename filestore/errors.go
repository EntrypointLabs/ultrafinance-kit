package filestore

import (
	"errors"
	"fmt"
)

// ValidationError reports that an input value was missing or not acceptable.
type ValidationError struct {
	Field   string
	Message string
}

// NewValidationError builds a ValidationError for the named field with a reason.
func NewValidationError(field, msg string) *ValidationError {
	return &ValidationError{Field: field, Message: msg}
}

// Error returns a readable message naming the bad field and why it was rejected.
func (e *ValidationError) Error() string {
	return fmt.Sprintf("filestore: invalid %s: %s", e.Field, e.Message)
}

// StorageError reports that talking to the storage service failed during an operation.
type StorageError struct {
	Op  string
	Err error
}

// NewStorageError wraps a storage failure together with the name of the step that failed.
func NewStorageError(op string, err error) *StorageError {
	return &StorageError{Op: op, Err: err}
}

// Error returns a readable message naming the failed step and the cause.
func (e *StorageError) Error() string {
	return fmt.Sprintf("filestore: %s: %v", e.Op, e.Err)
}

// Unwrap gives back the original error so callers can inspect it.
func (e *StorageError) Unwrap() error {
	return e.Err
}

// IsValidation reports whether an error came from bad input rather than a storage failure.
func IsValidation(err error) bool {
	var v *ValidationError
	return errors.As(err, &v)
}
