package middleware

import (
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

// CORSConfig lists which websites may call the API from a browser and what they may send; Resolve, when set,
// allows further websites, such as those businesses list for their own keys.
type CORSConfig struct {
	AllowedOrigins   []string
	Resolve          func(c *gin.Context, origin string) bool
	AllowedMethods   []string
	AllowedHeaders   []string
	ExposedHeaders   []string
	AllowCredentials bool
	MaxAge           time.Duration
}

// These are the methods and headers allowed from other websites when the config does not list its own.
var (
	// DefaultCORSMethods are the request methods allowed when none are configured.
	DefaultCORSMethods = []string{
		http.MethodGet,
		http.MethodPost,
		http.MethodPut,
		http.MethodPatch,
		http.MethodDelete,
	}
	// DefaultCORSHeaders are the request headers allowed when none are configured.
	DefaultCORSHeaders = []string{
		"Authorization",
		"Content-Type",
		IdempotencyKeyHeader,
		RequestIDHeader,
	}
)

// CORS adds the headers that let approved websites call the API from a browser and blocks pre-checks from others.
func CORS(cfg CORSConfig) gin.HandlerFunc {
	origins := slices.Clone(cfg.AllowedOrigins)
	if cfg.AllowCredentials {
		origins = slices.DeleteFunc(origins, func(o string) bool { return o == "*" })
	}
	wildcard := slices.Contains(origins, "*")
	methods := strings.Join(orDefault(cfg.AllowedMethods, DefaultCORSMethods), ", ")
	headers := strings.Join(orDefault(cfg.AllowedHeaders, DefaultCORSHeaders), ", ")
	exposed := strings.Join(cfg.ExposedHeaders, ", ")
	maxAge := strconv.Itoa(int(cfg.MaxAge.Seconds()))

	return func(c *gin.Context) {
		h := c.Writer.Header()
		h.Add("Vary", "Origin")
		origin := c.GetHeader("Origin")
		preflight := c.Request.Method == http.MethodOptions && c.GetHeader("Access-Control-Request-Method") != ""
		if origin == "" {
			c.Next()
			return
		}
		if !IsOriginAllowed(origin, origins) && (cfg.Resolve == nil || !cfg.Resolve(c, origin)) {
			if preflight {
				c.AbortWithStatus(http.StatusForbidden)
				return
			}
			c.Next()
			return
		}
		allowOrigin := origin
		if wildcard {
			allowOrigin = "*"
		}
		h.Set("Access-Control-Allow-Origin", allowOrigin)
		if cfg.AllowCredentials {
			h.Set("Access-Control-Allow-Credentials", "true")
		}
		if !preflight {
			if exposed != "" {
				h.Set("Access-Control-Expose-Headers", exposed)
			}
			c.Next()
			return
		}
		h.Add("Vary", "Access-Control-Request-Method")
		h.Add("Vary", "Access-Control-Request-Headers")
		h.Set("Access-Control-Allow-Methods", methods)
		h.Set("Access-Control-Allow-Headers", headers)
		if cfg.MaxAge > 0 {
			h.Set("Access-Control-Max-Age", maxAge)
		}
		c.AbortWithStatus(http.StatusNoContent)
	}
}

// IsOriginAllowed reports whether a website address matches any allowed pattern, ignoring letter case.
func IsOriginAllowed(origin string, allowed []string) bool {
	origin = strings.ToLower(origin)
	return slices.ContainsFunc(allowed, func(pattern string) bool {
		return matchOrigin(origin, strings.ToLower(pattern))
	})
}

// matchOrigin checks one address against one pattern, where "*." allows exactly one subdomain.
func matchOrigin(origin, pattern string) bool {
	if pattern == "*" || pattern == origin {
		return true
	}
	scheme, host, ok := strings.Cut(pattern, "://*.")
	if !ok {
		return false
	}
	prefix := scheme + "://"
	suffix := "." + host
	if !strings.HasPrefix(origin, prefix) || !strings.HasSuffix(origin, suffix) {
		return false
	}
	label := strings.TrimSuffix(strings.TrimPrefix(origin, prefix), suffix)
	return label != "" && !strings.ContainsAny(label, ".:/@")
}

// orDefault returns values, or fallback when values is empty.
func orDefault(values, fallback []string) []string {
	if len(values) == 0 {
		return fallback
	}
	return values
}
