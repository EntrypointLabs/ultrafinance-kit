package middleware

import (
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/EntrypointLabs/ultrafinance-kit/logger"
)

// These are the request ID header name and the longest ID accepted from a client.
const (
	// RequestIDHeader is the header that carries the request ID.
	RequestIDHeader    = "X-Request-ID"
	maxRequestIDLength = 64
)

// RequestID gives every request an ID, reusing the client's if it is safe, and adds it to the response and logs.
func RequestID() gin.HandlerFunc {
	return func(c *gin.Context) {
		id := c.GetHeader(RequestIDHeader)
		if !ValidRequestID(id) {
			id = uuid.NewString()
		}
		c.Header(RequestIDHeader, id)
		c.Request = c.Request.WithContext(logger.WithRequestID(c.Request.Context(), id))
		c.Next()
	}
}

// ValidRequestID reports whether an ID is non-empty, at most 64 characters, and only letters, digits, dots, dashes or underscores.
func ValidRequestID(id string) bool {
	return safeID(id, maxRequestIDLength)
}

// safeID reports whether an id is non-empty, at most max characters, and only letters, digits, dots, dashes or underscores.
func safeID(id string, max int) bool {
	if id == "" || len(id) > max {
		return false
	}
	for _, r := range id {
		safe := r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.' || r == '_' || r == '-'
		if !safe {
			return false
		}
	}
	return true
}
