// Checks the rules that need no database: secret and expiry checks, publishable keys by origin or bundle id,
// app and key address and website lists, refusal answers, which app statuses accept live and test keys, reading a request
// and revocation marks on Redis.

package apikey

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	goredis "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

// TestCheck checks a secret key's secret, expiry and addresses, and a publishable key's origin and bundle id.
func TestCheck(t *testing.T) {
	now := time.Now()
	past := now.Add(-time.Minute)
	key := Row{Kind: KindSecret, SecretHash: HashSecret("s3cret")}
	require.NoError(t, Check(key, Request{IP: "192.0.2.1"}, "s3cret", now))
	require.ErrorIs(t, Check(key, Request{}, "wrong", now), ErrDenied)
	require.ErrorIs(t, Check(key, Request{}, "wrong", now), errWrongSecret, "a wrong secret counts against the key")
	require.ErrorIs(t, Check(key, Request{}, "", now), ErrDenied)
	expired := key
	expired.ExpiresAt = &past
	require.ErrorIs(t, Check(expired, Request{}, "s3cret", now), ErrDenied)
	require.NotErrorIs(t, Check(expired, Request{}, "wrong", now), errWrongSecret, "an expired key is refused before its secret is read")
	fenced := key
	fenced.AllowedIPs = []string{"10.0.0.0/8"}
	require.ErrorIs(t, Check(fenced, Request{IP: "192.0.2.1"}, "s3cret", now), ErrIPNotAllowed)
	require.NoError(t, Check(fenced, Request{IP: "10.1.2.3"}, "s3cret", now))

	pub := Row{Kind: KindPublishable, AllowedOrigins: []string{"https://shop.example"}, AllowedBundleIDs: []string{"com.shop"}}
	require.NoError(t, Check(pub, Request{Origin: "https://shop.example"}, "", now))
	require.NoError(t, Check(pub, Request{BundleID: "com.shop"}, "", now))
	require.ErrorIs(t, Check(pub, Request{BundleID: "com.other"}, "", now), ErrDenied)
	require.ErrorIs(t, Check(pub, Request{Origin: "https://evil.example"}, "", now), ErrOriginNotAllowed)
	require.ErrorIs(t, Check(pub, Request{Origin: "https://shop.example"}, "secret", now), ErrDenied)
	for _, req := range []Request{{Origin: "https://evil.example"}, {BundleID: "com.other"}, {Origin: "https://shop.example"}} {
		require.NotErrorIs(t, Check(pub, req, "secret", now), errWrongSecret, "a publishable key never counts against its key id")
	}
}

// TestAppAccessLists checks that the app's lists and the key's lists must both pass, so a key only narrows its app.
func TestAppAccessLists(t *testing.T) {
	now := time.Now()
	key := Row{Kind: KindSecret, SecretHash: HashSecret("s3cret"), AppAllowedIPs: []string{"10.0.0.0/8"}}
	require.NoError(t, Check(key, Request{IP: "10.9.9.9"}, "s3cret", now))
	require.ErrorIs(t, Check(key, Request{IP: "192.0.2.1"}, "s3cret", now), ErrIPNotAllowed)
	require.ErrorIs(t, Check(key, Request{IP: "not-an-ip"}, "s3cret", now), ErrIPNotAllowed)
	narrowed := key
	narrowed.AllowedIPs = []string{"10.1.0.0/16"}
	require.NoError(t, Check(narrowed, Request{IP: "10.1.2.3"}, "s3cret", now))
	require.ErrorIs(t, Check(narrowed, Request{IP: "10.2.0.1"}, "s3cret", now), ErrIPNotAllowed)
	wider := key
	wider.AllowedIPs = []string{"192.0.2.0/24"}
	require.ErrorIs(t, Check(wider, Request{IP: "192.0.2.1"}, "s3cret", now), ErrIPNotAllowed)
	agent := Row{Kind: KindAgent, SecretHash: HashSecret("s3cret"), AppAllowedIPs: []string{"10.0.0.0/8"}}
	require.ErrorIs(t, Check(agent, Request{IP: "192.0.2.1"}, "s3cret", now), ErrIPNotAllowed)
	wrongSecret := key
	require.ErrorIs(t, Check(wrongSecret, Request{IP: "192.0.2.1"}, "nope", now), ErrDenied)

	pub := Row{
		Kind: KindPublishable, AllowedOrigins: []string{"https://shop.example", "https://old.example"},
		AllowedBundleIDs: []string{"com.shop"}, AppAllowedOrigins: []string{"https://shop.example"},
	}
	require.NoError(t, Check(pub, Request{Origin: "https://shop.example"}, "", now))
	require.ErrorIs(t, Check(pub, Request{Origin: "https://old.example"}, "", now), ErrOriginNotAllowed)
	require.NoError(t, Check(pub, Request{BundleID: "com.shop"}, "", now))
}

// TestRefusal checks the answer and reason given for each refusal.
func TestRefusal(t *testing.T) {
	require.Equal(t, http.StatusUnauthorized, Refusal(ErrDenied).Status)
	require.Equal(t, CodeIPNotAllowed, Refusal(ErrIPNotAllowed).Code)
	require.Equal(t, http.StatusForbidden, Refusal(ErrIPNotAllowed).Status)
	require.Equal(t, CodeOriginNotAllowed, Refusal(fmt.Errorf("wrapped: %w", ErrOriginNotAllowed)).Code)
	require.Nil(t, Refusal(errors.New("database down")))
	reason, ok := AccessReason(ErrIPNotAllowed)
	require.True(t, ok)
	require.Equal(t, CodeIPNotAllowed, reason)
	_, ok = AccessReason(ErrDenied)
	require.False(t, ok)
}

// TestNetworkWithin checks that a key network must sit inside one of the app's networks.
func TestNetworkWithin(t *testing.T) {
	app := []string{"10.0.0.0/8", "2001:db8::/32"}
	require.True(t, NetworkWithin("10.1.0.0/16", app))
	require.True(t, NetworkWithin("10.0.0.0/8", app))
	require.True(t, NetworkWithin("2001:db8:1::/48", app))
	require.False(t, NetworkWithin("0.0.0.0/0", app))
	require.False(t, NetworkWithin("192.0.2.0/24", app))
	require.False(t, NetworkWithin("garbage", app))
	require.True(t, NetworkWithin("192.0.2.0/24", nil))
}

// TestAppServes checks that live keys need a live app and test keys also work on a draft app.
func TestAppServes(t *testing.T) {
	require.True(t, AppServes("live", "uf_sk_live_abcdefghijklmnop"))
	require.True(t, AppServes("draft", "uf_sk_test_abcdefghijklmnop"))
	require.False(t, AppServes("draft", "uf_sk_live_abcdefghijklmnop"))
	require.False(t, AppServes("suspended", "uf_sk_test_abcdefghijklmnop"))
}

// TestModeAndRequireLive checks a key id's mode is read from its third part and only a live key may write.
func TestModeAndRequireLive(t *testing.T) {
	require.Equal(t, "live", Mode("uf_sk_live_abcdefghijklmnop"))
	require.Equal(t, "test", Mode("uf_ak_test_abcdefghijklmnop"))
	require.Empty(t, Mode("uf_sk_live"))
	require.Nil(t, RequireLive("uf_sk_live_abcdefghijklmnop"))
	for _, keyID := range []string{"uf_sk_test_abcdefghijklmnop", "uf_sk_live", "", "uf_sk_other_abc"} {
		he := RequireLive(keyID)
		require.NotNil(t, he, keyID)
		require.Equal(t, http.StatusForbidden, he.Status)
		require.Equal(t, CodeTestKeyReadOnly, he.Code)
	}
}

// TestFromHTTP checks the token, origin, bundle id and address are read from a request.
func TestFromHTTP(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)
	_, ok := FromHTTP(r, "1.2.3.4")
	require.False(t, ok)
	r.Header.Set("Authorization", "Bearer uf_sk_test_x.y")
	r.Header.Set("Origin", "https://a.example")
	r.Header.Set(BundleIDHeader, "com.a")
	req, ok := FromHTTP(r, "1.2.3.4")
	require.True(t, ok)
	require.Equal(t, Request{Token: "uf_sk_test_x.y", Origin: "https://a.example", BundleID: "com.a", IP: "1.2.3.4"}, req)
}

// TestScopeLists checks every scope is listed once and publishable keys may hold markets:read alone.
func TestScopeLists(t *testing.T) {
	seen := map[string]bool{}
	for _, scope := range Scopes {
		require.False(t, seen[scope], scope)
		seen[scope] = true
	}
	for _, scope := range []string{ScopeMarketsWrite, ScopeAppsRead, ScopeAppsWrite, ScopeWebhooksRead, ScopeWebhooksWrite, ScopeAgentsRead, ScopeAgentsWrite, ScopeLogsRead, ScopeAuditRead} {
		require.True(t, seen[scope], scope)
		require.NotContains(t, ReadScopes, scope)
	}
	for _, scope := range ReadScopes {
		require.True(t, seen[scope], scope)
		require.True(t, strings.HasSuffix(scope, ":read"), scope)
	}
	require.Equal(t, []string{ScopeMarketsRead}, ReadScopes)
}

// TestHasScope checks scope lookup on a key, and that a publishable key holds markets:read alone even when an older key lists more.
func TestHasScope(t *testing.T) {
	require.True(t, HasScope(Row{Scopes: []string{ScopeTreasuryRead}}, ScopeTreasuryRead))
	require.False(t, HasScope(Row{}, ScopeTreasuryRead))
	old := Row{Kind: KindPublishable, Scopes: []string{ScopeCustomersRead, ScopeCopyRead, ScopeMarketsRead}}
	require.True(t, HasScope(old, ScopeMarketsRead))
	require.False(t, HasScope(old, ScopeCustomersRead))
	require.False(t, HasScope(old, ScopeCopyRead))
}

// TestAllowsChannel checks an agent key limited to one channel is refused on the other and every other key passes on both.
func TestAllowsChannel(t *testing.T) {
	require.True(t, Row{}.AllowsChannel(true))
	require.True(t, Row{AgentAccess: AgentAccessBoth}.AllowsChannel(false))
	require.True(t, Row{AgentAccess: AgentAccessAPI}.AllowsChannel(false))
	require.False(t, Row{AgentAccess: AgentAccessAPI}.AllowsChannel(true))
	require.True(t, Row{AgentAccess: AgentAccessMCP}.AllowsChannel(true))
	require.False(t, Row{AgentAccess: AgentAccessMCP}.AllowsChannel(false))
	require.Equal(t, CodeAgentExpired, Refusal(ErrAgentExpired).Code)
}

// TestRevocations checks a marked key reads as revoked until its mark expires, other keys do not, and a lost Redis is an error.
func TestRevocations(t *testing.T) {
	ctx := context.Background()
	mr := miniredis.RunT(t)
	rdb := goredis.NewClient(&goredis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	r := NewRevocations(rdb)
	require.NoError(t, r.MarkRevoked(ctx))
	require.NoError(t, r.MarkRevoked(ctx, "uf_sk_live_a", "uf_sk_live_b"))
	require.NoError(t, r.MarkRevoked(ctx, "uf_sk_live_a"), "marking again is harmless")
	for _, id := range []string{"uf_sk_live_a", "uf_sk_live_b"} {
		revoked, err := r.Revoked(ctx, id)
		require.NoError(t, err)
		require.True(t, revoked, id)
	}
	revoked, err := r.Revoked(ctx, "uf_sk_live_c")
	require.NoError(t, err)
	require.False(t, revoked)
	mr.FastForward(RevokedTTL)
	revoked, err = r.Revoked(ctx, "uf_sk_live_a")
	require.NoError(t, err)
	require.False(t, revoked, "the mark expires")
	mr.Close()
	_, err = r.Revoked(ctx, "uf_sk_live_a")
	require.Error(t, err)
	require.Error(t, r.MarkRevoked(ctx, "uf_sk_live_a"))
}
