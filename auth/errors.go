package auth

import "errors"

var (
	ErrUnauthenticated = errors.New("auth: unauthenticated")
	ErrForbidden       = errors.New("auth: forbidden")
)

// These are the short reasons logged when a request is turned away.
const (
	reasonMissingToken  = "missing bearer token"
	reasonTokenTooLarge = "token too large"
	reasonMalformed     = "malformed token"
	reasonAlgorithm     = "algorithm not allowed"
	reasonMissingKeyID  = "missing key id"
	reasonUnknownIssuer = "unknown issuer"
	reasonUnknownKey    = "unknown key id"
	reasonKeyMismatch   = "key not usable for algorithm"
	reasonSignature     = "invalid signature"
	reasonClaims        = "invalid claims"
	reasonSubject       = "invalid subject"
	reasonWallets       = "invalid wallets"
	reasonRoles         = "invalid roles"
	reasonScopes        = "invalid scopes"
	reasonAudience      = "audience mismatch"
	reasonKind          = "principal kind not allowed"
	reasonScope         = "missing scope"
	reasonRole          = "missing role"
)

// Error is a rejection that keeps the reason and the cause for logging while showing only a generic message.
type Error struct {
	Reason string
	Err    error
	status error
}

// Error returns only the generic unauthenticated or forbidden message.
func (e *Error) Error() string {
	return e.sentinel().Error()
}

// Unwrap exposes the generic outcome and the underlying cause so errors.Is can match them.
func (e *Error) Unwrap() []error {
	if e.Err == nil {
		return []error{e.sentinel()}
	}
	return []error{e.sentinel(), e.Err}
}

// sentinel returns the generic outcome, defaulting to unauthenticated.
func (e *Error) sentinel() error {
	if e.status == nil {
		return ErrUnauthenticated
	}
	return e.status
}

// unauthenticated builds an error for a caller whose identity could not be confirmed.
func unauthenticated(reason string, err error) error {
	return &Error{Reason: reason, Err: err, status: ErrUnauthenticated}
}

// forbidden builds an error for a known caller who is not allowed to do this.
func forbidden(reason string) error {
	return &Error{Reason: reason, status: ErrForbidden}
}
