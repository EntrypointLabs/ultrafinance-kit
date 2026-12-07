package logger

import (
	"context"

	"go.uber.org/zap"
)

// RequestIDKey is the log field name used for the request id.
const RequestIDKey = "request_id"

// loggerKey is the private key for storing a logger on a context.
type loggerKey struct{}

// requestIDKey is the private key for storing a request id on a context.
type requestIDKey struct{}

// WithContext stores a logger on the context.
func WithContext(ctx context.Context, l *zap.Logger) context.Context {
	return context.WithValue(ctx, loggerKey{}, l)
}

// FromContext returns the stored logger, or the global one if none is set.
func FromContext(ctx context.Context) *zap.Logger {
	if l, ok := ctx.Value(loggerKey{}).(*zap.Logger); ok {
		return l
	}
	return zap.L()
}

// WithRequestID stores a request id on the context.
func WithRequestID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, requestIDKey{}, id)
}

// RequestIDFromContext returns the stored request id, or empty if none is set.
func RequestIDFromContext(ctx context.Context) string {
	id, _ := ctx.Value(requestIDKey{}).(string)
	return id
}

// RequestIDField returns a log field holding the request id.
func RequestIDField(id string) zap.Field {
	return zap.String(RequestIDKey, id)
}
