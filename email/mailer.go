// Gives services the one call they need: a Mailer is built once from a Sender and the brand Config, and
// Send renders the named Spec with the caller's data and any files and hands it to the Sender under the caller's retry key,
// from the everyday or the security address as the Spec says.

package email

import (
	"context"
	"errors"
)

// Mailer renders named emails with the brand settings and sends them through a Sender.
type Mailer struct {
	sender Sender
	cfg    Config
}

// NewMailer checks the brand settings, filling empty ones with the defaults, and ties them to a Sender.
func NewMailer(sender Sender, cfg Config) (*Mailer, error) {
	if sender == nil {
		return nil, errors.New("email: sender is required")
	}
	cfg = cfg.withDefaults()
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	return &Mailer{sender: sender, cfg: cfg}, nil
}

// Send renders the named email with data and sends it to one person with any attachments; the same key never sends the same email twice.
func (m *Mailer) Send(
	ctx context.Context,
	to, idempotencyKey, name string,
	data map[string]any,
	attachments ...Attachment,
) (string, error) {
	rendered, err := render(m.cfg, name, data)
	if err != nil {
		return "", err
	}
	return m.sender.Send(ctx, Message{
		From:           rendered.From,
		To:             to,
		ReplyTo:        m.cfg.ReplyTo,
		Subject:        rendered.Subject,
		HTML:           rendered.HTML,
		Text:           rendered.Text,
		IdempotencyKey: idempotencyKey,
		Attachments:    attachments,
	})
}
