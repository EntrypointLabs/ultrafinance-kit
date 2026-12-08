// Package middleware holds the gin middleware every service shares, including saving where each request came from on
// its context once, so the audit trail can read it without handlers passing it along: the client address as Gin
// resolves it (proxy headers trusted only from TRUSTED_PROXIES), the User-Agent cut to a safe length, and the device
// id the client sends in X-UF-Device-Id, kept only when it is a short plain token.
package middleware

import (
	"strings"
	"unicode/utf8"

	"github.com/gin-gonic/gin"

	"github.com/EntrypointLabs/ultrafinance-kit/audit"
)

// These are the device id header, the longest device id kept and the longest user agent kept.
const (
	DeviceIDHeader     = "X-UF-Device-Id"
	maxDeviceIDLength  = 128
	maxUserAgentLength = 512
)

// ClientInfo saves the request's address, user agent and device id on its context for the audit trail.
func ClientInfo() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Request = c.Request.WithContext(audit.WithClient(c.Request.Context(), ClientOf(c)))
		c.Next()
	}
}

// ClientOf reads where a request came from, dropping a device id that is not a short plain token.
func ClientOf(c *gin.Context) audit.Client {
	device := c.GetHeader(DeviceIDHeader)
	if !safeID(device, maxDeviceIDLength) {
		device = ""
	}
	return audit.Client{IP: c.ClientIP(), UserAgent: cut(c.Request.UserAgent(), maxUserAgentLength), DeviceID: device}
}

// cut keeps at most n bytes of s, never splitting a character and replacing invalid bytes.
func cut(s string, n int) string {
	s = strings.ToValidUTF8(s, "�")
	if len(s) <= n {
		return s
	}
	s = s[:n]
	for !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}
