// Package notify tells staff about things that need them: a Notice has a severity, and a Dispatcher sends it to the
// channels set for that severity in the background, so a slow or broken channel never holds up or fails the caller.
// Slack is the first channel; another one (PagerDuty, email, a webhook) is one more implementation of Channel.
package notify

import (
	"context"
	"errors"
	"fmt"
	"time"

	"go.uber.org/zap"
)

// Severity says how urgent a notice is and so which channel it goes to.
type Severity string

// Critical needs someone now, Warning needs a look soon, and Info is a business event worth knowing about.
const (
	Critical Severity = "critical"
	Warning  Severity = "warning"
	Info     Severity = "info"
)

// Severities lists every severity, most urgent first.
var Severities = []Severity{Critical, Warning, Info}

var ErrPermanent = errors.New("notify: refused for good")

// Field is one labelled value shown with a notice, such as an account id or an amount.
type Field struct {
	Label string
	Value string
}

// Notice is one thing staff should hear about: severity, what happened, details, source, dedupe key and window, link and time.
type Notice struct {
	Severity  Severity
	Title     string
	Summary   string
	Fields    []Field
	Source    string
	DedupeKey string
	Window    time.Duration
	Link      string
	At        time.Time
}

// F builds one Field from a label and any value.
func F(label string, value any) Field {
	return Field{Label: label, Value: fmt.Sprint(value)}
}

// Notifier takes notices; it never blocks for long and never reports a failure to the caller.
type Notifier interface {
	Notify(ctx context.Context, n Notice)
}

// Channel delivers one notice to one place, such as one Slack channel; it returns ErrPermanent (wrapped) when a retry cannot help.
type Channel interface {
	Name() string
	Send(ctx context.Context, n Notice) error
}

// RetryAfterError is a refusal that names how long to wait before trying again, such as Slack's 429 Retry-After.
type RetryAfterError struct {
	Wait time.Duration
	Err  error
}

// Error describes the refusal and the wait.
func (e *RetryAfterError) Error() string {
	return fmt.Sprintf("%v (retry after %s)", e.Err, e.Wait)
}

// Unwrap returns the refusal itself.
func (e *RetryAfterError) Unwrap() error {
	return e.Err
}

// Nop drops every notice; it is for tests and callers that have nothing to tell.
type Nop struct{}

// Notify does nothing.
func (Nop) Notify(context.Context, Notice) {}

// Log writes each notice as one log line instead of posting it, for when no channel is configured.
type Log struct {
	log *zap.Logger
}

// NewLog returns a Notifier that only logs, used when notifications are not configured.
func NewLog(log *zap.Logger) *Log {
	if log == nil {
		log = zap.NewNop()
	}
	return &Log{log: log}
}

// Notify logs that the notice was not posted because no channel is configured.
func (l *Log) Notify(_ context.Context, n Notice) {
	l.log.Info("notice not posted: notifications are not configured",
		zap.String("severity", string(n.Severity)), zap.String("title", n.Title), zap.String("dedupe_key", n.DedupeKey))
}

// Close does nothing; it lets Log stand in where a Dispatcher would be closed.
func (l *Log) Close(context.Context) error {
	return nil
}
