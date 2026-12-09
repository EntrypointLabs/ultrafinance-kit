// Package httperror is the one error shape every UltraFinance HTTP API answers with: a status, a stable code and a
// message, written as JSON by Handle and Write.
package httperror

import "net/http"

// These are the short error codes sent to API clients.
const (
	CodeBadRequest    = "bad_request"
	CodeUnauthorized  = "unauthorized"
	CodeForbidden     = "forbidden"
	CodeNotFound      = "not_found"
	CodeConflict      = "conflict"
	CodeUnprocessable = "unprocessable"
	CodeInternal      = "internal"
)

// Error is an API error with its HTTP status, short code, message and cause; Public lets a server error show its message, and Transient marks a refusal that rests on state or time that can change, made before anything was done.
type Error struct {
	Status    int
	Code      string
	Message   string
	Err       error
	Public    bool
	Transient bool
}

// Error returns the message, followed by the cause when there is one.
func (e *Error) Error() string {
	if e.Err == nil {
		return e.Message
	}
	return e.Message + ": " + e.Err.Error()
}

// Unwrap returns the underlying cause.
func (e *Error) Unwrap() error {
	return e.Err
}

// Wrap returns a copy of the error with the given cause attached.
func (e *Error) Wrap(err error) *Error {
	wrapped := *e
	wrapped.Err = err
	return &wrapped
}

// AsTransient returns a copy of the error marked as a refusal that rests on state or time that can change, so a retry key never keeps it; only mark a refusal made before the request changed anything.
func (e *Error) AsTransient() *Error {
	marked := *e
	marked.Transient = true
	return &marked
}

// New builds an API error from a status, code and message.
func New(status int, code, msg string) *Error {
	return &Error{Status: status, Code: code, Message: msg}
}

// BadRequest builds a 400 error for invalid input.
func BadRequest(msg string) *Error {
	return New(http.StatusBadRequest, CodeBadRequest, msg)
}

// Unauthorized builds a 401 error for a caller who is not signed in.
func Unauthorized(msg string) *Error {
	return New(http.StatusUnauthorized, CodeUnauthorized, msg)
}

// Forbidden builds a 403 error for a caller who is not allowed.
func Forbidden(msg string) *Error {
	return New(http.StatusForbidden, CodeForbidden, msg)
}

// NotFound builds a 404 error for something that does not exist.
func NotFound(msg string) *Error {
	return New(http.StatusNotFound, CodeNotFound, msg)
}

// Conflict builds a 409 error for a clash with the current state.
func Conflict(msg string) *Error {
	return New(http.StatusConflict, CodeConflict, msg)
}

// Unprocessable builds a 422 error for input that is well formed but not acceptable.
func Unprocessable(msg string) *Error {
	return New(http.StatusUnprocessableEntity, CodeUnprocessable, msg)
}

// Unavailable builds a 503 error whose message is written for the caller and shown to them.
func Unavailable(code, msg string) *Error {
	return &Error{Status: http.StatusServiceUnavailable, Code: code, Message: msg, Public: true}
}

// Internal builds a 500 error for an unexpected server problem.
func Internal(msg string) *Error {
	return New(http.StatusInternalServerError, CodeInternal, msg)
}
