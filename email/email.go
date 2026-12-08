// Package email sends UltraFinance's transactional emails through the Sender interface every provider implements,
// with errors a service can branch on and a stand-in sender used when no provider is set up. A Message is checked
// before it leaves: it must carry a retry key, one recipient, a sender, a subject and both bodies.
package email

import (
	"context"
	"errors"
	"fmt"
	"net/mail"
	"strings"
)

// maxIdempotencyKeyLength is the longest retry key an email provider accepts.
const maxIdempotencyKeyLength = 256

var (
	ErrNotConfigured        = errors.New("email: not configured")
	ErrInvalidMessage       = errors.New("email: invalid message")
	ErrRateLimited          = errors.New("email: rate limited")
	ErrUnavailable          = errors.New("email: provider unavailable")
	ErrUnauthorized         = errors.New("email: provider rejected credentials")
	ErrRefused              = errors.New("email: message refused")
	ErrIdempotencyKeyReused = errors.New("email: idempotency key reused for a different message")
)

// Message is one email to one person, with optional files and a key that makes sending it again harmless.
type Message struct {
	From           string
	To             string
	ReplyTo        string
	Subject        string
	HTML           string
	Text           string
	IdempotencyKey string
	Attachments    []Attachment
}

// validate checks that the message has a key, a sender, one plain recipient address, a one-line subject, both bodies and sound attachments.
func (m Message) validate() error {
	var errs []error
	if strings.TrimSpace(m.IdempotencyKey) == "" {
		errs = append(errs, errors.New("idempotency key is required"))
	}
	if len(m.IdempotencyKey) > maxIdempotencyKeyLength {
		errs = append(errs, fmt.Errorf("idempotency key is longer than %d characters", maxIdempotencyKeyLength))
	}
	if _, err := mail.ParseAddress(m.From); err != nil {
		errs = append(errs, errors.New("from must be an email address, optionally with a name"))
	}
	if _, err := mail.ParseAddress(m.ReplyTo); m.ReplyTo != "" && err != nil {
		errs = append(errs, errors.New("reply-to must be an email address"))
	}
	if addr, err := mail.ParseAddress(m.To); err != nil || addr.Address != m.To {
		errs = append(errs, errors.New("recipient must be one plain email address"))
	}
	if m.Subject == "" || strings.ContainsAny(m.Subject, "\r\n") {
		errs = append(errs, errors.New("subject must be one non-empty line"))
	}
	if m.HTML == "" || m.Text == "" {
		errs = append(errs, errors.New("html and text bodies are both required"))
	}
	errs = append(errs, validateAttachments(m.Attachments)...)
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidMessage, err)
	}
	return nil
}

// Sender sends one email and returns the provider's ID for it; the same key never sends the same message twice.
type Sender interface {
	Send(ctx context.Context, msg Message) (string, error)
}

// DisabledSender stands in when no email provider is set up and refuses every message.
type DisabledSender struct{}

// NewDisabledSender returns a sender that sends nothing and always answers ErrNotConfigured.
func NewDisabledSender() DisabledSender {
	return DisabledSender{}
}

// Send sends nothing and reports that email is not set up.
func (DisabledSender) Send(context.Context, Message) (string, error) {
	return "", ErrNotConfigured
}
