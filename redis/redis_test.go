package redis

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
)

// profile is a small sample value used to test saving and loading JSON.
type profile struct {
	Name string `json:"name"`
	Age  int    `json:"age"`
}

// newTestClient starts a fake Redis server and returns a client connected to it.
func newTestClient(t *testing.T) (*Client, *miniredis.Miniredis) {
	t.Helper()
	mr := miniredis.RunT(t)
	c, err := New(t.Context(), Config{Addrs: []string{mr.Addr()}, Namespace: "svc"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c, mr
}

// TestEndToEnd walks the main cache flow: miss on an empty key, save, load back, then delete.
func TestEndToEnd(t *testing.T) {
	t.Parallel()
	c, mr := newTestClient(t)
	want := profile{Name: "ada", Age: 36}
	t.Run("get on empty misses", func(t *testing.T) {
		if _, found, err := Get[profile](t.Context(), c, "user:1"); err != nil || found {
			t.Fatalf("Get on empty: found=%v err=%v", found, err)
		}
	})
	t.Run("set stores under namespace with ttl", func(t *testing.T) {
		if err := Set(t.Context(), c, "user:1", want, time.Minute); err != nil {
			t.Fatalf("Set: %v", err)
		}
		if !mr.Exists("svc:user:1") {
			t.Fatal("key not namespaced")
		}
		if ttl := mr.TTL("svc:user:1"); ttl != time.Minute {
			t.Fatalf("ttl = %s", ttl)
		}
	})
	t.Run("get returns saved value", func(t *testing.T) {
		got, found, err := Get[profile](t.Context(), c, "user:1")
		if err != nil || !found || got != want {
			t.Fatalf("Get = %+v found=%v err=%v", got, found, err)
		}
	})
	t.Run("delete removes only given keys", func(t *testing.T) {
		ctx := t.Context()
		for _, k := range []string{"a", "b", "c"} {
			if err := Set(ctx, c, k, 1, 0); err != nil {
				t.Fatal(err)
			}
		}
		if err := c.Delete(ctx); err != nil {
			t.Fatalf("Delete with no keys: %v", err)
		}
		if err := c.Delete(ctx, "a", "b"); err != nil {
			t.Fatalf("Delete: %v", err)
		}
		if mr.Exists("svc:a") || mr.Exists("svc:b") || !mr.Exists("svc:c") {
			t.Fatalf("keys after delete: %v", mr.Keys())
		}
	})
}

// TestNew checks that New refuses a config without addresses or a namespace, and fails when the server cannot be reached.
func TestNew(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		cfg  Config
	}{
		{name: "no addrs", cfg: Config{Namespace: "svc"}},
		{name: "no namespace", cfg: Config{Addrs: []string{"127.0.0.1:1"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if _, err := New(t.Context(), tt.cfg); err == nil {
				t.Fatal("expected error")
			}
		})
	}
	t.Run("unreachable", func(t *testing.T) {
		t.Parallel()
		mr := miniredis.RunT(t)
		addr := mr.Addr()
		mr.Close()
		_, err := New(t.Context(), Config{Addrs: []string{addr}, Namespace: "svc", DialTimeout: 100 * time.Millisecond})
		if err == nil {
			t.Fatal("expected ping error")
		}
	})
}

// TestConfigStringRedactsPassword checks that printing the config never shows the password.
func TestConfigStringRedactsPassword(t *testing.T) {
	t.Parallel()
	cfg := Config{Addrs: []string{"a:1"}, Password: "hunter2", Namespace: "svc"}
	for _, s := range []string{cfg.String(), fmt.Sprintf("%v", cfg), fmt.Sprintf("%+v", cfg), fmt.Sprintf("%#v", cfg)} {
		if strings.Contains(s, "hunter2") {
			t.Fatalf("password leaked: %s", s)
		}
	}
}

// TestCacheSafety checks that bad stored data is reported, namespace deletes stay in bounds, and health reflects a lost server.
func TestCacheSafety(t *testing.T) {
	t.Parallel()
	t.Run("get decode error", func(t *testing.T) {
		t.Parallel()
		c, mr := newTestClient(t)
		if err := mr.Set("svc:bad", "not-json"); err != nil {
			t.Fatal(err)
		}
		if _, _, err := Get[profile](t.Context(), c, "bad"); err == nil {
			t.Fatal("expected decode error")
		}
	})
	t.Run("delete namespace", func(t *testing.T) {
		t.Parallel()
		c, mr := newTestClient(t)
		ctx := t.Context()
		for i := range 1200 {
			if err := mr.Set(fmt.Sprintf("svc:users:%d", i), "x"); err != nil {
				t.Fatal(err)
			}
		}
		for _, k := range []string{"svc:orders:1", "other:users:1", "svc:users*literal"} {
			if err := mr.Set(k, "x"); err != nil {
				t.Fatal(err)
			}
		}
		if err := c.DeleteNamespace(ctx, "users:"); err != nil {
			t.Fatalf("DeleteNamespace: %v", err)
		}
		keys := mr.Keys()
		want := []string{"other:users:1", "svc:orders:1", "svc:users*literal"}
		if strings.Join(keys, ",") != strings.Join(want, ",") {
			t.Fatalf("remaining keys = %v", keys)
		}
		if err := c.DeleteNamespace(ctx, "users*"); err != nil {
			t.Fatalf("DeleteNamespace glob: %v", err)
		}
		if !mr.Exists("svc:orders:1") || mr.Exists("svc:users*literal") {
			t.Fatalf("glob characters not escaped: %v", mr.Keys())
		}
	})
	t.Run("health fails after server close", func(t *testing.T) {
		t.Parallel()
		c, mr := newTestClient(t)
		if err := c.Health(t.Context()); err != nil {
			t.Fatalf("Health: %v", err)
		}
		mr.Close()
		if err := c.Health(t.Context()); err == nil {
			t.Fatal("expected health error after server close")
		}
	})
}

// TestRemember checks that Remember caches a loaded value, does not cache failures, and loads only once under concurrent callers.
func TestRemember(t *testing.T) {
	t.Parallel()
	t.Run("caches value", func(t *testing.T) {
		t.Parallel()
		c, _ := newTestClient(t)
		ctx := t.Context()
		var calls atomic.Int32
		load := func(context.Context) (profile, error) {
			calls.Add(1)
			return profile{Name: "ada"}, nil
		}
		for range 3 {
			got, err := Remember(ctx, c, "p", time.Minute, load)
			if err != nil || got.Name != "ada" {
				t.Fatalf("Remember = %+v, %v", got, err)
			}
		}
		if n := calls.Load(); n != 1 {
			t.Fatalf("loader called %d times", n)
		}
	})
	t.Run("loader error not cached", func(t *testing.T) {
		t.Parallel()
		c, mr := newTestClient(t)
		boom := errors.New("boom")
		_, err := Remember(t.Context(), c, "p", time.Minute, func(context.Context) (int, error) { return 0, boom })
		if !errors.Is(err, boom) {
			t.Fatalf("err = %v", err)
		}
		if mr.Exists("svc:p") {
			t.Fatal("error result was cached")
		}
	})
	t.Run("singleflight", func(t *testing.T) {
		t.Parallel()
		c, _ := newTestClient(t)
		ctx := t.Context()
		var calls atomic.Int32
		release := make(chan struct{})
		load := func(context.Context) (int, error) {
			calls.Add(1)
			<-release
			return 42, nil
		}

		const callers = 20
		var wg sync.WaitGroup
		results := make([]int, callers)
		errs := make([]error, callers)
		for i := range callers {
			wg.Go(func() {
				results[i], errs[i] = Remember(ctx, c, "hot", time.Minute, load)
			})
		}
		for calls.Load() == 0 {
			time.Sleep(time.Millisecond)
		}
		time.Sleep(50 * time.Millisecond)
		close(release)
		wg.Wait()

		if n := calls.Load(); n != 1 {
			t.Fatalf("loader called %d times", n)
		}
		for i := range callers {
			if errs[i] != nil || results[i] != 42 {
				t.Fatalf("caller %d: %d, %v", i, results[i], errs[i])
			}
		}
	})
}

// TestSubscribe checks that published messages arrive and that the channel closes on stop or context cancel.
func TestSubscribe(t *testing.T) {
	t.Parallel()
	t.Run("receives and stops", func(t *testing.T) {
		t.Parallel()
		c, mr := newTestClient(t)
		ctx := t.Context()
		messages, stop, err := c.Subscribe(ctx, "events")
		if err != nil {
			t.Fatalf("Subscribe: %v", err)
		}
		mr.Publish("events", "hello")
		select {
		case msg := <-messages:
			if string(msg) != "hello" {
				t.Fatalf("msg = %q", msg)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("no message")
		}
		if err := stop(); err != nil {
			t.Fatalf("stop: %v", err)
		}
		if err := stop(); err != nil {
			t.Fatalf("second stop: %v", err)
		}
		select {
		case _, ok := <-messages:
			if ok {
				t.Fatal("channel still open")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("channel not closed after stop")
		}
	})
	t.Run("closes on context cancel", func(t *testing.T) {
		t.Parallel()
		c, _ := newTestClient(t)
		ctx, cancel := context.WithCancel(t.Context())
		messages, _, err := c.Subscribe(ctx, "events")
		if err != nil {
			t.Fatalf("Subscribe: %v", err)
		}
		cancel()
		select {
		case _, ok := <-messages:
			if ok {
				t.Fatal("unexpected message")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("channel not closed after cancel")
		}
	})
}

// TestBusinessEnv checks the new names are read as they are, an old name alone is copied with a warning naming both,
// the same value under both names passes, and two different values are refused.
func TestBusinessEnv(t *testing.T) {
	names := []string{"ADDRS", "DB"}

	out, warnings, err := BusinessEnv(map[string]string{"REDIS_BUSINESS_ADDRS": "new:6379"}, names)
	if err != nil || len(warnings) != 0 || out["REDIS_BUSINESS_ADDRS"] != "new:6379" {
		t.Fatalf("new name: out=%v warnings=%v err=%v", out, warnings, err)
	}

	in := map[string]string{"REDIS_ADDRS": "old:6379"}
	out, warnings, err = BusinessEnv(in, names)
	if err != nil || out["REDIS_BUSINESS_ADDRS"] != "old:6379" {
		t.Fatalf("old name: out=%v err=%v", out, err)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "REDIS_ADDRS") || !strings.Contains(warnings[0], "REDIS_BUSINESS_ADDRS") {
		t.Fatalf("old name warnings = %v, want one naming both", warnings)
	}
	if _, changed := in["REDIS_BUSINESS_ADDRS"]; changed {
		t.Fatal("the caller's map was changed")
	}

	_, warnings, err = BusinessEnv(map[string]string{"REDIS_DB": "1", "REDIS_BUSINESS_DB": "1"}, names)
	if err != nil || len(warnings) != 0 {
		t.Fatalf("same value: warnings=%v err=%v", warnings, err)
	}

	_, _, err = BusinessEnv(map[string]string{"REDIS_DB": "1", "REDIS_BUSINESS_DB": "2"}, names)
	if err == nil || !strings.Contains(err.Error(), "REDIS_DB") || !strings.Contains(err.Error(), "REDIS_BUSINESS_DB") {
		t.Fatalf("conflict err = %v, want one naming both", err)
	}
}
