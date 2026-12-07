package middleware

import (
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	"github.com/EntrypointLabs/ultrafinance-kit/logger"
)

// DefaultHealthPaths are the health check paths that are not logged by default.
var DefaultHealthPaths = []string{"/health", "/healthz", "/livez", "/readyz"}

// RequestLogger logs one line per request, skipping the default health check paths.
func RequestLogger(l *zap.Logger) gin.HandlerFunc {
	return RequestLoggerWithHealthPaths(l, DefaultHealthPaths...)
}

// RequestLoggerWithHealthPaths logs one line per request, skips the given paths, and puts a request logger in the context.
func RequestLoggerWithHealthPaths(l *zap.Logger, paths ...string) gin.HandlerFunc {
	skip := make(map[string]bool, len(paths))
	for _, p := range paths {
		skip[p] = true
	}
	return func(c *gin.Context) {
		start := time.Now()
		requestID := logger.RequestIDFromContext(c.Request.Context())
		reqLogger := l.With(logger.RequestIDField(requestID))
		c.Request = c.Request.WithContext(logger.WithContext(c.Request.Context(), reqLogger))
		c.Next()
		if skip[c.Request.URL.Path] {
			return
		}
		status := c.Writer.Status()
		reqLogger.Log(
			levelForStatus(status),
			"request",
			zap.String("method", c.Request.Method),
			zap.String("route", routeOf(c)),
			zap.Int("status", status),
			zap.Duration("latency", time.Since(start)),
			zap.Int("bytes", max(c.Writer.Size(), 0)),
			zap.String("client_ip", c.ClientIP()),
		)
	}
}

// levelForStatus picks error for server errors, warning for client errors, and info otherwise.
func levelForStatus(status int) zapcore.Level {
	switch {
	case status >= http.StatusInternalServerError:
		return zapcore.ErrorLevel
	case status >= http.StatusBadRequest:
		return zapcore.WarnLevel
	default:
		return zapcore.InfoLevel
	}
}
