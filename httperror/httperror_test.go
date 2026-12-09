package httperror

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/EntrypointLabs/ultrafinance-kit/logger"
)

var (
	errNotFound    = errors.New("order not found")
	errUnconfirmed = errors.New("order outcome unconfirmed")
)

// serve runs the error handler in a test route and returns the reply, decoded body and log line.
func serve(t *testing.T, m *Mapper, err error) (*httptest.ResponseRecorder, Response, observer.LoggedEntry) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	core, logs := observer.New(zapcore.DebugLevel)
	l := zap.New(core)
	e := gin.New()
	e.GET("/orders/:id", func(c *gin.Context) {
		c.Request = c.Request.WithContext(logger.WithRequestID(c.Request.Context(), "req-1"))
		m.Handle(c, err, l)
	}, func(c *gin.Context) {
		c.String(http.StatusOK, "unreachable")
	})
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/orders/7", nil))
	var resp Response
	if decodeErr := json.Unmarshal(rec.Body.Bytes(), &resp); decodeErr != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), decodeErr)
	}
	if logs.Len() != 1 {
		t.Fatalf("expected one log entry, got %d", logs.Len())
	}
	return rec, resp, logs.All()[0]
}

// TestHandle checks errors become the right reply, hide server details from clients and are logged in full.
func TestHandle(t *testing.T) {
	t.Run("known error", func(t *testing.T) {
		rec, resp, entry := serve(t, nil, fmt.Errorf("lookup: %w", NotFound("order missing")))
		if rec.Code != http.StatusNotFound || resp.Error.Code != CodeNotFound || resp.Error.Message != "order missing" {
			t.Fatalf("got %d %+v", rec.Code, resp)
		}
		if resp.RequestID != "req-1" {
			t.Fatalf("request id %q", resp.RequestID)
		}
		fields := entry.ContextMap()
		if entry.Level != zapcore.DebugLevel || fields["route"] != "/orders/:id" || fields["request_id"] != "req-1" {
			t.Fatalf("log entry %v %v", entry.Level, fields)
		}
		if fields["method"] != http.MethodGet || fields["status"] != int64(http.StatusNotFound) {
			t.Fatalf("log fields %v", fields)
		}
	})

	t.Run("server errors are redacted", func(t *testing.T) {
		secret := errors.New("GET https://venue.example/api?key=sk_live_123: connection refused")
		cases := []struct {
			name   string
			err    error
			status int
		}{
			{name: "unknown", err: secret, status: http.StatusInternalServerError},
			{name: "internal", err: Internal("db password=hunter2").Wrap(secret), status: http.StatusInternalServerError},
			{name: "badgateway", err: New(http.StatusBadGateway, "upstream", "upstream "+secret.Error()), status: http.StatusBadGateway},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				rec, resp, entry := serve(t, nil, tc.err)
				if rec.Code != tc.status {
					t.Fatalf("status %d", rec.Code)
				}
				if strings.Contains(rec.Body.String(), "sk_live_123") || strings.Contains(rec.Body.String(), "hunter2") {
					t.Fatalf("leaked: %s", rec.Body.String())
				}
				if resp.Error.Message != http.StatusText(tc.status) {
					t.Fatalf("message %q", resp.Error.Message)
				}
				logged, _ := entry.ContextMap()["error"].(string)
				if entry.Level != zapcore.ErrorLevel || !strings.Contains(logged, "sk_live_123") {
					t.Fatalf("full error not logged: %v %q", entry.Level, logged)
				}
			})
		}
	})

	t.Run("public server errors keep their message", func(t *testing.T) {
		rec, resp, entry := serve(t, nil, Unavailable("not_configured", "not set up yet").Wrap(errors.New("no till row")))
		if rec.Code != http.StatusServiceUnavailable || resp.Error.Code != "not_configured" || resp.Error.Message != "not set up yet" {
			t.Fatalf("got %d %+v", rec.Code, resp)
		}
		if strings.Contains(rec.Body.String(), "no till row") || entry.Level != zapcore.ErrorLevel {
			t.Fatalf("cause leaked or not logged as an error: %s %v", rec.Body.String(), entry.Level)
		}
	})

	t.Run("registered errors", func(t *testing.T) {
		m := NewMapper()
		m.Register(errNotFound, http.StatusNotFound, CodeNotFound)
		m.Register(errUnconfirmed, http.StatusAccepted, "outcome_unknown")

		rec, resp, _ := serve(t, m, fmt.Errorf("venue x: %w", errNotFound))
		if rec.Code != http.StatusNotFound || resp.Error.Message != errNotFound.Error() {
			t.Fatalf("got %d %+v", rec.Code, resp)
		}
		rec, resp, _ = serve(t, m, fmt.Errorf("submit: %w", errUnconfirmed))
		if rec.Code != http.StatusAccepted || resp.Error.Code != "outcome_unknown" {
			t.Fatalf("got %d %+v", rec.Code, resp)
		}
		rec, _, _ = serve(t, m, errors.New("other"))
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("got %d", rec.Code)
		}
	})
}

// TestTooManyRequestsCarriesRetryAfter checks a 429 gets a default Retry-After and keeps one the refusing code set.
func TestTooManyRequestsCarriesRetryAfter(t *testing.T) {
	rec, _, _ := serve(t, nil, New(http.StatusTooManyRequests, "too_many_attempts", "slow down"))
	if got := rec.Header().Get("Retry-After"); got != "60" {
		t.Fatalf("Retry-After = %q, want 60", got)
	}
	gin.SetMode(gin.TestMode)
	e := gin.New()
	e.GET("/", func(c *gin.Context) {
		c.Header("Retry-After", "7")
		Write(c, New(http.StatusTooManyRequests, "rate_limited", "slow down"))
	})
	set := httptest.NewRecorder()
	e.ServeHTTP(set, httptest.NewRequest(http.MethodGet, "/", nil))
	if got := set.Header().Get("Retry-After"); got != "7" {
		t.Fatalf("Retry-After = %q, want 7", got)
	}
}

// TestTransientRefusalIsMarked checks a transient refusal names itself in its header, keeps the mark through Wrap and Map, and leaves the original unmarked.
func TestTransientRefusalIsMarked(t *testing.T) {
	plain := New(http.StatusUnprocessableEntity, "daily_turnover_exceeded", "over the daily limit")
	marked := plain.AsTransient().Wrap(errNotFound)
	if plain.Transient || !marked.Transient || !NewMapper().Map(fmt.Errorf("wrapped: %w", marked)).Transient {
		t.Fatalf("plain %v marked %v", plain.Transient, marked.Transient)
	}
	rec, body, _ := serve(t, nil, marked)
	if !IsTransient(rec.Header()) || body.Error.Code != "daily_turnover_exceeded" {
		t.Fatalf("header %q code %q", rec.Header().Get(TransientHeader), body.Error.Code)
	}
	if rec, _, _ := serve(t, nil, plain); IsTransient(rec.Header()) {
		t.Fatal("a plain refusal is marked transient")
	}
}
