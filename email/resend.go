// Sends email through Resend using its official Go client. Every request carries the message's retry key
// as Resend's Idempotency-Key, has a time limit, and goes only to Resend's own address. Failures are turned
// into the package errors with the API key removed from their text.

package email

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/resend/resend-go/v4"

	"github.com/EntrypointLabs/ultrafinance-kit/logger"

	"github.com/EntrypointLabs/ultrafinance-kit/pqtls"
)

// These fix where Resend lives, how long one request may take and the name Resend gives a reused key.
const (
	resendBaseURL   = "https://api.resend.com/"
	resendKeyReused = "invalid_idempotent_request"
	defaultTimeout  = 10 * time.Second
)

// ResendConfig holds the API key for Resend and how long one request may take.
type ResendConfig struct {
	APIKey  string
	Timeout time.Duration
}

// String describes the config for logs with the API key hidden.
func (c ResendConfig) String() string {
	key := ""
	if c.APIKey != "" {
		key = logger.RedactedValue
	}
	return fmt.Sprintf("resend{api_key=%s timeout=%s}", key, c.Timeout)
}

// GoString describes the config the same way as String so the API key stays hidden.
func (c ResendConfig) GoString() string {
	return c.String()
}

// validate checks that an API key is set and the time limit is not negative.
func (c ResendConfig) validate() error {
	if strings.TrimSpace(c.APIKey) == "" {
		return fmt.Errorf("%w: api key is required", ErrNotConfigured)
	}
	if c.Timeout < 0 {
		return errors.New("email: invalid resend config: timeout must not be negative")
	}
	return nil
}

// ResendSender sends email through the Resend API.
type ResendSender struct {
	client *resend.Client
}

// NewResendSender checks the config and builds a Resend sender; a missing API key gives ErrNotConfigured.
func NewResendSender(cfg ResendConfig) (*ResendSender, error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	baseURL, err := url.Parse(resendBaseURL)
	if err != nil {
		return nil, fmt.Errorf("email: parsing the resend address: %w", err)
	}
	httpClient := pqtls.Client(cmp.Or(cfg.Timeout, defaultTimeout))
	client := resend.NewCustomClient(httpClient, strings.TrimSpace(cfg.APIKey))
	client.BaseURL = baseURL
	return &ResendSender{client: client}, nil
}

// Send hands the message and its attachments to Resend with its retry key and returns Resend's ID for the email.
func (s *ResendSender) Send(ctx context.Context, msg Message) (string, error) {
	if err := msg.validate(); err != nil {
		return "", err
	}
	request := &resend.SendEmailRequest{
		From:    msg.From,
		To:      []string{msg.To},
		Subject: msg.Subject,
		Html:    msg.HTML,
		Text:    msg.Text,
		ReplyTo: msg.ReplyTo,
	}
	for _, file := range msg.Attachments {
		request.Attachments = append(request.Attachments, &resend.Attachment{
			Filename:    file.Filename,
			ContentType: file.ContentType,
			Content:     file.Content,
		})
	}
	options := &resend.SendEmailOptions{IdempotencyKey: msg.IdempotencyKey}
	sent, err := s.client.Emails.SendWithOptions(ctx, request, options)
	if err != nil {
		return "", s.failure(ctx, err)
	}
	return sent.Id, nil
}

// failure turns a Resend or network error into one of the package errors, with the API key removed from the text.
func (s *ResendSender) failure(ctx context.Context, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return fmt.Errorf("email: send: %w", ctxErr)
	}
	var limited *resend.RateLimitError
	if errors.As(err, &limited) {
		return fmt.Errorf("%w: resend %d: %s", ErrRateLimited, http.StatusTooManyRequests, s.scrub(limited.Message))
	}
	var refused *resend.ResendError
	if !errors.As(err, &refused) {
		return fmt.Errorf("%w: %s", ErrUnavailable, s.scrub(err.Error()))
	}
	detail := fmt.Sprintf("resend %d %s: %s", refused.StatusCode, refused.Name, s.scrub(refused.Message))
	if refused.StatusCode == http.StatusConflict && refused.Name == resendKeyReused {
		return fmt.Errorf("%w: %w: %s", ErrRefused, ErrIdempotencyKeyReused, detail)
	}
	return fmt.Errorf("%w: %s", sentinelFor(refused.StatusCode), detail)
}

// scrub removes the API key from a piece of text.
func (s *ResendSender) scrub(text string) string {
	return strings.ReplaceAll(text, s.client.ApiKey, logger.RedactedValue)
}

// sentinelFor picks the package error that matches a Resend reply code.
func sentinelFor(status int) error {
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return ErrUnauthorized
	case status == http.StatusConflict || status >= http.StatusInternalServerError:
		return ErrUnavailable
	default:
		return ErrRefused
	}
}
