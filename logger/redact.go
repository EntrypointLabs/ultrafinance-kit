package logger

import (
	"slices"
	"strings"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

// RedactedValue replaces the value of any secret log field.
const RedactedValue = "[redacted]"

// sensitiveKeys lists words that mark a log field as secret.
var sensitiveKeys = []string{
	"authorization",
	"token",
	"secret",
	"password",
	"private_key",
	"signature",
	"seed",
}

// redactingCore wraps a log writer and hides secret fields.
type redactingCore struct {
	zapcore.Core
}

// NewRedactingCore wraps a log writer so secret fields are hidden.
func NewRedactingCore(core zapcore.Core) zapcore.Core {
	return &redactingCore{Core: core}
}

// With adds fields to every later log line, hiding any secrets first.
func (c *redactingCore) With(fields []zapcore.Field) zapcore.Core {
	return &redactingCore{Core: c.Core.With(Redact(fields))}
}

// Check signs this writer up for a log line when its level is enabled.
func (c *redactingCore) Check(entry zapcore.Entry, checked *zapcore.CheckedEntry) *zapcore.CheckedEntry {
	if c.Enabled(entry.Level) {
		return checked.AddCore(entry, c)
	}
	return checked
}

// Write hides secret fields and then writes the log line.
func (c *redactingCore) Write(entry zapcore.Entry, fields []zapcore.Field) error {
	return c.Core.Write(entry, Redact(fields))
}

// Redact returns the fields with secret values replaced, copying only when something changes.
func Redact(fields []zapcore.Field) []zapcore.Field {
	if !slices.ContainsFunc(fields, isSensitiveField) {
		return fields
	}
	redacted := make([]zapcore.Field, len(fields))
	for i, f := range fields {
		redacted[i] = f
		if isSensitiveField(f) {
			redacted[i] = zap.String(f.Key, RedactedValue)
		}
	}
	return redacted
}

// isSensitiveField reports whether a log field holds a secret.
func isSensitiveField(f zapcore.Field) bool {
	return IsSensitiveKey(f.Key)
}

// IsSensitiveKey reports whether a field name contains a secret-sounding word.
func IsSensitiveKey(key string) bool {
	normalized := strings.ReplaceAll(strings.ToLower(key), "-", "_")
	return slices.ContainsFunc(sensitiveKeys, func(sensitive string) bool {
		return strings.Contains(normalized, sensitive)
	})
}
