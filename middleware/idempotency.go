package middleware

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-kit/httperror"
	"github.com/EntrypointLabs/ultrafinance-kit/logger"
)

// These are the header names, error codes and size limits used for safe request retries.
const (
	IdempotencyKeyHeader      = "Idempotency-Key"
	IdempotencyReplayedHeader = "Idempotent-Replayed"
	CodeOutcomeUnknown        = "outcome_unknown"
	CodeSecretAlreadyShown    = "secret_already_shown"
	maxIdempotencyKeyLen      = 255
	maxIdempotentBodyBytes    = 1 << 20
)

// IdempotencyOption changes one setting of the Idempotency middleware.
type IdempotencyOption func(*idempotencyConfig)

// idempotencyConfig holds where answers are stored, how keys are grouped and which answers are kept.
type idempotencyConfig struct {
	store    IdempotencyStore
	keyScope func(*gin.Context) string
	cache    func(status int) bool
	unknown  []int
}

// WithIdempotencyStore sets where request keys and stored answers are kept.
func WithIdempotencyStore(store IdempotencyStore) IdempotencyOption {
	return func(cfg *idempotencyConfig) {
		cfg.store = store
	}
}

// WithKeyScope keeps keys separate per caller, for example per user, so different callers cannot clash.
func WithKeyScope(scope func(*gin.Context) string) IdempotencyOption {
	return func(cfg *idempotencyConfig) {
		cfg.keyScope = scope
	}
}

// WithUnknownOutcomeStatuses lists status codes whose answers are always kept because the real outcome may still change.
func WithUnknownOutcomeStatuses(statuses ...int) IdempotencyOption {
	return func(cfg *idempotencyConfig) {
		cfg.unknown = statuses
	}
}

// WithCacheClassifier sets the rule that decides which status codes are stored and replayed.
func WithCacheClassifier(cache func(status int) bool) IdempotencyOption {
	return func(cfg *idempotencyConfig) {
		cfg.cache = cache
	}
}

// DefaultCacheClassifier keeps every answer except 400, 423, 429 and server errors, but always keeps the listed status codes.
func DefaultCacheClassifier(unknownOutcome ...int) func(status int) bool {
	locked := make(map[int]bool, len(unknownOutcome))
	for _, status := range unknownOutcome {
		locked[status] = true
	}
	return func(status int) bool {
		switch {
		case locked[status]:
			return true
		case status == http.StatusBadRequest, status == http.StatusLocked, status == http.StatusTooManyRequests, status >= http.StatusInternalServerError:
			return false
		default:
			return true
		}
	}
}

// Idempotency makes a route safe to retry by running each Idempotency-Key once and replaying its answer for ttl.
func Idempotency(ttl time.Duration, opts ...IdempotencyOption) gin.HandlerFunc {
	cfg := idempotencyConfig{
		keyScope: func(*gin.Context) string { return "" },
		unknown:  []int{http.StatusAccepted},
	}
	for _, opt := range opts {
		opt(&cfg)
	}
	if cfg.store == nil {
		cfg.store = NewMemoryIdempotencyStore(DefaultIdempotencyMaxEntries)
	}
	if cfg.cache == nil {
		cfg.cache = DefaultCacheClassifier(cfg.unknown...)
	}
	return cfg.handle(ttl)
}

// handle checks the key and body, then either runs the request, replays the stored answer or rejects it.
func (cfg idempotencyConfig) handle(ttl time.Duration) gin.HandlerFunc {
	return func(c *gin.Context) {
		key := c.GetHeader(IdempotencyKeyHeader)
		if key == "" || len(key) > maxIdempotencyKeyLen {
			httperror.Write(c, httperror.BadRequest("missing or invalid Idempotency-Key header"))
			return
		}
		body, err := io.ReadAll(io.LimitReader(c.Request.Body, maxIdempotentBodyBytes+1))
		if err != nil {
			httperror.Write(c, httperror.BadRequest("unreadable request body"))
			return
		}
		if len(body) > maxIdempotentBodyBytes {
			httperror.Write(c, httperror.New(http.StatusRequestEntityTooLarge, "payload_too_large", "request body too large"))
			return
		}
		c.Request.Body = io.NopCloser(bytes.NewReader(body))

		route := routeOf(c)
		storeKey := digest(cfg.keyScope(c), c.Request.Method, route, key)
		fingerprint := digest(c.Request.Method, c.Request.URL.RequestURI(), string(body))
		ctx := c.Request.Context()
		claim, outcome, err := cfg.store.Claim(ctx, storeKey, fingerprint, ttl)
		if err != nil {
			logger.FromContext(ctx).Error("idempotency claim failed", zap.Error(err))
			httperror.Write(c, httperror.New(http.StatusServiceUnavailable, "unavailable", "idempotency store unavailable").Wrap(err))
			return
		}
		switch outcome {
		case ClaimInFlight:
			httperror.Write(c, httperror.Conflict("request with this Idempotency-Key is in progress"))
			return
		case ClaimMismatch:
			httperror.Write(c, httperror.Unprocessable("Idempotency-Key reused with a different request"))
			return
		case ClaimReplay:
			c.Header(IdempotencyReplayedHeader, "true")
			c.Data(claim.Status, claim.ContentType, claim.Body)
			c.Abort()
			return
		}
		cfg.run(c, storeKey, fingerprint, claim.Token, ttl)
	}
}

// run calls the handler, then stores its answer, frees the key when the answer is not kept or is a transient refusal, or marks the result unknown if the handler crashed; a no-store answer is never kept, and a successful one leaves a secret_already_shown reply in its place.
func (cfg idempotencyConfig) run(c *gin.Context, storeKey, fingerprint, token string, ttl time.Duration) {
	ctx := context.WithoutCancel(c.Request.Context())
	log := logger.FromContext(ctx)
	rec := &bodyRecorder{ResponseWriter: c.Writer}
	c.Writer = rec
	completed := false
	defer func() {
		c.Writer = rec.ResponseWriter
		if completed {
			return
		}
		unknown := IdempotencyRecord{
			Fingerprint: fingerprint,
			Token:       token,
			Completed:   true,
			Status:      http.StatusInternalServerError,
			ContentType: "application/json",
			Body:        errorBody(CodeOutcomeUnknown, "request outcome unknown; reconcile before retrying"),
		}
		if err := cfg.store.Complete(ctx, storeKey, unknown, ttl); err != nil {
			log.Error("idempotency mark unknown failed", zap.Error(err))
		}
	}()
	c.Next()
	completed = true

	status := rec.Status()
	timedOut := c.Request.Context().Err() != nil && !rec.Written()
	noStore := isNoStore(rec.Header())
	succeeded := status >= http.StatusOK && status < http.StatusMultipleChoices
	if timedOut || !cfg.cache(status) || httperror.IsTransient(rec.Header()) || (noStore && !succeeded) {
		cfg.release(ctx, storeKey, token)
		return
	}
	record := IdempotencyRecord{
		Fingerprint: fingerprint,
		Token:       token,
		Completed:   true,
		Status:      status,
		ContentType: rec.Header().Get("Content-Type"),
		Body:        rec.buf.Bytes(),
	}
	if noStore {
		record.Status, record.ContentType = http.StatusConflict, "application/json"
		record.Body = errorBody(CodeSecretAlreadyShown, "this request already succeeded; the secret it returned is shown only once and is not shown again")
	}
	if err := cfg.store.Complete(ctx, storeKey, record, ttl); err != nil {
		log.Error("idempotency complete failed", zap.Error(err))
		cfg.release(ctx, storeKey, token)
	}
}

// release frees this request's claim on the key so a retry runs again, and logs if that fails.
func (cfg idempotencyConfig) release(ctx context.Context, storeKey, token string) {
	if err := cfg.store.Release(ctx, storeKey, token); err != nil {
		logger.FromContext(ctx).Error("idempotency release failed", zap.Error(err))
	}
}

// routeOf returns the route pattern for the request, or the raw path if no route matched.
func routeOf(c *gin.Context) string {
	if route := c.FullPath(); route != "" {
		return route
	}
	return c.Request.URL.Path
}

// digest turns several pieces of text into one fixed-length fingerprint.
func digest(parts ...string) string {
	h := sha256.New()
	for _, part := range parts {
		h.Write([]byte(part))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// isNoStore reports whether an answer's Cache-Control header forbids keeping it.
func isNoStore(h http.Header) bool {
	for _, value := range h.Values("Cache-Control") {
		for directive := range strings.SplitSeq(value, ",") {
			if strings.EqualFold(strings.TrimSpace(directive), "no-store") {
				return true
			}
		}
	}
	return false
}

// errorBody builds a stored error reply with the given code and message.
func errorBody(code, message string) []byte {
	body, _ := json.Marshal(httperror.Response{Error: httperror.Body{Code: code, Message: message}})
	return body
}

// bodyRecorder copies the response body while it is being sent so it can be stored.
type bodyRecorder struct {
	gin.ResponseWriter
	buf bytes.Buffer
}

// Write keeps a copy of the bytes and sends them to the client.
func (r *bodyRecorder) Write(b []byte) (int, error) {
	r.buf.Write(b)
	return r.ResponseWriter.Write(b)
}

// WriteString keeps a copy of the text and sends it to the client.
func (r *bodyRecorder) WriteString(s string) (int, error) {
	r.buf.WriteString(s)
	return r.ResponseWriter.WriteString(s)
}
