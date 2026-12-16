// Tests for the watchdog: settings are read and checked, and a service that goes down, recovers, degrades or flaps
// raises exactly the notices staff need, checked against a fake service and a closed port.

package main

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	"github.com/EntrypointLabs/ultrafinance-kit/notify"
)

// recorder keeps every notice it is given.
type recorder struct {
	mu      sync.Mutex
	notices []notify.Notice
}

// Notify keeps the notice.
func (r *recorder) Notify(_ context.Context, n notify.Notice) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.notices = append(r.notices, n)
}

// titles lists the titles kept so far.
func (r *recorder) titles() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, 0, len(r.notices))
	for _, n := range r.notices {
		out = append(out, string(n.Severity)+" "+n.Title)
	}
	return out
}

// TestLoadSettings reads targets and limits and refuses bad ones.
func TestLoadSettings(t *testing.T) {
	env := map[string]string{
		"WATCHDOG_HTTP_TARGETS": "wallet=http://localhost:8082/readyz, routing=http://localhost:8080/healthz",
		"WATCHDOG_TCP_TARGETS":  "postgres-business=postgres-business:5432",
		"WATCHDOG_INTERVAL":     "10s",
		"WATCHDOG_FAIL_AFTER":   "2",
	}
	cfg, err := loadSettings(func(k string) string { return env[k] })
	require.NoError(t, err)
	require.Len(t, cfg.targets, 3)
	require.Equal(t, "postgres-business:5432", cfg.targets[2].addr)
	require.Equal(t, 10*time.Second, cfg.interval)
	require.Equal(t, 2, cfg.failAfter)
	require.Equal(t, defaultFlapAfter, cfg.flapAfter)

	for _, bad := range []map[string]string{
		{},
		{"WATCHDOG_HTTP_TARGETS": "wallet=localhost:8082"},
		{"WATCHDOG_TCP_TARGETS": "redis"},
		{"WATCHDOG_TCP_TARGETS": "redis=redis:6379", "WATCHDOG_INTERVAL": "-1s"},
		{"WATCHDOG_TCP_TARGETS": "redis=redis:6379", "WATCHDOG_FAIL_AFTER": "0"},
	} {
		_, err := loadSettings(func(k string) string { return bad[k] })
		require.Error(t, err, bad)
	}
}

// TestWatchRaisesNotices takes a fake service down, back up, into degraded and out again, and a closed port down.
func TestWatchRaisesNotices(t *testing.T) {
	var status atomic.Value
	status.Store("ok")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		switch status.Load() {
		case "down":
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			_, _ = w.Write([]byte(`{"status":"` + status.Load().(string) + `"}`))
		}
	}))
	defer srv.Close()
	closed, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := closed.Addr().String()
	require.NoError(t, closed.Close())

	rec := &recorder{}
	cfg := settings{
		targets:  []target{{name: "wallet", url: srv.URL}, {name: "redis-business", addr: addr}},
		interval: time.Second, timeout: time.Second, failAfter: 2, flapAfter: 100, flapWindow: time.Hour,
	}
	w := newWatch(cfg, rec, zaptest.NewLogger(t))
	ctx := context.Background()
	rounds := func(n int) {
		for range n {
			require.NoError(t, w.round(ctx))
		}
	}
	rounds(1)
	status.Store("down")
	rounds(3)
	status.Store("ok")
	rounds(1)
	status.Store("degraded")
	rounds(2)
	status.Store("ok")
	rounds(1)
	require.ElementsMatch(t, []string{
		"critical redis-business is down",
		"critical wallet is down",
		"critical wallet recovered",
		"warning wallet is degraded",
		"warning wallet is no longer degraded",
	}, rec.titles())
}

// TestWatchFlapping warns once about a target that fails on and off without staying down.
func TestWatchFlapping(t *testing.T) {
	rec := &recorder{}
	cfg := settings{interval: time.Second, timeout: time.Second, failAfter: 3, flapAfter: 3, flapWindow: time.Hour}
	w := newWatch(cfg, rec, zaptest.NewLogger(t))
	tgt := target{name: "vendoring", url: "http://localhost/readyz"}
	for range 4 {
		w.record(context.Background(), tgt, result{err: context.DeadlineExceeded})
		w.record(context.Background(), tgt, result{})
	}
	require.Equal(t, []string{"warning vendoring keeps failing checks"}, rec.titles())
}
