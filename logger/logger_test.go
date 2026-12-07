package logger

import (
	"testing"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// observed returns a redacting logger whose lines can be read back in tests.
func observed() (*zap.Logger, *observer.ObservedLogs) {
	core, logs := observer.New(zapcore.DebugLevel)
	return zap.New(NewRedactingCore(core)), logs
}

// TestRedaction checks secret fields are hidden in log lines and other fields are left alone.
func TestRedaction(t *testing.T) {
	t.Run("field names", func(t *testing.T) {
		cases := []struct {
			key    string
			redact bool
		}{
			{key: "authorization", redact: true},
			{key: "api_token", redact: true},
			{key: "client-secret", redact: true},
			{key: "password", redact: true},
			{key: "private_key", redact: true},
			{key: "Private-Key", redact: true},
			{key: "signature", redact: true},
			{key: "seed", redact: true},
			{key: "order_id", redact: false},
		}
		for _, tc := range cases {
			t.Run(tc.key, func(t *testing.T) {
				l, logs := observed()
				l.Info("event", zap.String(tc.key, "value"))
				got := logs.All()[0].ContextMap()[tc.key]
				if tc.redact && got != RedactedValue {
					t.Fatalf("%s not redacted: %v", tc.key, got)
				}
				if !tc.redact && got != "value" {
					t.Fatalf("%s wrongly redacted: %v", tc.key, got)
				}
			})
		}
	})

	t.Run("fields added with With", func(t *testing.T) {
		l, logs := observed()
		l.With(zap.String("token", "abc"), zap.String("venue", "x")).Info("event")
		ctx := logs.All()[0].ContextMap()
		if ctx["token"] != RedactedValue || ctx["venue"] != "x" {
			t.Fatalf("context %v", ctx)
		}
	})
}
