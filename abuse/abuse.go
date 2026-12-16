// Package abuse is the Shield: lockout of callers that keep failing to sign in, strict limits for sensitive routes,
// and the logs and throttled security events every refusal leaves behind. Zero limits switch a protection off.
package abuse

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/uptrace/bun"
	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-kit/apikey"
	"github.com/EntrypointLabs/ultrafinance-kit/audit"
	"github.com/EntrypointLabs/ultrafinance-kit/auth"
	"github.com/EntrypointLabs/ultrafinance-kit/middleware"
)

// These are the defaults used when a setting is left at zero by production configuration.
const (
	DefaultWindow      = 15 * time.Minute
	DefaultIPFailures  = 50
	DefaultKeyFailures = 10
	DefaultStrictRPS   = 0.2
	DefaultStrictBurst = 10
	defaultMemoryKeys  = 100_000
	subjectAddress     = "ip:"
	subjectAPIKey      = "api_key:"
	targetAddress      = "address"
	targetAPIKey       = "api_key"
	targetRoute        = "route"
	targetRateLimit    = "rate_limit"
	targetConsoleUser  = "console_user"
)

// Settings are the limits read from the environment, the same names in every service; a zero limit switches its protection off.
type Settings struct {
	Window      time.Duration `env:"AUTH_LOCKOUT_WINDOW" envDefault:"15m"`
	IPFailures  int           `env:"AUTH_LOCKOUT_IP_FAILURES" envDefault:"50"`
	KeyFailures int           `env:"AUTH_LOCKOUT_KEY_FAILURES" envDefault:"10"`
	StrictRPS   float64       `env:"SENSITIVE_RATE_LIMIT_RPS" envDefault:"0.2"`
	StrictBurst int           `env:"SENSITIVE_RATE_LIMIT_BURST" envDefault:"10"`
}

// Validate refuses negative limits and a window shorter than a second.
func (s *Settings) Validate() error {
	if s.IPFailures < 0 || s.KeyFailures < 0 || s.StrictRPS < 0 || s.StrictBurst < 0 {
		return errors.New("abuse: AUTH_LOCKOUT_* and SENSITIVE_RATE_LIMIT_* must not be negative")
	}
	if s.Window < time.Second {
		return errors.New("abuse: AUTH_LOCKOUT_WINDOW must be at least 1s")
	}
	return nil
}

// Config holds the shared stores, the database for security events and the limits.
type Config struct {
	Settings
	DB       *bun.DB
	Log      *zap.Logger
	Failures middleware.FailureStore
	Rates    middleware.RateLimitStore
}

// Shield builds the lockout and strict limits of one service.
type Shield struct {
	cfg      Config
	security audit.Security
}

// New returns a shield; with no failure store, failures are counted in this process only, which is for tests and local development.
func New(cfg Config) *Shield {
	if cfg.Failures == nil {
		cfg.Failures = middleware.NewMemoryFailureStore(defaultMemoryKeys)
	}
	if cfg.Window <= 0 {
		cfg.Window = DefaultWindow
	}
	if cfg.Log == nil {
		cfg.Log = zap.NewNop()
	}
	return &Shield{cfg: cfg, security: audit.Security{DB: cfg.DB, First: middleware.FirstIn(cfg.Failures), Window: cfg.Window}}
}

// Lockout refuses callers with too many recent failed sign-ins and counts every 401 against them.
func (s *Shield) Lockout() gin.HandlerFunc {
	if s.cfg.IPFailures <= 0 && s.cfg.KeyFailures <= 0 {
		return func(c *gin.Context) { c.Next() }
	}
	return middleware.Lockout(middleware.LockoutConfig{
		Store:     s.cfg.Failures,
		Window:    s.cfg.Window,
		Subjects:  s.subjects,
		OnFailure: s.authFailed,
		OnLock:    s.lockedOut,
		OnError:   s.storeFailed,
	})
}

// subjects names what a request's failures count against: its address, and the API key id its token names once Verify confirms a wrong secret.
func (s *Shield) subjects(c *gin.Context) []middleware.Subject {
	var out []middleware.Subject
	if s.cfg.IPFailures > 0 {
		out = append(out, middleware.Subject{Key: subjectAddress + c.ClientIP(), Max: s.cfg.IPFailures})
	}
	if token, ok := auth.ExtractBearer(c.Request); ok && s.cfg.KeyFailures > 0 {
		if keyID, ok := apikey.KeyIDOf(token); ok {
			out = append(out, middleware.Subject{Key: subjectAPIKey + keyID, Max: s.cfg.KeyFailures, NeedsConfirm: true})
		}
	}
	return out
}

// Strict returns a limit by address and a limit by signed-in caller for a sensitive route, each under its own name.
func (s *Shield) Strict(name string, caller func(*gin.Context) string) []gin.HandlerFunc {
	if s.cfg.StrictRPS <= 0 || s.cfg.StrictBurst < 1 {
		return nil
	}
	byAddress := s.limit(name+":ip", s.cfg.StrictRPS, s.cfg.StrictBurst, nil)
	byCaller := s.limit(name+":caller", s.cfg.StrictRPS, s.cfg.StrictBurst, caller)
	return []gin.HandlerFunc{byAddress, byCaller}
}

// Limit returns a rate limit of rps with bursts of burst under name, keyed by key or the client address when nil.
func (s *Shield) Limit(name string, rps float64, burst int, key func(*gin.Context) string) gin.HandlerFunc {
	return s.limit(name, rps, burst, key)
}

// limit builds one named rate limit that shares the rate store and reports refusals.
func (s *Shield) limit(name string, rps float64, burst int, key func(*gin.Context) string) gin.HandlerFunc {
	opts := []middleware.RateLimitOption{middleware.WithRateLimitName(name), middleware.WithRateLimitOnReject(s.rateLimited)}
	if key != nil {
		opts = append(opts, middleware.WithRateLimitKey(key))
	}
	if s.cfg.Rates != nil {
		opts = append(opts, middleware.WithRateLimitStore(s.cfg.Rates, s.storeFailed))
	}
	return middleware.RateLimit(rps, burst, opts...)
}

// MFAFailed records a wrong second factor code for a console user as a security event, once per user and address per window.
func (s *Shield) MFAFailed(ctx context.Context, userID string) {
	s.record(ctx, userID+"|"+audit.ClientFrom(ctx).IP, audit.ActionMFAFailed, "", targetConsoleUser, userID)
}

// Denied records that a caller was refused for a named reason, such as ip_not_allowed, once per reason, target and address per window.
func (s *Shield) Denied(ctx context.Context, reason, targetType, targetID string) {
	s.record(ctx, reason+"|"+targetType+"|"+targetID+"|"+audit.ClientFrom(ctx).IP, audit.ActionDenied, reason, targetType, targetID)
}

// authFailed records a refused sign-in on a route as a security event, once per route and address per window.
func (s *Shield) authFailed(c *gin.Context) {
	route := c.Request.Method + " " + c.FullPath()
	s.record(c.Request.Context(), route+"|"+c.ClientIP(), audit.ActionAuthFailed, "", targetRoute, route)
}

// lockedOut logs and records that a subject reached its limit of failed sign-ins.
func (s *Shield) lockedOut(c *gin.Context, subject middleware.Subject) {
	targetType, targetID := targetAddress, ""
	if keyID, ok := strings.CutPrefix(subject.Key, subjectAPIKey); ok {
		targetType, targetID = targetAPIKey, keyID
	}
	s.cfg.Log.Warn("caller locked out after failed sign-ins", zap.String("subject_type", targetType), zap.String("key_id", targetID),
		zap.String("client_ip", c.ClientIP()), zap.String("route", c.FullPath()))
	s.record(c.Request.Context(), subject.Key, audit.ActionLockedOut, "", targetType, targetID)
}

// rateLimited logs and records that a caller was refused by a rate limit; the limit reports at most once a minute per caller.
func (s *Shield) rateLimited(c *gin.Context, key string) {
	name, _, _ := strings.Cut(key, ":")
	s.cfg.Log.Warn("rate limit refused a caller", zap.String("limit", name), zap.String("client_ip", c.ClientIP()), zap.String("route", c.FullPath()))
	s.record(c.Request.Context(), key, audit.ActionRateLimited, "", targetRateLimit, name)
}

// record writes a throttled security event and only logs a failure, because the request's answer is already decided.
func (s *Shield) record(ctx context.Context, key, action, reason, targetType, targetID string) {
	if err := s.security.Record(context.WithoutCancel(ctx), key, action, reason, targetType, targetID); err != nil {
		s.cfg.Log.Warn("security event not recorded", zap.String("action", action), zap.Error(err))
	}
}

// storeFailed logs that a shared store could not be reached, so guarded requests are refused until it returns.
func (s *Shield) storeFailed(err error) {
	s.cfg.Log.Error("shared abuse store unavailable; refusing guarded requests until it returns", zap.Error(err))
}
