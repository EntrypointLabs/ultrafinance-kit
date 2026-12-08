package apidocs

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/EntrypointLabs/ultrafinance-kit/brand"
)

const testSpec = `{"swagger":"2.0","info":{"title":"Test API","version":"1.0"},"paths":{}}`

// init puts Gin into test mode so tests do not print debug output.
func init() {
	gin.SetMode(gin.TestMode)
}

// newEngine returns an engine like the services use, with the docs registered under the given title and handlers.
func newEngine(title string, handlers ...gin.HandlerFunc) *gin.Engine {
	e := gin.New()
	e.RedirectTrailingSlash = false
	Register(e, title, testSpec, handlers...)
	return e
}

// get sends a fake GET request to the engine and returns the recorded response.
func get(e http.Handler, target string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
	return rec
}

// TestPage checks the reference page is HTML with the escaped title and the bundled script.
func TestPage(t *testing.T) {
	t.Parallel()
	e := newEngine(`Ultra <Finance> & "Co"`)
	for _, target := range []string{"/docs", "/docs/"} {
		t.Run(target, func(t *testing.T) {
			t.Parallel()
			rec := get(e, target)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
			}
			if got := rec.Header().Get("Content-Type"); got != "text/html; charset=utf-8" {
				t.Errorf("Content-Type = %q", got)
			}
			body := rec.Body.String()
			if !strings.Contains(body, "<title>Ultra &lt;Finance&gt; &amp; &#34;Co&#34;</title>") {
				t.Errorf("escaped title missing from %q", body)
			}
			if strings.Contains(body, "<Finance>") {
				t.Errorf("raw title leaked into page")
			}
			if !strings.Contains(body, `src="`+scriptPath+`"`) {
				t.Errorf("script path missing from page")
			}
			if !strings.Contains(body, "url: '"+specPath+"'") {
				t.Errorf("spec url missing from page")
			}
		})
	}
}

// TestSpec checks the raw spec is returned unchanged as uncached JSON.
func TestSpec(t *testing.T) {
	t.Parallel()
	rec := get(newEngine("API"), "/docs/openapi.json")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	if got := rec.Body.String(); got != testSpec {
		t.Errorf("body = %q, want %q", got, testSpec)
	}
	if got := rec.Header().Get("Content-Type"); got != "application/json; charset=utf-8" {
		t.Errorf("Content-Type = %q", got)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}
}

// TestAsset checks the bundled Scalar script is served with a public cache header.
func TestAsset(t *testing.T) {
	t.Parallel()
	want, err := assets.ReadFile("assets/" + scalarScript)
	if err != nil {
		t.Fatalf("read embedded script: %v", err)
	}
	rec := get(newEngine("API"), scriptPath)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	if rec.Body.Len() != len(want) {
		t.Errorf("body length = %d, want %d", rec.Body.Len(), len(want))
	}
	if got := rec.Header().Get("Content-Type"); !strings.Contains(got, "javascript") {
		t.Errorf("Content-Type = %q, want javascript", got)
	}
	if got := rec.Header().Get("Cache-Control"); got != "public, max-age=3600" {
		t.Errorf("Cache-Control = %q", got)
	}
}

// TestUnknownAsset checks that files outside the embedded bundle are not served.
func TestUnknownAsset(t *testing.T) {
	t.Parallel()
	e := newEngine("API")
	tests := []struct {
		name   string
		target string
	}{
		{name: "missing file", target: "/docs/assets/missing.js"},
		{name: "directory", target: "/docs/assets/"},
		{name: "path traversal", target: "/docs/assets/../apidocs.go"},
		{name: "encoded traversal", target: "/docs/assets/..%2fapidocs.go"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if rec := get(e, tt.target); rec.Code != http.StatusNotFound {
				t.Errorf("status = %d, want %d", rec.Code, http.StatusNotFound)
			}
		})
	}
}

// TestExtraHandlers checks the caller's handlers run before every docs route.
func TestExtraHandlers(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	e := newEngine("API", func(c *gin.Context) {
		calls.Add(1)
		c.Header("X-Extra", "yes")
		c.Next()
	})
	targets := []string{"/docs", "/docs/", "/docs/openapi.json", scriptPath}
	for _, target := range targets {
		if got := get(e, target).Header().Get("X-Extra"); got != "yes" {
			t.Errorf("%s: X-Extra = %q, want yes", target, got)
		}
	}
	if got := int(calls.Load()); got != len(targets) {
		t.Errorf("calls = %d, want %d", got, len(targets))
	}
}

// TestExtraHandlersCanAbort checks a handler that stops the request keeps the docs from being served.
func TestExtraHandlersCanAbort(t *testing.T) {
	t.Parallel()
	e := newEngine("API", func(c *gin.Context) {
		c.AbortWithStatus(http.StatusTooManyRequests)
	})
	if rec := get(e, "/docs/openapi.json"); rec.Code != http.StatusTooManyRequests {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusTooManyRequests)
	}
}

// TestFavicon checks the reference page links the UltraFinance favicon and the favicon is served as SVG.
func TestFavicon(t *testing.T) {
	e := newEngine("Test API")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/docs", nil))
	if !strings.Contains(rec.Body.String(), `<link rel="icon" href="/docs/favicon.svg"`) {
		t.Errorf("page does not link the favicon: %s", rec.Body.String())
	}
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/docs/favicon.svg", nil))
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "image/svg+xml" || !strings.Contains(rec.Body.String(), brand.MarkShapes) {
		t.Errorf("favicon: %d %q %s", rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
	}
}
