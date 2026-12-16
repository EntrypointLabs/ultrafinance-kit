// Checks the shield without a database: confirmed wrong secrets lock out the API key named in the token, and failures
// lock the address, strict limits keep their own allowances by address and by caller, and switched-off protections let all through.

package abuse

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/EntrypointLabs/ultrafinance-kit/middleware"
)

// init puts Gin into test mode so tests do not print debug output.
func init() {
	gin.SetMode(gin.TestMode)
}

// call sends one request with an optional bearer token and extra header name and value pairs, and returns the status.
func call(e http.Handler, path, token string, extra ...string) int {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for i := 0; i+1 < len(extra); i += 2 {
		req.Header.Set(extra[i], extra[i+1])
	}
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	return rec.Code
}

// TestLockoutByKeyThenAddress checks confirmed wrong secrets lock a key, unconfirmed ones such as a publishable key's never do, and enough failures lock the address.
func TestLockoutByKeyThenAddress(t *testing.T) {
	s := New(Config{Settings: Settings{IPFailures: 8, KeyFailures: 2}})
	e := gin.New()
	e.Use(s.Lockout())
	e.GET("/", func(c *gin.Context) {
		if c.GetHeader("X-Good") != "" {
			c.Status(http.StatusOK)
			return
		}
		if strings.HasSuffix(c.GetHeader("Authorization"), ".wrong") {
			middleware.ConfirmFailure(c.Request.Context())
		}
		c.Status(http.StatusUnauthorized)
	})
	for range 2 {
		require.Equal(t, http.StatusUnauthorized, call(e, "/", "uf_sk_live_a.wrong"))
	}
	require.Equal(t, http.StatusTooManyRequests, call(e, "/", "uf_sk_live_a.right"))
	for range 3 {
		require.Equal(t, http.StatusUnauthorized, call(e, "/", "uf_pk_live_p"))
	}
	require.Equal(t, http.StatusOK, call(e, "/", "uf_pk_live_p", "X-Good", "1"), "unconfirmed failures never lock a publishable key")
	for range 3 {
		require.Equal(t, http.StatusUnauthorized, call(e, "/", "uf_sk_live_b"))
	}
	require.Equal(t, http.StatusTooManyRequests, call(e, "/", "ufs_session"))
}

// TestStrictLimits checks that each sensitive route has its own allowance and that zero settings switch limits off.
func TestStrictLimits(t *testing.T) {
	s := New(Config{Settings: Settings{StrictRPS: 0.001, StrictBurst: 2}})
	e := gin.New()
	caller := func(c *gin.Context) string { return "user:" + c.GetHeader("X-User") }
	e.GET("/signin", append(s.Strict("signin", caller), func(c *gin.Context) { c.Status(http.StatusOK) })...)
	e.GET("/mfa", append(s.Strict("mfa", caller), func(c *gin.Context) { c.Status(http.StatusOK) })...)
	require.Equal(t, http.StatusOK, call(e, "/signin", ""))
	require.Equal(t, http.StatusOK, call(e, "/signin", ""))
	require.Equal(t, http.StatusTooManyRequests, call(e, "/signin", ""))
	require.Equal(t, http.StatusOK, call(e, "/mfa", ""))

	off := New(Config{})
	open := gin.New()
	open.Use(off.Lockout())
	open.GET("/", append(off.Strict("signin", caller), func(c *gin.Context) { c.Status(http.StatusUnauthorized) })...)
	for range 20 {
		require.Equal(t, http.StatusUnauthorized, call(open, "/", "uf_sk_live_a.x"))
	}
}
