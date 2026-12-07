package upstream

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeUpstream is a test server that records hits, the last body and the last address.
type fakeUpstream struct {
	*httptest.Server
	hits     atomic.Int32
	status   atomic.Int32
	lastBody atomic.Pointer[string]
	lastURI  atomic.Pointer[string]
}

// newUpstream starts a fake upstream that replies with the given status.
func newUpstream(t *testing.T, status int) *fakeUpstream {
	t.Helper()
	u := &fakeUpstream{}
	u.status.Store(int32(status))
	u.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
		}
		text := string(body)
		u.lastBody.Store(&text)
		uri := r.URL.RequestURI()
		u.lastURI.Store(&uri)
		u.hits.Add(1)
		w.WriteHeader(int(u.status.Load()))
	}))
	t.Cleanup(u.Close)
	return u
}

// downURL returns a local address with nothing listening on it.
func downURL(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatalf("close listener: %v", err)
	}
	return "http://" + addr
}

// newClient builds an HTTP client with the failover transport over the given addresses.
func newClient(t *testing.T, primary string, defaults []string, opts ...Option) (*http.Client, *transport) {
	t.Helper()
	eps, err := NewEndpoints(primary, defaults...)
	if err != nil {
		t.Fatalf("new endpoints: %v", err)
	}
	rt := Transport(eps, &http.Transport{}, opts...)
	return &http.Client{Transport: rt}, rt.(*transport)
}

// do sends the request and closes the reply body when the test ends.
func do(t *testing.T, client *http.Client, req *http.Request) (*http.Response, error) {
	t.Helper()
	resp, err := client.Do(req)
	if resp != nil {
		t.Cleanup(func() { _ = resp.Body.Close() })
	}
	return resp, err
}

// mustRequest builds a request with an optional body or fails the test.
func mustRequest(t *testing.T, ctx context.Context, method, url, body string) *http.Request {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, reader)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	return req
}

// assertStatus fails the test unless the request worked with the wanted status.
func assertStatus(t *testing.T, resp *http.Response, err error, want int) {
	t.Helper()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resp.StatusCode != want {
		t.Fatalf("status = %d, want %d", resp.StatusCode, want)
	}
}

// assertHits fails the test unless the fake upstream was hit the wanted number of times.
func assertHits(t *testing.T, u *fakeUpstream, want int32) {
	t.Helper()
	if got := u.hits.Load(); got != want {
		t.Fatalf("hits = %d, want %d", got, want)
	}
}

// hangingServer starts a test server that reads the request and never replies.
func hangingServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			t.Errorf("read body: %v", err)
		}
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestFailover checks requests move to a backup address only when it is safe and never send a write twice.
func TestFailover(t *testing.T) {
	t.Run("primary down uses fallback", func(t *testing.T) {
		t.Parallel()
		primary := downURL(t)
		fallback := newUpstream(t, http.StatusOK)
		client, _ := newClient(t, primary, []string{fallback.URL})

		resp, err := do(t, client, mustRequest(t, t.Context(), http.MethodGet, primary+"/v1/ping", ""))

		assertStatus(t, resp, err, http.StatusOK)
		assertHits(t, fallback, 1)
	})

	t.Run("primary unset uses default", func(t *testing.T) {
		t.Parallel()
		def := newUpstream(t, http.StatusOK)

		eps, err := NewEndpoints("", def.URL)
		if err != nil {
			t.Fatalf("new endpoints: %v", err)
		}
		if eps.Primary != def.URL || len(eps.Fallbacks) != 0 {
			t.Fatalf("endpoints = %+v, want primary %s", eps, def.URL)
		}
		client := &http.Client{Transport: Transport(eps, nil)}

		resp, err := do(t, client, mustRequest(t, t.Context(), http.MethodGet, eps.Primary+"/", ""))

		assertStatus(t, resp, err, http.StatusOK)
		assertHits(t, def, 1)
	})

	t.Run("post connection refused fails over", func(t *testing.T) {
		t.Parallel()
		primary := downURL(t)
		fallback := newUpstream(t, http.StatusCreated)
		client, _ := newClient(t, primary, []string{fallback.URL})

		resp, err := do(t, client, mustRequest(t, t.Context(), http.MethodPost, primary+"/orders", `{"id":1}`))

		assertStatus(t, resp, err, http.StatusCreated)
		assertHits(t, fallback, 1)
		if got := *fallback.lastBody.Load(); got != `{"id":1}` {
			t.Fatalf("fallback body = %q", got)
		}
	})

	t.Run("post written then unavailable does not fail over", func(t *testing.T) {
		t.Parallel()
		primary := newUpstream(t, http.StatusServiceUnavailable)
		fallback := newUpstream(t, http.StatusOK)
		client, _ := newClient(t, primary.URL, []string{fallback.URL})

		resp, err := do(t, client, mustRequest(t, t.Context(), http.MethodPost, primary.URL+"/orders", `{"id":1}`))

		assertStatus(t, resp, err, http.StatusServiceUnavailable)
		assertHits(t, primary, 1)
		assertHits(t, fallback, 0)
	})

	t.Run("idempotent requests fail over on status", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name   string
			method string
			ctx    func(context.Context) context.Context
		}{
			{name: "get", method: http.MethodGet, ctx: func(ctx context.Context) context.Context { return ctx }},
			{name: "marked post", method: http.MethodPost, ctx: WithIdempotent},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				primary := newUpstream(t, http.StatusServiceUnavailable)
				fallback := newUpstream(t, http.StatusOK)
				client, _ := newClient(t, primary.URL, []string{fallback.URL})

				req := mustRequest(t, tc.ctx(t.Context()), tc.method, primary.URL+"/x", "payload")
				resp, err := do(t, client, req)

				assertStatus(t, resp, err, http.StatusOK)
				assertHits(t, primary, 1)
				assertHits(t, fallback, 1)
			})
		}
	})

	t.Run("body replayed on failover", func(t *testing.T) {
		t.Parallel()
		primary := newUpstream(t, http.StatusBadGateway)
		fallback := newUpstream(t, http.StatusOK)
		client, _ := newClient(t, primary.URL, []string{fallback.URL})

		req := mustRequest(t, WithIdempotent(t.Context()), http.MethodPut, primary.URL+"/x", "replay-me")
		resp, err := do(t, client, req)

		assertStatus(t, resp, err, http.StatusOK)
		if got := *primary.lastBody.Load(); got != "replay-me" {
			t.Fatalf("primary body = %q", got)
		}
		if got := *fallback.lastBody.Load(); got != "replay-me" {
			t.Fatalf("fallback body = %q", got)
		}
	})

	t.Run("non replayable body does not fail over", func(t *testing.T) {
		t.Parallel()
		primary := downURL(t)
		fallback := newUpstream(t, http.StatusOK)
		client, _ := newClient(t, primary, []string{fallback.URL})

		req := mustRequest(t, t.Context(), http.MethodPost, primary+"/x", "")
		req.Body = io.NopCloser(strings.NewReader("once"))
		req.GetBody = nil
		_, err := do(t, client, req)

		if err == nil {
			t.Fatal("expected connection error")
		}
		assertHits(t, fallback, 0)
	})

	t.Run("failover statuses option", func(t *testing.T) {
		t.Parallel()
		primary := newUpstream(t, http.StatusInternalServerError)
		fallback := newUpstream(t, http.StatusOK)
		client, _ := newClient(t, primary.URL, []string{fallback.URL}, WithFailoverStatuses(http.StatusInternalServerError))

		resp, err := do(t, client, mustRequest(t, t.Context(), http.MethodGet, primary.URL+"/x", ""))

		assertStatus(t, resp, err, http.StatusOK)
	})

	t.Run("all endpoints failing returns last outcome", func(t *testing.T) {
		t.Parallel()
		primary := newUpstream(t, http.StatusServiceUnavailable)
		fallback := newUpstream(t, http.StatusGatewayTimeout)
		client, _ := newClient(t, primary.URL, []string{fallback.URL})

		resp, err := do(t, client, mustRequest(t, t.Context(), http.MethodGet, primary.URL+"/x", ""))

		assertStatus(t, resp, err, http.StatusGatewayTimeout)
	})

	t.Run("cooldown skips failed primary then returns", func(t *testing.T) {
		t.Parallel()
		primary := newUpstream(t, http.StatusServiceUnavailable)
		fallback := newUpstream(t, http.StatusOK)
		client, rt := newClient(t, primary.URL, []string{fallback.URL}, WithCooldown(time.Minute))
		var clock atomic.Int64
		clock.Store(time.Now().UnixNano())
		rt.now = func() time.Time { return time.Unix(0, clock.Load()) }
		get := func() {
			t.Helper()
			resp, err := do(t, client, mustRequest(t, t.Context(), http.MethodGet, primary.URL+"/x", ""))
			assertStatus(t, resp, err, http.StatusOK)
		}

		get()
		assertHits(t, primary, 1)
		assertHits(t, fallback, 1)

		primary.status.Store(http.StatusOK)
		get()
		assertHits(t, primary, 1)
		assertHits(t, fallback, 2)

		clock.Add(int64(time.Minute + time.Second))
		get()
		assertHits(t, primary, 2)
		assertHits(t, fallback, 2)
	})

	t.Run("context cancellation stops attempts", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(t.Context())
		primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			cancel()
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		t.Cleanup(primary.Close)
		fallback := newUpstream(t, http.StatusOK)
		client, rt := newClient(t, primary.URL, []string{fallback.URL})

		resp, err := do(t, client, mustRequest(t, ctx, http.MethodGet, primary.URL+"/x", ""))

		if err == nil && resp.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503 or error", resp.StatusCode)
		}
		assertHits(t, fallback, 0)
		if rt.endpoints[0].downUntil.Load() != 0 {
			t.Fatal("primary marked down after caller cancellation")
		}
	})

	t.Run("attempt timeout fails over hanging get", func(t *testing.T) {
		t.Parallel()
		primary := hangingServer(t)
		fallback := newUpstream(t, http.StatusOK)
		client, _ := newClient(t, primary.URL, []string{fallback.URL}, WithAttemptTimeout(100*time.Millisecond))
		ctx := t.Context()

		resp, err := do(t, client, mustRequest(t, ctx, http.MethodGet, primary.URL+"/x", ""))

		assertStatus(t, resp, err, http.StatusOK)
		assertHits(t, fallback, 1)
		if ctx.Err() != nil {
			t.Fatalf("caller ctx cancelled: %v", ctx.Err())
		}
	})

	t.Run("attempt timeout skips written post", func(t *testing.T) {
		t.Parallel()
		primary := hangingServer(t)
		fallback := newUpstream(t, http.StatusOK)
		client, _ := newClient(t, primary.URL, []string{fallback.URL}, WithAttemptTimeout(20*time.Millisecond))
		ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
		defer cancel()

		_, err := do(t, client, mustRequest(t, ctx, http.MethodPost, primary.URL+"/orders", `{"id":1}`))

		if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrAttemptTimeout) {
			t.Fatalf("err = %v, want caller deadline", err)
		}
		assertHits(t, fallback, 0)
	})

	t.Run("concurrent failover", func(t *testing.T) {
		t.Parallel()
		primary := downURL(t)
		fallback := newUpstream(t, http.StatusOK)
		client, _ := newClient(t, primary, []string{fallback.URL}, WithCooldown(time.Millisecond))

		var wg sync.WaitGroup
		for range 32 {
			req := mustRequest(t, t.Context(), http.MethodGet, primary+"/x", "")
			wg.Go(func() {
				resp, err := client.Do(req)
				if err != nil {
					t.Errorf("do: %v", err)
					return
				}
				_ = resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					t.Errorf("status = %d", resp.StatusCode)
				}
			})
		}
		wg.Wait()
		assertHits(t, fallback, 32)
	})
}

// TestRouting checks requests are matched to a known address and rewritten onto the address actually used.
func TestRouting(t *testing.T) {
	t.Run("request against fallback host is mapped", func(t *testing.T) {
		t.Parallel()
		primary := newUpstream(t, http.StatusOK)
		fallback := newUpstream(t, http.StatusOK)
		client, _ := newClient(t, primary.URL, []string{fallback.URL})

		resp, err := do(t, client, mustRequest(t, t.Context(), http.MethodGet, fallback.URL+"/x", ""))

		assertStatus(t, resp, err, http.StatusOK)
		assertHits(t, primary, 1)
		assertHits(t, fallback, 0)
	})

	t.Run("unknown host rejected", func(t *testing.T) {
		t.Parallel()
		primary := newUpstream(t, http.StatusOK)
		client, _ := newClient(t, primary.URL, nil)

		_, err := do(t, client, mustRequest(t, t.Context(), http.MethodGet, "http://example.invalid/x", ""))

		if !errors.Is(err, ErrUnknownEndpoint) {
			t.Fatalf("err = %v, want ErrUnknownEndpoint", err)
		}
		assertHits(t, primary, 0)
	})

	t.Run("base path rerooted onto fallback", func(t *testing.T) {
		t.Parallel()
		primary := downURL(t) + "/v2/primary-key"
		fallback := newUpstream(t, http.StatusOK)
		client, _ := newClient(t, primary, []string{fallback.URL + "/rpc/fallback-key/"})

		resp, err := do(t, client, mustRequest(t, t.Context(), http.MethodGet, primary+"/blocks/latest?limit=5", ""))

		assertStatus(t, resp, err, http.StatusOK)
		if got := *fallback.lastURI.Load(); got != "/rpc/fallback-key/blocks/latest?limit=5" {
			t.Fatalf("fallback uri = %q", got)
		}
	})

	t.Run("base path root request uses endpoint path", func(t *testing.T) {
		t.Parallel()
		primary := downURL(t) + "/?api-key=primary"
		fallback := newUpstream(t, http.StatusOK)
		client, _ := newClient(t, primary, []string{fallback.URL + "/v2/fallback-key"})

		resp, err := do(t, client, mustRequest(t, WithIdempotent(t.Context()), http.MethodPost, primary, `{"jsonrpc":"2.0"}`))

		assertStatus(t, resp, err, http.StatusOK)
		if got := *fallback.lastURI.Load(); got != "/v2/fallback-key" {
			t.Fatalf("fallback uri = %q", got)
		}
	})

	t.Run("query keys merged endpoint wins", func(t *testing.T) {
		t.Parallel()
		primary := downURL(t) + "/?api-key=primary-key"
		fallback := newUpstream(t, http.StatusOK)
		client, _ := newClient(t, primary, []string{fallback.URL + "/?api-key=fallback-key&cluster=main"})

		req := mustRequest(t, t.Context(), http.MethodGet, primary+"&cluster=dev&id=7", "")
		resp, err := do(t, client, req)

		assertStatus(t, resp, err, http.StatusOK)
		if got := *fallback.lastURI.Load(); got != "/?api-key=fallback-key&cluster=main&id=7" {
			t.Fatalf("fallback uri = %q", got)
		}
	})

	t.Run("request matched by endpoint key", func(t *testing.T) {
		t.Parallel()
		shared := newUpstream(t, http.StatusOK)
		client, _ := newClient(t, shared.URL+"/?api-key=a", []string{shared.URL + "/?api-key=b"})

		resp, err := do(t, client, mustRequest(t, t.Context(), http.MethodGet, shared.URL+"/?api-key=b", ""))

		assertStatus(t, resp, err, http.StatusOK)
		if got := *shared.lastURI.Load(); got != "/?api-key=a" {
			t.Fatalf("uri = %q, want rewritten onto primary key", got)
		}
	})
}

// TestEndpoints checks address lists are cleaned, bad addresses are refused and errors never show keys.
func TestEndpoints(t *testing.T) {
	t.Run("normalised and deduplicated", func(t *testing.T) {
		t.Parallel()
		eps, err := NewEndpoints(" https://A.example.com/ ", "https://a.example.com", "", "http://b.example.com:8080", "https://a.example.com")
		if err != nil {
			t.Fatalf("new endpoints: %v", err)
		}
		if eps.Primary != "https://a.example.com" {
			t.Fatalf("primary = %q", eps.Primary)
		}
		if len(eps.Fallbacks) != 1 || eps.Fallbacks[0] != "http://b.example.com:8080" {
			t.Fatalf("fallbacks = %v", eps.Fallbacks)
		}
	})

	t.Run("rejects invalid", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name string
			raw  string
			want error
		}{
			{name: "relative", raw: "/v1", want: ErrInvalidURL},
			{name: "no host", raw: "http://", want: ErrInvalidURL},
			{name: "scheme", raw: "ftp://example.com", want: ErrInvalidURL},
			{name: "userinfo", raw: "https://user:secret@example.com", want: ErrInvalidURL},
			{name: "fragment", raw: "https://example.com/v2/secret#frag", want: ErrInvalidURL},
			{name: "malformed query", raw: "https://example.com/?api-key=secret%zz", want: ErrInvalidURL},
			{name: "unparseable", raw: "http://[::1", want: ErrInvalidURL},
			{name: "empty", raw: "", want: ErrNoEndpoints},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				_, err := NewEndpoints(tc.raw)
				if !errors.Is(err, tc.want) {
					t.Fatalf("err = %v, want %v", err, tc.want)
				}
				if strings.Contains(err.Error(), "secret") {
					t.Fatalf("error leaks credentials: %v", err)
				}
			})
		}
	})

	t.Run("transport rejects invalid endpoints", func(t *testing.T) {
		t.Parallel()
		client := &http.Client{Transport: Transport(Endpoints{Primary: "ftp://example.com"}, nil)}

		_, err := do(t, client, mustRequest(t, t.Context(), http.MethodGet, "http://example.com/x", ""))

		if !errors.Is(err, ErrInvalidURL) {
			t.Fatalf("err = %v, want ErrInvalidURL", err)
		}
	})

	t.Run("errors never contain keys", func(t *testing.T) {
		t.Parallel()
		eps, err := NewEndpoints(downURL(t)+"/v2/SECRETPATH?api-key=SECRETQUERY", downURL(t)+"/rpc/SECRETPATH2?token=SECRETQUERY2")
		if err != nil {
			t.Fatalf("new endpoints: %v", err)
		}
		rt := Transport(eps, &http.Transport{})
		assertRedacted := func(t *testing.T, err error) {
			t.Helper()
			if err == nil {
				t.Fatal("expected error")
			}
			for _, secret := range []string{"SECRET", "api-key", "token", "/v2", "/rpc"} {
				if strings.Contains(err.Error(), secret) {
					t.Fatalf("error leaks %q: %v", secret, err)
				}
			}
		}

		_, err = rt.RoundTrip(mustRequest(t, t.Context(), http.MethodGet, eps.Primary, ""))
		assertRedacted(t, err)

		_, err = rt.RoundTrip(mustRequest(t, t.Context(), http.MethodGet, eps.Primary+"&api-key=SECRETOTHER", ""))
		assertRedacted(t, err)

		_, err = NewEndpoints("https://user:SECRET@example.com/v2/SECRET")
		assertRedacted(t, err)
	})
}
