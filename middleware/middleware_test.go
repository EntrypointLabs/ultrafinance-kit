package middleware

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/EntrypointLabs/ultrafinance-kit/audit"
	"github.com/EntrypointLabs/ultrafinance-kit/httperror"
	"github.com/EntrypointLabs/ultrafinance-kit/logger"
)

// init puts Gin into test mode so tests do not print debug output.
func init() {
	gin.SetMode(gin.TestMode)
}

// do sends a fake request with the given body and headers and returns the recorded response.
func do(e http.Handler, method, target, body string, headers map[string]string) *httptest.ResponseRecorder {
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, target, reader)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	return rec
}

// errorCode reads the error code out of a JSON error response.
func errorCode(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var resp httperror.Response
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
	return resp.Error.Code
}

// observedLogger returns a logger whose output can be inspected by tests.
func observedLogger() (*zap.Logger, *observer.ObservedLogs) {
	core, logs := observer.New(zapcore.DebugLevel)
	return zap.New(core), logs
}

// TestEndToEnd walks a retry-safe write through the usual middleware stack: first call, replay, changed body, and logging.
func TestEndToEnd(t *testing.T) {
	l, logs := observedLogger()
	var calls atomic.Int32
	e := gin.New()
	e.Use(RequestID(), RequestLogger(l), Recovery(l))
	e.POST("/orders", Idempotency(time.Minute, WithIdempotencyStore(NewMemoryIdempotencyStore(DefaultIdempotencyMaxEntries))), func(c *gin.Context) {
		n := calls.Add(1)
		c.JSON(http.StatusCreated, gin.H{"call": n})
	})
	headers := map[string]string{"Content-Type": "application/json", IdempotencyKeyHeader: "order-1"}
	var first *httptest.ResponseRecorder

	t.Run("first write runs handler", func(t *testing.T) {
		first = do(e, http.MethodPost, "/orders", `{"amount":100}`, headers)
		if first.Code != http.StatusCreated || calls.Load() != 1 {
			t.Fatalf("status %d calls %d", first.Code, calls.Load())
		}
		if first.Header().Get(RequestIDHeader) == "" || first.Header().Get(IdempotencyReplayedHeader) != "" {
			t.Fatalf("headers %v", first.Header())
		}
	})
	t.Run("retry replays without running handler", func(t *testing.T) {
		rec := do(e, http.MethodPost, "/orders", `{"amount":100}`, headers)
		if rec.Code != http.StatusCreated || rec.Body.String() != first.Body.String() || calls.Load() != 1 {
			t.Fatalf("status %d body %q calls %d", rec.Code, rec.Body.String(), calls.Load())
		}
		if rec.Header().Get(IdempotencyReplayedHeader) != "true" {
			t.Fatal("replay header missing")
		}
	})
	t.Run("changed body is rejected", func(t *testing.T) {
		rec := do(e, http.MethodPost, "/orders", `{"amount":999}`, headers)
		if rec.Code != http.StatusUnprocessableEntity || calls.Load() != 1 {
			t.Fatalf("status %d calls %d", rec.Code, calls.Load())
		}
	})
	t.Run("every request logged with its request id", func(t *testing.T) {
		if logs.Len() != 3 {
			t.Fatalf("entries %d", logs.Len())
		}
		for _, entry := range logs.All() {
			if id, _ := entry.ContextMap()["request_id"].(string); id == "" {
				t.Fatalf("entry without request id: %v", entry.ContextMap())
			}
		}
	})
}

// TestIsOriginAllowed checks which website addresses match exact and one-subdomain patterns.
func TestIsOriginAllowed(t *testing.T) {
	allowed := []string{"https://app.ultrafinance.io", "https://*.example.com"}
	cases := map[string]bool{
		"https://app.ultrafinance.io":       true,
		"HTTPS://APP.ULTRAFINANCE.IO":       true,
		"https://evil.ultrafinance.io":      false,
		"https://a.example.com":             true,
		"https://a.b.example.com":           false,
		"https://example.com":               false,
		"https://.example.com":              false,
		"http://a.example.com":              false,
		"https://a.example.com.evil.com":    false,
		"https://evilexample.com":           false,
		"https://user@a.example.com":        false,
		"https://a.example.com:8443":        false,
		"https://app.ultrafinance.io.evil.": false,
	}
	for origin, want := range cases {
		if got := IsOriginAllowed(origin, allowed); got != want {
			t.Errorf("IsOriginAllowed(%q) = %v, want %v", origin, got, want)
		}
	}
	if !IsOriginAllowed("https://anything.io", []string{"*"}) {
		t.Error("wildcard should allow")
	}
}

// corsEngine builds a test server with the CORS middleware and one simple route.
func corsEngine(cfg CORSConfig) *gin.Engine {
	e := gin.New()
	e.Use(CORS(cfg))
	e.GET("/", func(c *gin.Context) { c.Status(http.StatusOK) })
	return e
}

// TestCORS checks the headers sent to allowed and blocked websites, wildcard handling with logins, and browser pre-checks.
func TestCORS(t *testing.T) {
	t.Run("simple request", func(t *testing.T) {
		e := corsEngine(CORSConfig{
			AllowedOrigins:   []string{"https://*.example.com"},
			ExposedHeaders:   []string{RequestIDHeader},
			AllowCredentials: true,
		})
		rec := do(e, http.MethodGet, "/", "", map[string]string{"Origin": "https://app.example.com"})
		h := rec.Header()
		if h.Get("Access-Control-Allow-Origin") != "https://app.example.com" || h.Get("Access-Control-Allow-Credentials") != "true" {
			t.Fatalf("headers %v", h)
		}
		if h.Get("Access-Control-Expose-Headers") != RequestIDHeader || !strings.Contains(h.Get("Vary"), "Origin") {
			t.Fatalf("headers %v", h)
		}
		rec = do(e, http.MethodGet, "/", "", map[string]string{"Origin": "https://evil.com"})
		if rec.Code != http.StatusOK || rec.Header().Get("Access-Control-Allow-Origin") != "" {
			t.Fatalf("disallowed origin got headers %v", rec.Header())
		}
		if !strings.Contains(rec.Header().Get("Vary"), "Origin") {
			t.Fatal("Vary missing for disallowed origin")
		}
	})
	t.Run("never reflects wildcard with credentials", func(t *testing.T) {
		e := corsEngine(CORSConfig{AllowedOrigins: []string{"*"}, AllowCredentials: true})
		rec := do(e, http.MethodGet, "/", "", map[string]string{"Origin": "https://evil.com"})
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
			t.Fatalf("Allow-Origin %q with credentials", got)
		}
		e = corsEngine(CORSConfig{AllowedOrigins: []string{"*"}})
		rec = do(e, http.MethodGet, "/", "", map[string]string{"Origin": "https://any.com"})
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "*" {
			t.Fatalf("Allow-Origin %q", got)
		}
	})
	t.Run("preflight", func(t *testing.T) {
		e := corsEngine(CORSConfig{
			AllowedOrigins: []string{"https://app.example.com"},
			AllowedMethods: []string{http.MethodGet, http.MethodPost},
			MaxAge:         10 * time.Minute,
		})
		preflight := map[string]string{
			"Origin":                         "https://app.example.com",
			"Access-Control-Request-Method":  http.MethodPost,
			"Access-Control-Request-Headers": "content-type",
		}
		rec := do(e, http.MethodOptions, "/", "", preflight)
		h := rec.Header()
		if rec.Code != http.StatusNoContent {
			t.Fatalf("status %d", rec.Code)
		}
		if h.Get("Access-Control-Allow-Methods") != "GET, POST" || h.Get("Access-Control-Max-Age") != "600" {
			t.Fatalf("headers %v", h)
		}
		if !strings.Contains(h.Get("Access-Control-Allow-Headers"), IdempotencyKeyHeader) {
			t.Fatalf("default headers missing: %v", h)
		}
		if len(h.Values("Vary")) < 3 {
			t.Fatalf("Vary %v", h.Values("Vary"))
		}
		preflight["Origin"] = "https://evil.com"
		if rec := do(e, http.MethodOptions, "/", "", preflight); rec.Code != http.StatusForbidden {
			t.Fatalf("disallowed preflight status %d", rec.Code)
		}
	})
	t.Run("resolver adds business websites", func(t *testing.T) {
		e := corsEngine(CORSConfig{
			AllowedOrigins: []string{"https://console.example.com"},
			Resolve:        func(_ *gin.Context, origin string) bool { return origin == "https://shop.example" },
		})
		preflight := map[string]string{"Origin": "https://shop.example", "Access-Control-Request-Method": http.MethodGet}
		if rec := do(e, http.MethodOptions, "/", "", preflight); rec.Code != http.StatusNoContent || rec.Header().Get("Access-Control-Allow-Origin") != "https://shop.example" {
			t.Fatalf("business preflight %d %v", rec.Code, rec.Header())
		}
		rec := do(e, http.MethodGet, "/", "", map[string]string{"Origin": "https://shop.example"})
		if rec.Header().Get("Access-Control-Allow-Origin") != "https://shop.example" || !strings.Contains(rec.Header().Get("Vary"), "Origin") {
			t.Fatalf("business request headers %v", rec.Header())
		}
		rec = do(e, http.MethodGet, "/", "", map[string]string{"Origin": "https://console.example.com"})
		if rec.Header().Get("Access-Control-Allow-Origin") != "https://console.example.com" {
			t.Fatalf("platform origin headers %v", rec.Header())
		}
		preflight["Origin"] = "https://other.example"
		if rec := do(e, http.MethodOptions, "/", "", preflight); rec.Code != http.StatusForbidden {
			t.Fatalf("unknown website preflight status %d", rec.Code)
		}
		rec = do(e, http.MethodGet, "/", "", map[string]string{"Origin": "https://other.example"})
		if rec.Header().Get("Access-Control-Allow-Origin") != "" || !strings.Contains(rec.Header().Get("Vary"), "Origin") {
			t.Fatalf("unknown website got headers %v", rec.Header())
		}
	})
}

// gzipCase describes one request and response and whether the response should come back compressed.
type gzipCase struct {
	name           string
	method         string
	acceptEncoding string
	contentType    string
	contentEnc     string
	status         int
	body           string
	headers        map[string]string
	wantGzip       bool
}

// gzipCases lists the request and response combinations used by the compression tests.
func gzipCases() []gzipCase {
	large := strings.Repeat(`{"k":"v"},`, 1000)
	return []gzipCase{
		{name: "large json", acceptEncoding: "gzip, deflate", contentType: "application/json", body: large, wantGzip: true},
		{name: "small json", acceptEncoding: "gzip", contentType: "application/json", body: `{"ok":true}`},
		{name: "exact threshold", acceptEncoding: "gzip", contentType: "text/plain", body: strings.Repeat("x", DefaultGzipThreshold), wantGzip: true},
		{name: "below threshold", acceptEncoding: "gzip", contentType: "text/plain", body: strings.Repeat("x", DefaultGzipThreshold-1)},
		{name: "no accept", contentType: "text/plain", body: large},
		{name: "q=0", acceptEncoding: "gzip;q=0", contentType: "text/plain", body: large},
		{name: "binary", acceptEncoding: "gzip", contentType: "image/png", body: large},
		{name: "already encoded", acceptEncoding: "gzip", contentType: "text/plain", contentEnc: "br", body: large},
		{name: "head", method: http.MethodHead, acceptEncoding: "gzip", contentType: "text/plain", body: large},
		{name: "upgrade", acceptEncoding: "gzip", contentType: "text/plain", body: large, headers: map[string]string{"Connection": "keep-alive, Upgrade"}},
		{name: "no content", acceptEncoding: "gzip", contentType: "text/plain", status: http.StatusNoContent},
		{name: "not modified", acceptEncoding: "gzip", contentType: "text/plain", status: http.StatusNotModified},
	}
}

// request returns the method and headers to send for this case, defaulting to GET.
func (tc gzipCase) request() (string, map[string]string) {
	method := tc.method
	if method == "" {
		method = http.MethodGet
	}
	headers := map[string]string{}
	for k, v := range tc.headers {
		headers[k] = v
	}
	if tc.acceptEncoding != "" {
		headers["Accept-Encoding"] = tc.acceptEncoding
	}
	return method, headers
}

// wantStatus returns the status code the handler sends for this case, defaulting to 201.
func (tc gzipCase) wantStatus() int {
	if tc.status == 0 {
		return http.StatusCreated
	}
	return tc.status
}

// write sends this case's headers, status and body as the handler's response.
func (tc gzipCase) write(w http.ResponseWriter) {
	w.Header().Set("Content-Type", tc.contentType)
	if tc.contentEnc != "" {
		w.Header().Set("Content-Encoding", tc.contentEnc)
	}
	w.WriteHeader(tc.wantStatus())
	_, _ = io.WriteString(w, tc.body)
}

// checkGzip checks the status, compression and body of a response against what the case expects.
func checkGzip(t *testing.T, tc gzipCase, rec *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Code != tc.wantStatus() {
		t.Fatalf("status %d", rec.Code)
	}
	if !strings.Contains(rec.Header().Get("Vary"), "Accept-Encoding") {
		t.Fatal("missing Vary")
	}
	gzipped := rec.Header().Get("Content-Encoding") == "gzip"
	if gzipped != tc.wantGzip {
		t.Fatalf("gzipped=%v want %v (enc %q)", gzipped, tc.wantGzip, rec.Header().Get("Content-Encoding"))
	}
	body := rec.Body.String()
	if gzipped {
		zr, err := gzip.NewReader(rec.Body)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := io.ReadAll(zr)
		if err != nil {
			t.Fatal(err)
		}
		body = string(raw)
	}
	method, _ := tc.request()
	bodyless := method == http.MethodHead || tc.status == http.StatusNoContent || tc.status == http.StatusNotModified
	if !bodyless && body != tc.body {
		t.Fatalf("body mismatch: got %d bytes want %d", len(body), len(tc.body))
	}
}

// TestGzip runs every compression case through both the plain net/http and the Gin versions.
func TestGzip(t *testing.T) {
	t.Run("net/http", func(t *testing.T) {
		for _, tc := range gzipCases() {
			t.Run(tc.name, func(t *testing.T) {
				h := GzipHandler(DefaultGzipThreshold)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					tc.write(w)
				}))
				method, headers := tc.request()
				checkGzip(t, tc, do(h, method, "/", "", headers))
			})
		}
	})
	t.Run("gin", func(t *testing.T) {
		for _, tc := range gzipCases() {
			t.Run(tc.name, func(t *testing.T) {
				method, headers := tc.request()
				e := gin.New()
				e.Use(Gzip(DefaultGzipThreshold))
				e.Handle(method, "/", func(c *gin.Context) {
					tc.write(c.Writer)
				})
				checkGzip(t, tc, do(e, method, "/", "", headers))
			})
		}
	})
}

// TestGzipGinReportsStatusAndWireSize checks that earlier middleware sees the real status and a size smaller than the original body.
func TestGzipGinReportsStatusAndWireSize(t *testing.T) {
	body := strings.Repeat("y", 10<<10)
	var status, size int
	e := gin.New()
	e.Use(func(c *gin.Context) {
		c.Next()
		status, size = c.Writer.Status(), c.Writer.Size()
	}, Gzip(DefaultGzipThreshold))
	e.GET("/", func(c *gin.Context) {
		c.String(http.StatusAccepted, body)
	})
	rec := do(e, http.MethodGet, "/", "", map[string]string{"Accept-Encoding": "gzip"})
	if rec.Header().Get("Content-Encoding") != "gzip" || status != http.StatusAccepted || size <= 0 || size >= len(body) {
		t.Fatalf("enc=%q status=%d size=%d", rec.Header().Get("Content-Encoding"), status, size)
	}
}

// TestAcceptsGzip checks which Accept-Encoding headers count as asking for gzip.
func TestAcceptsGzip(t *testing.T) {
	cases := map[string]bool{
		"":                       false,
		"gzip":                   true,
		"GZip":                   true,
		"x-gzip":                 true,
		"gzip;q=0":               false,
		"gzip;q=0.0":             false,
		"gzip;Q=0":               false,
		"gzip ; q = 0":           false,
		"identity, gzip;q=0.000": false,
		"gzip;q=0.001":           true,
		"br;q=1, gzip;q=0.5":     true,
		"gzip;q=1.5":             false,
		"gzip;q=abc":             false,
		"deflate, br":            false,
		"gzip;q=0, gzip;q=1":     true,
		"*":                      true,
		"*;q=0":                  false,
		"*, gzip;q=0":            false,
		"*;q=0.1, deflate":       true,
		"br, *;q=0, GZIP;q=1":    true,
	}
	for header, want := range cases {
		if got := acceptsGzip(header); got != want {
			t.Errorf("acceptsGzip(%q) = %v, want %v", header, got, want)
		}
	}
}

// storeFactory creates a fresh store for one test.
type storeFactory func(t *testing.T) IdempotencyStore

// storeFactories returns a maker for each store type so every test runs against both memory and Redis.
func storeFactories() map[string]storeFactory {
	return map[string]storeFactory{
		"memory": func(*testing.T) IdempotencyStore {
			return NewMemoryIdempotencyStore(DefaultIdempotencyMaxEntries)
		},
		"redis": func(t *testing.T) IdempotencyStore {
			mr := miniredis.RunT(t)
			client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
			t.Cleanup(func() { _ = client.Close() })
			return NewRedisIdempotencyStore(client, DefaultIdempotencyRedisPrefix)
		},
	}
}

// idemServer is a test server with retry-safe routes that counts how often the handler runs and how often it acted.
type idemServer struct {
	engine *gin.Engine
	store  IdempotencyStore
	calls  atomic.Int32
	acted  atomic.Int32
	status atomic.Int32
	paused atomic.Bool
}

// newIdemServer builds a test server with an orders route, a trade route that refuses while paused, a send route that acts and then is refused, and a route that always crashes.
func newIdemServer(store IdempotencyStore, opts ...IdempotencyOption) *idemServer {
	s := &idemServer{engine: gin.New(), store: store}
	s.status.Store(http.StatusCreated)
	s.engine.Use(Recovery(zap.NewNop()))
	opts = append([]IdempotencyOption{WithIdempotencyStore(store)}, opts...)
	s.engine.POST("/orders", Idempotency(time.Minute, opts...), func(c *gin.Context) {
		n := s.calls.Add(1)
		c.JSON(int(s.status.Load()), gin.H{"call": n})
	})
	s.engine.POST("/trades", Idempotency(time.Minute, opts...), func(c *gin.Context) {
		n := s.calls.Add(1)
		if s.paused.Load() {
			httperror.Write(c, httperror.New(http.StatusUnprocessableEntity, "daily_turnover_exceeded", "over the daily limit").AsTransient())
			return
		}
		s.acted.Add(1)
		c.JSON(http.StatusCreated, gin.H{"call": n})
	})
	s.engine.POST("/sends", Idempotency(time.Minute, opts...), func(c *gin.Context) {
		s.calls.Add(1)
		s.acted.Add(1)
		httperror.Write(c, httperror.New(http.StatusUnprocessableEntity, "rejected", "the venue refused the order"))
	})
	s.engine.POST("/panic", Idempotency(time.Minute, opts...), func(*gin.Context) {
		s.calls.Add(1)
		panic("boom")
	})
	return s
}

// post sends a JSON POST with an optional retry key and extra header name and value pairs.
func (s *idemServer) post(path, key, body string, extra ...string) *httptest.ResponseRecorder {
	headers := map[string]string{"Content-Type": "application/json"}
	if key != "" {
		headers[IdempotencyKeyHeader] = key
	}
	for i := 0; i+1 < len(extra); i += 2 {
		headers[extra[i]] = extra[i+1]
	}
	return do(s.engine, http.MethodPost, path, body, headers)
}

// TestIdempotency checks replay, mismatch, which status codes are kept, crashes, per-caller keys and running requests for each store.
func TestIdempotency(t *testing.T) {
	for name, factory := range storeFactories() {
		t.Run(name, func(t *testing.T) {
			t.Run("missing key", func(t *testing.T) {
				s := newIdemServer(factory(t))
				rec := s.post("/orders", "", `{}`)
				if rec.Code != http.StatusBadRequest || s.calls.Load() != 0 {
					t.Fatalf("status %d calls %d", rec.Code, s.calls.Load())
				}
			})
			t.Run("replay", func(t *testing.T) {
				s := newIdemServer(factory(t))
				first := s.post("/orders", "k1", `{"a":1}`)
				second := s.post("/orders", "k1", `{"a":1}`)
				if first.Code != http.StatusCreated || second.Code != http.StatusCreated {
					t.Fatalf("status %d %d", first.Code, second.Code)
				}
				if second.Body.String() != first.Body.String() || s.calls.Load() != 1 {
					t.Fatalf("not replayed: %q calls %d", second.Body.String(), s.calls.Load())
				}
				if second.Header().Get(IdempotencyReplayedHeader) != "true" || first.Header().Get(IdempotencyReplayedHeader) != "" {
					t.Fatal("replay header wrong")
				}
				if second.Header().Get("Content-Type") != first.Header().Get("Content-Type") {
					t.Fatal("content type not replayed")
				}
			})
			t.Run("mismatch", func(t *testing.T) {
				s := newIdemServer(factory(t))
				s.post("/orders", "k1", `{"a":1}`)
				rec := s.post("/orders", "k1", `{"a":2}`)
				if rec.Code != http.StatusUnprocessableEntity || errorCode(t, rec) != "unprocessable" {
					t.Fatalf("status %d", rec.Code)
				}
			})
			t.Run("same route different path", func(t *testing.T) {
				s := newIdemServer(factory(t))
				s.engine.POST("/accounts/:account/orders", Idempotency(time.Minute, WithIdempotencyStore(s.store)), func(c *gin.Context) {
					s.calls.Add(1)
					c.Status(http.StatusOK)
				})
				first := s.post("/accounts/a1/orders", "k1", `{}`)
				second := s.post("/accounts/a2/orders", "k1", `{}`)
				third := s.post("/accounts/a1/orders?x=1", "k1", `{}`)
				if first.Code != http.StatusOK || second.Code != http.StatusUnprocessableEntity || third.Code != http.StatusUnprocessableEntity || s.calls.Load() != 1 {
					t.Fatalf("status %d %d %d calls %d", first.Code, second.Code, third.Code, s.calls.Load())
				}
			})
			t.Run("400 released", func(t *testing.T) {
				s := newIdemServer(factory(t))
				s.status.Store(http.StatusBadRequest)
				s.post("/orders", "k1", `{}`)
				s.status.Store(http.StatusCreated)
				rec := s.post("/orders", "k1", `{}`)
				if rec.Code != http.StatusCreated || s.calls.Load() != 2 {
					t.Fatalf("status %d calls %d", rec.Code, s.calls.Load())
				}
			})
			t.Run("500 released", func(t *testing.T) {
				s := newIdemServer(factory(t))
				s.status.Store(http.StatusBadGateway)
				s.post("/orders", "k1", `{}`)
				s.status.Store(http.StatusCreated)
				if rec := s.post("/orders", "k1", `{}`); rec.Code != http.StatusCreated || s.calls.Load() != 2 {
					t.Fatalf("status %d calls %d", rec.Code, s.calls.Load())
				}
			})
			t.Run("409 cached", func(t *testing.T) {
				s := newIdemServer(factory(t))
				s.status.Store(http.StatusConflict)
				s.post("/orders", "k1", `{}`)
				s.status.Store(http.StatusCreated)
				if rec := s.post("/orders", "k1", `{}`); rec.Code != http.StatusConflict || s.calls.Load() != 1 {
					t.Fatalf("status %d calls %d", rec.Code, s.calls.Load())
				}
			})
			t.Run("423 and 429 released", func(t *testing.T) {
				for _, status := range []int{http.StatusLocked, http.StatusTooManyRequests} {
					s := newIdemServer(factory(t))
					s.status.Store(int32(status))
					s.post("/orders", "k1", `{}`)
					s.status.Store(http.StatusCreated)
					if rec := s.post("/orders", "k1", `{}`); rec.Code != http.StatusCreated || s.calls.Load() != 2 {
						t.Fatalf("after %d: status %d calls %d", status, rec.Code, s.calls.Load())
					}
				}
			})
			t.Run("transient refusal released", func(t *testing.T) {
				s := newIdemServer(factory(t))
				s.paused.Store(true)
				first := s.post("/trades", "k1", `{}`)
				if first.Code != http.StatusUnprocessableEntity || !httperror.IsTransient(first.Header()) {
					t.Fatalf("status %d header %q", first.Code, first.Header().Get(httperror.TransientHeader))
				}
				s.paused.Store(false)
				second := s.post("/trades", "k1", `{}`)
				if second.Code != http.StatusCreated || second.Header().Get(IdempotencyReplayedHeader) != "" || s.calls.Load() != 2 {
					t.Fatalf("status %d calls %d", second.Code, s.calls.Load())
				}
				third := s.post("/trades", "k1", `{}`)
				if third.Body.String() != second.Body.String() || third.Header().Get(IdempotencyReplayedHeader) != "true" || s.acted.Load() != 1 {
					t.Fatalf("not replayed: %q acted %d", third.Body.String(), s.acted.Load())
				}
			})
			t.Run("validation error replays", func(t *testing.T) {
				s := newIdemServer(factory(t))
				s.status.Store(http.StatusUnprocessableEntity)
				first := s.post("/orders", "k1", `{}`)
				s.status.Store(http.StatusCreated)
				second := s.post("/orders", "k1", `{}`)
				if second.Code != http.StatusUnprocessableEntity || second.Body.String() != first.Body.String() || s.calls.Load() != 1 {
					t.Fatalf("status %d calls %d", second.Code, s.calls.Load())
				}
			})
			t.Run("refusal after acting replays", func(t *testing.T) {
				s := newIdemServer(factory(t))
				first := s.post("/sends", "k1", `{}`)
				second := s.post("/sends", "k1", `{}`)
				if second.Code != http.StatusUnprocessableEntity || second.Body.String() != first.Body.String() || s.acted.Load() != 1 {
					t.Fatalf("status %d acted %d", second.Code, s.acted.Load())
				}
			})
			t.Run("transient refusal in flight", func(t *testing.T) {
				testTransientInFlight(t, factory(t))
			})
			t.Run("202 locks", func(t *testing.T) {
				s := newIdemServer(factory(t))
				s.status.Store(http.StatusAccepted)
				s.post("/orders", "k1", `{}`)
				s.status.Store(http.StatusCreated)
				rec := s.post("/orders", "k1", `{}`)
				if rec.Code != http.StatusAccepted || s.calls.Load() != 1 {
					t.Fatalf("status %d calls %d", rec.Code, s.calls.Load())
				}
			})
			t.Run("unknown 5xx locks", func(t *testing.T) {
				s := newIdemServer(factory(t), WithUnknownOutcomeStatuses(http.StatusAccepted, http.StatusGatewayTimeout))
				s.status.Store(http.StatusGatewayTimeout)
				s.post("/orders", "k1", `{}`)
				s.status.Store(http.StatusCreated)
				if rec := s.post("/orders", "k1", `{}`); rec.Code != http.StatusGatewayTimeout || s.calls.Load() != 1 {
					t.Fatalf("status %d calls %d", rec.Code, s.calls.Load())
				}
			})
			t.Run("custom classifier", func(t *testing.T) {
				s := newIdemServer(factory(t), WithCacheClassifier(func(int) bool { return false }))
				s.post("/orders", "k1", `{}`)
				s.post("/orders", "k1", `{}`)
				if s.calls.Load() != 2 {
					t.Fatalf("calls %d", s.calls.Load())
				}
			})
			t.Run("panic marks unknown", func(t *testing.T) {
				s := newIdemServer(factory(t))
				first := s.post("/panic", "k1", `{}`)
				second := s.post("/panic", "k1", `{}`)
				if first.Code != http.StatusInternalServerError || second.Code != http.StatusInternalServerError {
					t.Fatalf("status %d %d", first.Code, second.Code)
				}
				if errorCode(t, second) != CodeOutcomeUnknown || s.calls.Load() != 1 {
					t.Fatalf("calls %d body %q", s.calls.Load(), second.Body.String())
				}
			})
			t.Run("scope", func(t *testing.T) {
				s := newIdemServer(factory(t), WithKeyScope(func(c *gin.Context) string { return c.GetHeader("X-User") }))
				s.post("/orders", "k1", `{}`, "X-User", "alice")
				rec := s.post("/orders", "k1", `{"other":true}`, "X-User", "bob")
				if rec.Code != http.StatusCreated || s.calls.Load() != 2 {
					t.Fatalf("status %d calls %d", rec.Code, s.calls.Load())
				}
				if rec := s.post("/orders", "k1", `{}`, "X-User", "alice"); rec.Header().Get(IdempotencyReplayedHeader) != "true" {
					t.Fatal("alice not replayed")
				}
			})
			t.Run("in flight", func(t *testing.T) {
				testInFlight(t, factory(t))
			})
		})
	}
	t.Run("oversized body rejected", func(t *testing.T) {
		s := newIdemServer(NewMemoryIdempotencyStore(DefaultIdempotencyMaxEntries))
		body := `"` + strings.Repeat("x", maxIdempotentBodyBytes) + `"`
		if rec := s.post("/orders", "k1", body); rec.Code != http.StatusRequestEntityTooLarge || s.calls.Load() != 0 {
			t.Fatalf("status %d calls %d", rec.Code, s.calls.Load())
		}
	})
}

// testInFlight checks that a second request with the same key is rejected while the first is still running.
func testInFlight(t *testing.T, store IdempotencyStore) {
	release := make(chan struct{})
	entered := make(chan struct{})
	e := gin.New()
	e.POST("/slow", Idempotency(time.Minute, WithIdempotencyStore(store)), func(c *gin.Context) {
		close(entered)
		<-release
		c.Status(http.StatusCreated)
	})
	headers := map[string]string{IdempotencyKeyHeader: "k1"}
	var wg sync.WaitGroup
	var first *httptest.ResponseRecorder
	wg.Go(func() {
		first = do(e, http.MethodPost, "/slow", `{}`, headers)
	})
	<-entered
	second := do(e, http.MethodPost, "/slow", `{}`, headers)
	close(release)
	wg.Wait()
	if second.Code != http.StatusConflict || first.Code != http.StatusCreated {
		t.Fatalf("status first=%d second=%d", first.Code, second.Code)
	}
}

// testTransientInFlight checks that a request whose first try will be refused transiently still holds its key while running, and is run afresh after.
func testTransientInFlight(t *testing.T, store IdempotencyStore) {
	release := make(chan struct{})
	entered := make(chan struct{}, 1)
	var paused atomic.Bool
	var acted atomic.Int32
	paused.Store(true)
	e := gin.New()
	e.POST("/slow", Idempotency(time.Minute, WithIdempotencyStore(store)), func(c *gin.Context) {
		if paused.Load() {
			entered <- struct{}{}
			<-release
			httperror.Write(c, httperror.New(http.StatusLocked, "signing_paused", "trading is paused").AsTransient())
			return
		}
		acted.Add(1)
		c.Status(http.StatusCreated)
	})
	headers := map[string]string{IdempotencyKeyHeader: "k1"}
	var wg sync.WaitGroup
	var first *httptest.ResponseRecorder
	wg.Go(func() {
		first = do(e, http.MethodPost, "/slow", `{}`, headers)
	})
	<-entered
	second := do(e, http.MethodPost, "/slow", `{}`, headers)
	close(release)
	wg.Wait()
	paused.Store(false)
	third := do(e, http.MethodPost, "/slow", `{}`, headers)
	if first.Code != http.StatusLocked || second.Code != http.StatusConflict || third.Code != http.StatusCreated || acted.Load() != 1 {
		t.Fatalf("status first=%d second=%d third=%d acted=%d", first.Code, second.Code, third.Code, acted.Load())
	}
}

// keptStore is an idempotency store that remembers every answer handed to it to keep.
type keptStore struct {
	IdempotencyStore
	mu   sync.Mutex
	kept [][]byte
}

// Complete remembers the answer, then keeps it in the wrapped store.
func (s *keptStore) Complete(ctx context.Context, key string, record IdempotencyRecord, ttl time.Duration) error {
	s.mu.Lock()
	s.kept = append(s.kept, record.Body)
	s.mu.Unlock()
	return s.IdempotencyStore.Complete(ctx, key, record, ttl)
}

// TestIdempotencyNoStore checks a no-store answer's secret never reaches the store and a replay says it was already shown.
func TestIdempotencyNoStore(t *testing.T) {
	for name, factory := range storeFactories() {
		t.Run(name, func(t *testing.T) {
			store := &keptStore{IdempotencyStore: factory(t)}
			var calls atomic.Int32
			e := gin.New()
			e.POST("/keys", Idempotency(time.Minute, WithIdempotencyStore(store)), func(c *gin.Context) {
				calls.Add(1)
				c.Header("Cache-Control", "private, no-store")
				c.JSON(http.StatusCreated, gin.H{"secret": "uf_sk_live_abc.topsecret"})
			})
			post := func() *httptest.ResponseRecorder {
				return do(e, http.MethodPost, "/keys", `{}`, map[string]string{IdempotencyKeyHeader: "k1"})
			}
			if rec := post(); rec.Code != http.StatusCreated || !strings.Contains(rec.Body.String(), "topsecret") {
				t.Fatalf("first answer %d %s", rec.Code, rec.Body.String())
			}
			rec := post()
			if rec.Code != http.StatusConflict || errorCode(t, rec) != CodeSecretAlreadyShown || rec.Header().Get(IdempotencyReplayedHeader) != "true" {
				t.Fatalf("replay answered %d %s", rec.Code, rec.Body.String())
			}
			if calls.Load() != 1 {
				t.Fatalf("handler ran %d times, want once", calls.Load())
			}
			for _, body := range store.kept {
				if bytes.Contains(body, []byte("topsecret")) {
					t.Fatal("the secret was handed to the store")
				}
			}
		})
	}
}

// TestIdempotencyStores checks that each store fails closed when full or unreachable and frees keys once they expire.
func TestIdempotencyStores(t *testing.T) {
	t.Run("memory full", func(t *testing.T) {
		s := newIdemServer(NewMemoryIdempotencyStore(1))
		s.post("/orders", "k1", `{}`)
		rec := s.post("/orders", "k2", `{}`)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("status %d", rec.Code)
		}
	})
	t.Run("memory evicts expired first", func(t *testing.T) {
		ctx := context.Background()
		store := NewMemoryIdempotencyStore(1)
		now := time.Now()
		store.now = func() time.Time { return now }
		if _, outcome, err := store.Claim(ctx, "a", "f", time.Second); err != nil || outcome != ClaimAcquired {
			t.Fatalf("claim a: %v %v", outcome, err)
		}
		if _, _, err := store.Claim(ctx, "b", "f", time.Second); err != ErrIdempotencyStoreFull {
			t.Fatalf("expected full, got %v", err)
		}
		now = now.Add(2 * time.Second)
		if _, outcome, err := store.Claim(ctx, "b", "f", time.Second); err != nil || outcome != ClaimAcquired {
			t.Fatalf("claim b after expiry: %v %v", outcome, err)
		}
		if _, outcome, _ := store.Claim(ctx, "b", "f", time.Second); outcome != ClaimInFlight {
			t.Fatalf("expected in flight, got %v", outcome)
		}
	})
	t.Run("redis expires", func(t *testing.T) {
		ctx := context.Background()
		mr := miniredis.RunT(t)
		client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
		t.Cleanup(func() { _ = client.Close() })
		store := NewRedisIdempotencyStore(client, "test:")
		if _, outcome, err := store.Claim(ctx, "a", "f", time.Minute); err != nil || outcome != ClaimAcquired {
			t.Fatalf("claim: %v %v", outcome, err)
		}
		if !mr.Exists("test:a") {
			t.Fatal("prefix not applied")
		}
		if _, outcome, _ := store.Claim(ctx, "a", "f", time.Minute); outcome != ClaimInFlight {
			t.Fatalf("expected in flight, got %v", outcome)
		}
		mr.FastForward(2 * time.Minute)
		if _, outcome, err := store.Claim(ctx, "a", "g", time.Minute); err != nil || outcome != ClaimAcquired {
			t.Fatalf("claim after expiry: %v %v", outcome, err)
		}
	})
	t.Run("redis claim frees a dead request's key after the lock", func(t *testing.T) {
		ctx := context.Background()
		mr := miniredis.RunT(t)
		client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
		t.Cleanup(func() { _ = client.Close() })
		store := NewRedisIdempotencyStore(client, "test:", WithRedisClaimLock(time.Second))
		if _, outcome, err := store.Claim(ctx, "a", "f", time.Hour); err != nil || outcome != ClaimAcquired {
			t.Fatalf("claim: %v %v", outcome, err)
		}
		mr.FastForward(2 * time.Second)
		if _, outcome, err := store.Claim(ctx, "a", "f", time.Hour); err != nil || outcome != ClaimAcquired {
			t.Fatalf("claim after the lock ran out: %v %v", outcome, err)
		}
	})
	t.Run("redis keeps a finished answer for the full time", func(t *testing.T) {
		ctx := context.Background()
		mr := miniredis.RunT(t)
		client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
		t.Cleanup(func() { _ = client.Close() })
		store := NewRedisIdempotencyStore(client, "test:", WithRedisClaimLock(time.Second))
		claim, _, err := store.Claim(ctx, "a", "f", time.Hour)
		if err != nil {
			t.Fatalf("claim: %v", err)
		}
		done := IdempotencyRecord{Fingerprint: "f", Token: claim.Token, Completed: true, Status: http.StatusCreated}
		if err := store.Complete(ctx, "a", done, time.Hour); err != nil {
			t.Fatalf("complete: %v", err)
		}
		mr.FastForward(time.Minute)
		if _, outcome, _ := store.Claim(ctx, "a", "f", time.Hour); outcome != ClaimReplay {
			t.Fatalf("expected replay, got %v", outcome)
		}
	})
	for name, factory := range storeFactories() {
		t.Run(name+" stale claim cannot touch a newer claim", func(t *testing.T) {
			ctx := context.Background()
			store := factory(t)
			old, _, err := store.Claim(ctx, "a", "f", time.Hour)
			if err != nil {
				t.Fatalf("claim: %v", err)
			}
			stale := IdempotencyRecord{Fingerprint: "f", Token: "not-" + old.Token, Completed: true, Status: http.StatusOK}
			if err := store.Complete(ctx, "a", stale, time.Hour); !errors.Is(err, ErrIdempotencyClaimLost) {
				t.Fatalf("stale complete: %v", err)
			}
			if err := store.Release(ctx, "a", "not-"+old.Token); err != nil {
				t.Fatalf("stale release: %v", err)
			}
			if _, outcome, _ := store.Claim(ctx, "a", "f", time.Hour); outcome != ClaimInFlight {
				t.Fatalf("newer claim was disturbed: %v", outcome)
			}
		})
		t.Run(name+" timed out request is released, not stored", func(t *testing.T) {
			store := factory(t)
			var calls atomic.Int32
			e := gin.New()
			e.POST("/slow", func(c *gin.Context) {
				c.Next()
				if !c.Writer.Written() {
					c.JSON(http.StatusGatewayTimeout, gin.H{"error": "timeout"})
				}
			}, Idempotency(time.Minute, WithIdempotencyStore(store)), func(c *gin.Context) {
				ctx, cancel := context.WithTimeout(c.Request.Context(), time.Millisecond)
				defer cancel()
				c.Request = c.Request.WithContext(ctx)
				calls.Add(1)
				<-ctx.Done()
			})
			headers := map[string]string{IdempotencyKeyHeader: "k1"}
			first := do(e, http.MethodPost, "/slow", `{}`, headers)
			second := do(e, http.MethodPost, "/slow", `{}`, headers)
			if first.Code != http.StatusGatewayTimeout || second.Code != http.StatusGatewayTimeout || calls.Load() != 2 {
				t.Fatalf("status %d %d calls %d", first.Code, second.Code, calls.Load())
			}
		})
	}
	t.Run("redis unavailable", func(t *testing.T) {
		mr := miniredis.RunT(t)
		client := redis.NewClient(&redis.Options{Addr: mr.Addr(), MaxRetries: -1})
		t.Cleanup(func() { _ = client.Close() })
		mr.Close()
		s := newIdemServer(NewRedisIdempotencyStore(client, DefaultIdempotencyRedisPrefix))
		if rec := s.post("/orders", "k1", `{}`); rec.Code != http.StatusServiceUnavailable || s.calls.Load() != 0 {
			t.Fatalf("status %d calls %d", rec.Code, s.calls.Load())
		}
	})
}

// rateLimited builds a test server with the rate limiter and one simple route.
func rateLimited(rps float64, burst int, opts ...RateLimitOption) *gin.Engine {
	e := gin.New()
	e.Use(RateLimit(rps, burst, opts...))
	e.GET("/", func(c *gin.Context) { c.Status(http.StatusOK) })
	return e
}

// TestRateLimit checks rejection with Retry-After, fair refills, per-caller limits and that the tracked caller set stays bounded.
func TestRateLimit(t *testing.T) {
	t.Run("rejects with retry after", func(t *testing.T) {
		e := rateLimited(0.5, 2)
		for i := range 2 {
			if rec := do(e, http.MethodGet, "/", "", nil); rec.Code != http.StatusOK {
				t.Fatalf("request %d: %d", i, rec.Code)
			}
		}
		rec := do(e, http.MethodGet, "/", "", nil)
		if rec.Code != http.StatusTooManyRequests || errorCode(t, rec) != CodeRateLimited {
			t.Fatalf("status %d", rec.Code)
		}
		retry, err := strconv.Atoi(rec.Header().Get("Retry-After"))
		if err != nil || retry < 1 || retry > 2 {
			t.Fatalf("Retry-After %q", rec.Header().Get("Retry-After"))
		}
	})
	t.Run("rejected requests do not consume tokens", func(t *testing.T) {
		now := time.Now()
		cfgNow := func(c *rateLimitConfig) { c.now = func() time.Time { return now } }
		e := rateLimited(1, 1, cfgNow)
		do(e, http.MethodGet, "/", "", nil)
		for range 5 {
			do(e, http.MethodGet, "/", "", nil)
		}
		now = now.Add(time.Second)
		if rec := do(e, http.MethodGet, "/", "", nil); rec.Code != http.StatusOK {
			t.Fatalf("status %d after refill", rec.Code)
		}
	})
	t.Run("per key", func(t *testing.T) {
		e := rateLimited(0.001, 1, WithRateLimitKey(func(c *gin.Context) string { return c.GetHeader("X-User") }))
		if rec := do(e, http.MethodGet, "/", "", map[string]string{"X-User": "a"}); rec.Code != http.StatusOK {
			t.Fatalf("a: %d", rec.Code)
		}
		if rec := do(e, http.MethodGet, "/", "", map[string]string{"X-User": "b"}); rec.Code != http.StatusOK {
			t.Fatalf("b: %d", rec.Code)
		}
		if rec := do(e, http.MethodGet, "/", "", map[string]string{"X-User": "a"}); rec.Code != http.StatusTooManyRequests {
			t.Fatalf("a again: %d", rec.Code)
		}
	})
	t.Run("defaults to client ip", func(t *testing.T) {
		e := rateLimited(0.001, 1)
		req := func(ip string) int {
			return do(e, http.MethodGet, "/", "", map[string]string{"X-Real-IP": ip}).Code
		}
		if req("1.1.1.1") != http.StatusOK || req("1.1.1.1") != http.StatusTooManyRequests {
			t.Fatal("same client not limited")
		}
	})
	t.Run("limiter set bounded", func(t *testing.T) {
		now := time.Now()
		s := newLimiterSet(1, 1, 2, time.Minute)
		s.reserve("a", now)
		s.reserve("b", now)
		s.reserve("c", now)
		if s.len() != 2 {
			t.Fatalf("len %d", s.len())
		}
		if _, ok := s.entries["a"]; ok {
			t.Fatal("least recently used key not evicted")
		}
		s.reserve("d", now.Add(2*time.Minute))
		if s.len() != 1 {
			t.Fatalf("idle limiters not evicted: %d", s.len())
		}
	})
}

// failingRateStore is a rate limit store whose every call fails, like Redis being down.
type failingRateStore struct{}

// Take always fails.
func (failingRateStore) Take(context.Context, string, float64, int) (time.Duration, error) {
	return 0, errors.New("redis down")
}

// TestRateLimitStores checks replicas sharing Redis admit one allowance, the memory store honours per-call limits, and a failing store refuses with 503 and reports once.
func TestRateLimitStores(t *testing.T) {
	t.Run("replicas share one allowance in redis", func(t *testing.T) {
		mr := miniredis.RunT(t)
		client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
		t.Cleanup(func() { _ = client.Close() })
		store := NewRedisRateLimitStore(client, "test:")
		replicas := make([]*gin.Engine, 3)
		for i := range replicas {
			replicas[i] = rateLimited(0.001, 5, WithRateLimitStore(store, nil))
		}
		admitted := 0
		for i := range 15 {
			if do(replicas[i%3], http.MethodGet, "/", "", map[string]string{"X-Real-IP": "9.9.9.9"}).Code == http.StatusOK {
				admitted++
			}
		}
		if admitted != 5 {
			t.Fatalf("admitted %d across three replicas, want 5", admitted)
		}
		if do(replicas[0], http.MethodGet, "/", "", map[string]string{"X-Real-IP": "8.8.8.8"}).Code != http.StatusOK {
			t.Fatal("another caller was limited by the first one's allowance")
		}
	})
	t.Run("redis refills", func(t *testing.T) {
		mr := miniredis.RunT(t)
		client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
		t.Cleanup(func() { _ = client.Close() })
		store := NewRedisRateLimitStore(client, "")
		ctx := context.Background()
		if wait, err := store.Take(ctx, "k", 20, 1); err != nil || wait != 0 {
			t.Fatalf("first take: %v %v", wait, err)
		}
		wait, err := store.Take(ctx, "k", 20, 1)
		if err != nil || wait <= 0 || wait > 50*time.Millisecond {
			t.Fatalf("second take wait %v err %v", wait, err)
		}
		time.Sleep(wait + 5*time.Millisecond)
		if wait, err := store.Take(ctx, "k", 20, 1); err != nil || wait != 0 {
			t.Fatalf("after refill: %v %v", wait, err)
		}
	})
	t.Run("memory store uses the limit of each call", func(t *testing.T) {
		store := NewMemoryRateLimitStore(10, time.Minute)
		ctx := context.Background()
		for i := range 3 {
			if wait, _ := store.Take(ctx, "app:1", 0.001, 3); wait != 0 {
				t.Fatalf("take %d refused", i)
			}
		}
		if wait, _ := store.Take(ctx, "app:1", 0.001, 3); wait == 0 {
			t.Fatal("fourth take admitted with a burst of 3")
		}
		if wait, _ := store.Take(ctx, "app:2", 0.001, 1); wait != 0 {
			t.Fatal("another key refused")
		}
	})
	t.Run("failing store refuses rather than letting requests through", func(t *testing.T) {
		var reported atomic.Int32
		e := rateLimited(1000, 1000, WithRateLimitStore(failingRateStore{}, func(error) { reported.Add(1) }))
		for range 3 {
			if rec := do(e, http.MethodGet, "/", "", nil); rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("broken store answered %d, want 503", rec.Code)
			}
		}
		if reported.Load() != 1 {
			t.Fatalf("store failure reported %d times, want once", reported.Load())
		}
	})
}

// TestRecovery checks that a crash returns a safe error, is logged with the request ID, and does not overwrite a sent response.
func TestRecovery(t *testing.T) {
	l, logs := observedLogger()
	e := gin.New()
	e.Use(RequestID(), Recovery(l))
	e.GET("/boom", func(*gin.Context) { panic(errors.New("db dsn postgres://user:pw@host")) })
	e.GET("/late", func(c *gin.Context) {
		c.String(http.StatusOK, "partial")
		panic("late")
	})

	rec := do(e, http.MethodGet, "/boom", "", map[string]string{RequestIDHeader: "req-1"})
	if rec.Code != http.StatusInternalServerError || errorCode(t, rec) != "internal" {
		t.Fatalf("status %d body %q", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "pw@host") || !strings.Contains(rec.Body.String(), "req-1") {
		t.Fatalf("body %q", rec.Body.String())
	}
	entry := logs.All()[0]
	fields := entry.ContextMap()
	stack, _ := fields["stack"].(string)
	if entry.Level != zapcore.ErrorLevel || fields["request_id"] != "req-1" || !strings.Contains(stack, "middleware_test.go") {
		t.Fatalf("log %v %v", entry.Level, fields)
	}

	rec = do(e, http.MethodGet, "/late", "", nil)
	if rec.Code != http.StatusOK || rec.Body.String() != "partial" {
		t.Fatalf("late panic rewrote response: %d %q", rec.Code, rec.Body.String())
	}
}

// TestRecoveryRepanicsAbortHandler checks that the special abort signal is passed on instead of being caught.
func TestRecoveryRepanicsAbortHandler(t *testing.T) {
	l, _ := observedLogger()
	e := gin.New()
	e.Use(Recovery(l))
	e.GET("/", func(*gin.Context) { panic(http.ErrAbortHandler) })
	defer func() {
		if recover() != http.ErrAbortHandler {
			t.Fatal("ErrAbortHandler swallowed")
		}
	}()
	do(e, http.MethodGet, "/", "", nil)
}

// TestRequestID checks that safe client IDs are kept, unsafe ones are replaced, and the ID reaches the context.
func TestRequestID(t *testing.T) {
	cases := map[string]bool{
		"abc-123_DEF.9":         true,
		strings.Repeat("a", 64): true,
		strings.Repeat("a", 65): false,
		"":                      false,
		"has space":             false,
		"inject\nheader":        false,
		"slash/path":            false,
		"ünïcode":               false,
	}
	for incoming, honoured := range cases {
		var seen string
		e := gin.New()
		e.Use(RequestID())
		e.GET("/", func(c *gin.Context) {
			seen = logger.RequestIDFromContext(c.Request.Context())
		})
		req := map[string]string{}
		if incoming != "" {
			req[RequestIDHeader] = incoming
		}
		rec := do(e, http.MethodGet, "/", "", req)
		got := rec.Header().Get(RequestIDHeader)
		if got != seen {
			t.Fatalf("%q: header %q context %q", incoming, got, seen)
		}
		if honoured && got != incoming {
			t.Fatalf("%q not honoured: %q", incoming, got)
		}
		if !honoured {
			if _, err := uuid.Parse(got); err != nil {
				t.Fatalf("%q: generated %q is not a uuid", incoming, got)
			}
		}
	}
}

// TestRequestLogger checks the logged fields and level, that secrets are not logged, and that health checks are skipped.
func TestRequestLogger(t *testing.T) {
	l, logs := observedLogger()
	var ctxLogger *zap.Logger
	e := gin.New()
	e.Use(RequestID(), RequestLogger(l))
	e.GET("/orders/:id", func(c *gin.Context) {
		ctxLogger = logger.FromContext(c.Request.Context())
		c.String(http.StatusNotFound, "missing")
	})
	e.GET("/healthz", func(c *gin.Context) { c.Status(http.StatusOK) })

	do(e, http.MethodGet, "/orders/1", `{"secret":"x"}`, map[string]string{
		"Authorization": "Bearer secret-token",
		RequestIDHeader: "req-9",
	})
	do(e, http.MethodGet, "/healthz", "", nil)

	if logs.Len() != 1 {
		t.Fatalf("expected one entry, got %d", logs.Len())
	}
	entry := logs.All()[0]
	fields := entry.ContextMap()
	want := map[string]any{
		"method":     http.MethodGet,
		"route":      "/orders/:id",
		"status":     int64(http.StatusNotFound),
		"bytes":      int64(len("missing")),
		"request_id": "req-9",
		"client_ip":  "192.0.2.1",
	}
	for k, v := range want {
		if fields[k] != v {
			t.Fatalf("%s = %v, want %v (all %v)", k, fields[k], v, fields)
		}
	}
	if _, ok := fields["latency"]; !ok || entry.Level != zapcore.WarnLevel {
		t.Fatalf("latency/level: %v %v", fields, entry.Level)
	}
	for _, f := range entry.Context {
		if f.String == "Bearer secret-token" || f.Key == "body" || f.Key == "authorization" {
			t.Fatalf("sensitive field logged: %v", f)
		}
	}
	if ctxLogger == nil || ctxLogger == zap.L() {
		t.Fatal("request logger not stored in context")
	}
}

// TestClientInfo checks that the address, a cut user agent and only a plain device id reach the audit context.
func TestClientInfo(t *testing.T) {
	var got audit.Client
	e := gin.New()
	e.Use(ClientInfo())
	e.GET("/", func(c *gin.Context) { got = audit.ClientFrom(c.Request.Context()) })
	long := strings.Repeat("é", 400)
	do(e, http.MethodGet, "/", "", map[string]string{"User-Agent": long, DeviceIDHeader: "device-1.a_b"})
	if got.IP != "192.0.2.1" || got.DeviceID != "device-1.a_b" || len(got.UserAgent) > maxUserAgentLength || !utf8.ValidString(got.UserAgent) {
		t.Fatalf("client = %+v (ua %d bytes)", got, len(got.UserAgent))
	}
	for _, bad := range []string{"has space", "<script>", strings.Repeat("a", maxDeviceIDLength+1)} {
		do(e, http.MethodGet, "/", "", map[string]string{DeviceIDHeader: bad})
		if got.DeviceID != "" {
			t.Fatalf("device id %q kept", bad)
		}
	}
}

// TestRateLimitNamesAndRejects checks that named limits keep separate allowances and a refusal is reported once a minute.
func TestRateLimitNamesAndRejects(t *testing.T) {
	store := NewMemoryRateLimitStore(100, time.Minute)
	var rejected []string
	e := gin.New()
	opts := func(name string) []RateLimitOption {
		return []RateLimitOption{WithRateLimitStore(store, nil), WithRateLimitName(name), WithRateLimitOnReject(func(_ *gin.Context, key string) {
			rejected = append(rejected, key)
		})}
	}
	e.GET("/a", RateLimit(0.001, 1, opts("a")...), func(c *gin.Context) { c.Status(http.StatusOK) })
	e.GET("/b", RateLimit(0.001, 1, opts("b")...), func(c *gin.Context) { c.Status(http.StatusOK) })
	for _, path := range []string{"/a", "/b"} {
		if rec := do(e, http.MethodGet, path, "", nil); rec.Code != http.StatusOK {
			t.Fatalf("%s first call: %d", path, rec.Code)
		}
	}
	for range 3 {
		rec := do(e, http.MethodGet, "/a", "", nil)
		if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
			t.Fatalf("over limit: %d %q", rec.Code, rec.Header().Get("Retry-After"))
		}
	}
	if len(rejected) != 1 || rejected[0] != "a:192.0.2.1" {
		t.Fatalf("rejections reported %v, want one for a:192.0.2.1", rejected)
	}
}

// TestLockout checks that 401s lock a subject out across replicas sharing Redis, without touching other subjects.
func TestLockout(t *testing.T) {
	for _, tc := range []struct {
		name  string
		store func(t *testing.T) FailureStore
	}{
		{"memory", func(*testing.T) FailureStore { return NewMemoryFailureStore(100) }},
		{"redis", func(t *testing.T) FailureStore {
			mr := miniredis.RunT(t)
			return NewRedisFailureStore(redis.NewClient(&redis.Options{Addr: mr.Addr()}), "lock:")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := tc.store(t)
			var locked, failed atomic.Int32
			replica := func() *gin.Engine {
				e := gin.New()
				e.Use(Lockout(LockoutConfig{
					Store: store, Window: time.Minute,
					Subjects: func(c *gin.Context) []Subject {
						return []Subject{{Key: "ip:" + c.ClientIP(), Max: 10}, {Key: "key:" + c.GetHeader("X-Key"), Max: 3}}
					},
					OnFailure: func(*gin.Context) { failed.Add(1) },
					OnLock:    func(*gin.Context, Subject) { locked.Add(1) },
				}))
				e.GET("/", func(c *gin.Context) {
					if c.GetHeader("X-Good") == "" {
						c.Status(http.StatusUnauthorized)
						return
					}
					c.Status(http.StatusOK)
				})
				return e
			}
			replicas := []*gin.Engine{replica(), replica(), replica()}
			for i := range 3 {
				if rec := do(replicas[i], http.MethodGet, "/", "", map[string]string{"X-Key": "k1"}); rec.Code != http.StatusUnauthorized {
					t.Fatalf("failure %d: %d", i, rec.Code)
				}
			}
			rec := do(replicas[0], http.MethodGet, "/", "", map[string]string{"X-Key": "k1", "X-Good": "1"})
			if rec.Code != http.StatusTooManyRequests || errorCode(t, rec) != CodeLockedOut || rec.Header().Get("Retry-After") == "" {
				t.Fatalf("locked key answered %d %s", rec.Code, rec.Body.String())
			}
			if rec := do(replicas[1], http.MethodGet, "/", "", map[string]string{"X-Key": "k2", "X-Good": "1"}); rec.Code != http.StatusOK {
				t.Fatalf("other key answered %d", rec.Code)
			}
			if locked.Load() != 1 || failed.Load() != 3 {
				t.Fatalf("locked %d failed %d, want 1 and 3", locked.Load(), failed.Load())
			}
			first := FirstIn(store)
			one, err := first(context.Background(), "x", time.Minute)
			if err != nil || !one {
				t.Fatalf("first use: %v %v", one, err)
			}
			if again, _ := first(context.Background(), "x", time.Minute); again {
				t.Fatal("second use counted as first")
			}
		})
	}
}

// failingFailureStore is a lockout store that cannot be reached.
type failingFailureStore struct{}

// Fail reports that the store is unreachable.
func (failingFailureStore) Fail(context.Context, string, time.Duration) (int, time.Duration, error) {
	return 0, 0, errors.New("down")
}

// Failures reports that the store is unreachable.
func (failingFailureStore) Failures(context.Context, string) (int, time.Duration, error) {
	return 0, 0, errors.New("down")
}

// TestLockoutParallelSuccesses checks that eleven calls in flight at once with one key all succeed under a limit of ten.
func TestLockoutParallelSuccesses(t *testing.T) {
	const calls, limit = 11, 10
	for _, tc := range []struct {
		name  string
		store func(t *testing.T) FailureStore
	}{
		{"memory", func(*testing.T) FailureStore { return NewMemoryFailureStore(100) }},
		{"redis", func(t *testing.T) FailureStore {
			mr := miniredis.RunT(t)
			return NewRedisFailureStore(redis.NewClient(&redis.Options{Addr: mr.Addr()}), "lock:")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			release := make(chan struct{})
			var inside sync.WaitGroup
			inside.Add(calls)
			e := gin.New()
			e.Use(Lockout(LockoutConfig{
				Store: tc.store(t), Window: time.Minute,
				Subjects: func(c *gin.Context) []Subject { return []Subject{{Key: "key:" + c.GetHeader("X-Key"), Max: limit}} },
			}))
			e.GET("/", func(c *gin.Context) {
				inside.Done()
				<-release
				c.Status(http.StatusOK)
			})
			codes := make(chan int, calls)
			var wg sync.WaitGroup
			for range calls {
				wg.Go(func() { codes <- do(e, http.MethodGet, "/", "", map[string]string{"X-Key": "k1"}).Code })
			}
			inside.Wait()
			close(release)
			wg.Wait()
			close(codes)
			for code := range codes {
				if code != http.StatusOK {
					t.Fatalf("a parallel good call answered %d", code)
				}
			}
		})
	}
}

// TestLockoutNeedsConfirm checks a subject that needs confirming counts only the 401s whose handler confirmed them.
func TestLockoutNeedsConfirm(t *testing.T) {
	e := gin.New()
	e.Use(Lockout(LockoutConfig{
		Store: NewMemoryFailureStore(100), Window: time.Minute,
		Subjects: func(c *gin.Context) []Subject { return []Subject{{Key: "key:k1", Max: 2, NeedsConfirm: true}} },
	}))
	e.GET("/", func(c *gin.Context) {
		if c.GetHeader("X-Confirm") != "" {
			ConfirmFailure(c.Request.Context())
		}
		c.Status(http.StatusUnauthorized)
	})
	for range 5 {
		if rec := do(e, http.MethodGet, "/", "", nil); rec.Code != http.StatusUnauthorized {
			t.Fatalf("unconfirmed failure answered %d", rec.Code)
		}
	}
	for range 2 {
		do(e, http.MethodGet, "/", "", map[string]string{"X-Confirm": "1"})
	}
	if rec := do(e, http.MethodGet, "/", "", nil); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("after two confirmed failures answered %d, want 429", rec.Code)
	}
}

// TestLockoutStoreDownRefuses checks that a lockout whose store cannot be read refuses with 503 and never runs the handler.
func TestLockoutStoreDownRefuses(t *testing.T) {
	var ran atomic.Int32
	e := gin.New()
	e.Use(Lockout(LockoutConfig{
		Store: failingFailureStore{}, Window: time.Minute,
		Subjects: func(c *gin.Context) []Subject { return []Subject{{Key: "ip:" + c.ClientIP(), Max: 3}} },
	}))
	e.GET("/", func(c *gin.Context) { ran.Add(1); c.Status(http.StatusOK) })
	if rec := do(e, http.MethodGet, "/", "", nil); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("answered %d, want 503", rec.Code)
	}
	if ran.Load() != 0 {
		t.Fatal("handler ran although the lockout could not be checked")
	}
}

// TestLockoutCountsAfterTimeoutAndDisconnect checks a 401 still counts after a request timeout ended its context or the client hung up.
func TestLockoutCountsAfterTimeoutAndDisconnect(t *testing.T) {
	mr := miniredis.RunT(t)
	store := NewRedisFailureStore(redis.NewClient(&redis.Options{Addr: mr.Addr(), MaxRetries: -1}), "lock:")
	var storeErrs atomic.Int32
	e := gin.New()
	e.Use(Lockout(LockoutConfig{
		Store: store, Window: time.Minute,
		Subjects: func(c *gin.Context) []Subject { return []Subject{{Key: "key:" + c.GetHeader("X-Key"), Max: 2}} },
		OnError:  func(error) { storeErrs.Add(1) },
	}))
	e.Use(func(c *gin.Context) {
		ctx, cancel := context.WithTimeout(c.Request.Context(), time.Minute)
		defer cancel()
		c.Request = c.Request.WithContext(ctx)
		c.Next()
	})
	e.GET("/", func(c *gin.Context) {
		if hangUp, ok := c.Request.Context().Value(hangUpKey{}).(context.CancelFunc); ok {
			hangUp()
		}
		c.Status(http.StatusUnauthorized)
	})
	send := func(hangUp bool) int {
		ctx := context.Background()
		if hangUp {
			var cancel context.CancelFunc
			ctx, cancel = context.WithCancel(ctx)
			ctx = context.WithValue(ctx, hangUpKey{}, cancel)
		}
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/", nil)
		req.Header.Set("X-Key", "k1")
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		return rec.Code
	}
	if code := send(false); code != http.StatusUnauthorized {
		t.Fatalf("first failure answered %d", code)
	}
	if code := send(true); code != http.StatusUnauthorized {
		t.Fatalf("second failure answered %d", code)
	}
	if code := send(false); code != http.StatusTooManyRequests {
		t.Fatalf("after two failures answered %d, want 429; store errors %d", code, storeErrs.Load())
	}
}

// hangUpKey is the context key under which the lockout test hands the handler a way to hang up the client.
type hangUpKey struct{}
