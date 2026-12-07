// Package httperror is the one error shape every UltraFinance HTTP API answers with.
//
// Handlers return an *Error carrying a status, a stable code and a message;
// the handler middleware writes it as JSON and turns any other error into a
// 500 without leaking its text. Every 429 carries Retry-After: the wait the
// refusing code set, or 60 seconds when it set none.
package httperror
