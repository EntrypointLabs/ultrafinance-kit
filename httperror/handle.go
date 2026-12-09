package httperror

import (
	"errors"
	"net/http"
	"sync"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	"github.com/EntrypointLabs/ultrafinance-kit/logger"
)

// Body is the error code and message sent to the client.
type Body struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Response is the JSON error reply, with the request id when known.
type Response struct {
	Error     Body   `json:"error"`
	RequestID string `json:"requestId,omitempty"`
}

// rule links a known error to the status and code it should become.
type rule struct {
	target error
	status int
	code   string
}

// Mapper turns internal errors into API errors using registered rules.
type Mapper struct {
	mu    sync.RWMutex
	rules []rule
}

// NewMapper returns an empty Mapper.
func NewMapper() *Mapper {
	return &Mapper{}
}

// Register makes the given error map to the given status and code.
func (m *Mapper) Register(target error, status int, code string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.rules = append(m.rules, rule{target: target, status: status, code: code})
}

// Map turns an error into an API error, falling back to a generic 500.
func (m *Mapper) Map(err error) *Error {
	if he, ok := errors.AsType[*Error](err); ok {
		return he
	}
	if m != nil {
		m.mu.RLock()
		defer m.mu.RUnlock()
		for _, r := range m.rules {
			if errors.Is(err, r.target) {
				return &Error{Status: r.status, Code: r.code, Message: r.target.Error(), Err: err}
			}
		}
	}
	return Internal(genericMessage(http.StatusInternalServerError)).Wrap(err)
}

// Handle logs the error and sends the matching error reply.
func (m *Mapper) Handle(c *gin.Context, err error, l *zap.Logger) {
	he := m.Map(err)
	if l == nil {
		l = logger.FromContext(c.Request.Context())
	}
	level := zapcore.DebugLevel
	if he.Status >= http.StatusInternalServerError {
		level = zapcore.ErrorLevel
	}
	l.Log(
		level,
		"request failed",
		zap.Error(err),
		zap.Int("status", he.Status),
		zap.String("code", he.Code),
		zap.String("method", c.Request.Method),
		zap.String("route", c.FullPath()),
		logger.RequestIDField(logger.RequestIDFromContext(c.Request.Context())),
	)
	Write(c, he)
}

// Handle logs the error and sends an error reply without any custom rules.
func Handle(c *gin.Context, err error, l *zap.Logger) {
	(*Mapper)(nil).Handle(c, err, l)
}

// Write sends the error reply, hiding the details of server errors unless the error is marked public, and names a transient refusal in its header.
func Write(c *gin.Context, he *Error) {
	msg := he.Message
	if he.Transient {
		c.Header(TransientHeader, "true")
	}
	if he.Status >= http.StatusInternalServerError && !he.Public {
		msg = genericMessage(he.Status)
	}
	if he.Status == http.StatusTooManyRequests && c.Writer.Header().Get(retryAfter) == "" {
		c.Header(retryAfter, defaultRetryAfter)
	}
	c.AbortWithStatusJSON(he.Status, Response{
		Error:     Body{Code: he.Code, Message: msg},
		RequestID: logger.RequestIDFromContext(c.Request.Context()),
	})
}

// These are the header every 429 carries, the wait it names when the code that refused set none, and the header that marks a transient refusal.
const (
	retryAfter        = "Retry-After"
	defaultRetryAfter = "60"
	TransientHeader   = "Idempotent-Transient"
)

// IsTransient reports whether a reply's headers mark it a transient refusal, one a retry key never keeps.
func IsTransient(h http.Header) bool {
	return h.Get(TransientHeader) == "true"
}

// genericMessage returns the standard text for a status code.
func genericMessage(status int) string {
	if text := http.StatusText(status); text != "" {
		return text
	}
	return http.StatusText(http.StatusInternalServerError)
}
