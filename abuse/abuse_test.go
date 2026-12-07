// Checks the shield without a database: failed sign-ins lock out the API key named in the token and then the
// address, strict limits keep their own allowances by address and by caller, and switched-off protections let all through.

package abuse

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// init puts Gin into test mode so tests do not print debug output.
func init() {
	gin.SetMode(gin.TestMode)
}

// call sends one request with an optional bearer token and returns the status.
func call(e http.Handler, path, token string) int {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	return rec.Code
}

// TestLockoutByKeyThenAddress checks that bad tokens for one key lock that key, and enough failures lock the address.
func TestLockoutByKeyThenAddress(t *testing.T) {
	s := New(Config{Settings: Settings{IPFailures: 6, KeyFailures: 3}})
	e := gin.New()
	e.Use(s.Lockout())
	e.GET("/", func(c *gin.Context) { c.Status(http.StatusUnauthorized) })
	for range 3 {
		require.Equal(t, http.StatusUnauthorized, call(e, "/", "uf_sk_live_a.wrong"))
	}
	require.Equal(t, http.StatusTooManyRequests, call(e, "/", "uf_sk_live_a.right"))
	for range 3 {
		require.Equal(t, http.StatusUnauthorized, call(e, "/", "uf_sk_live_b.wrong"))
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
