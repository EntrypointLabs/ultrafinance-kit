// Package upstream sends HTTP calls to a list of endpoints and fails over between them.
package upstream

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/pqtls"
)

// These set how long a failed address is skipped and how much of a dropped reply is read.
const (
	DefaultCooldown = 30 * time.Second
	drainLimit      = 64 << 10
)

var (
	ErrUnknownEndpoint = errors.New("upstream: request does not match a configured endpoint")
	ErrAttemptTimeout  = errors.New("upstream: attempt timed out")
)

// Option changes how the failover transport behaves.
type Option func(*transport)

// WithCooldown sets how long a failed address is moved to the back of the line.
func WithCooldown(d time.Duration) Option {
	return func(t *transport) {
		t.cooldown = d
	}
}

// WithFailoverStatuses sets which reply codes count as a failure worth trying the next address.
func WithFailoverStatuses(codes ...int) Option {
	return func(t *transport) {
		t.statuses = make(map[int]bool, len(codes))
		for _, code := range codes {
			t.statuses[code] = true
		}
	}
}

// WithAttemptTimeout sets how long one safe-to-repeat attempt may take before moving on.
func WithAttemptTimeout(d time.Duration) Option {
	return func(t *transport) {
		t.attemptTimeout = d
	}
}

// idempotentKey is the private key that marks a request as safe to repeat.
type idempotentKey struct{}

// WithIdempotent marks a request as safe to send again to another address.
func WithIdempotent(ctx context.Context) context.Context {
	return context.WithValue(ctx, idempotentKey{}, true)
}

// endpoint is one upstream address and the time until which it is treated as down.
type endpoint struct {
	url       *url.URL
	query     url.Values
	downUntil atomic.Int64
}

// relative reports whether a request address belongs to this endpoint and returns the part after its base path.
func (e *endpoint) relative(u *url.URL) (string, bool) {
	if redact(u) != redact(e.url) {
		return "", false
	}
	if u.Path != e.url.Path && !strings.HasPrefix(u.Path, e.url.Path+"/") {
		return "", false
	}
	have := u.Query()
	for key, values := range e.query {
		if !slices.Equal(have[key], values) {
			return "", false
		}
	}
	return strings.TrimPrefix(u.Path, e.url.Path), true
}

// target rewrites a request address onto this endpoint, swapping in its own base path and query keys.
func (e *endpoint) target(src *endpoint, reqURL *url.URL, rel string) *url.URL {
	query := reqURL.Query()
	for key := range src.query {
		query.Del(key)
	}
	for key, values := range e.query {
		query[key] = values
	}
	if rel == "/" {
		rel = ""
	}
	out := *reqURL
	out.Scheme = e.url.Scheme
	out.Host = e.url.Host
	out.Path = e.url.Path + rel
	out.RawPath = ""
	out.RawQuery = query.Encode()
	return &out
}

// transport is the HTTP sender that tries each upstream address in turn.
type transport struct {
	base           http.RoundTripper
	endpoints      []*endpoint
	err            error
	cooldown       time.Duration
	attemptTimeout time.Duration
	statuses       map[int]bool
	now            func() time.Time
}

// Transport builds an HTTP sender that moves to a backup address when the current one fails.
func Transport(eps Endpoints, base http.RoundTripper, opts ...Option) http.RoundTripper {
	if base == nil {
		base = pqtls.Transport()
	}
	t := &transport{base: base, cooldown: DefaultCooldown, now: time.Now}
	WithFailoverStatuses(http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout)(t)
	for _, opt := range opts {
		opt(t)
	}
	urls, err := normalize(eps.all())
	if err != nil {
		t.err = err
		return t
	}
	for _, u := range urls {
		t.endpoints = append(t.endpoints, &endpoint{url: u, query: u.Query()})
	}
	return t
}

// RoundTrip sends the request to healthy addresses first and moves on when it is safe to retry.
func (t *transport) RoundTrip(req *http.Request) (*http.Response, error) {
	src, rel, err := t.match(req.URL)
	if err != nil {
		closeBody(req)
		return nil, err
	}
	ctx := req.Context()
	order := t.order()
	for i, ep := range order {
		attempt, err := prepare(req, ep.target(src, req.URL, rel), i)
		if err != nil {
			return nil, err
		}
		resp, written, err := t.send(attempt)
		if err == nil && !t.statuses[resp.StatusCode] {
			ep.downUntil.Store(0)
			return resp, nil
		}
		if ctx.Err() != nil {
			return resp, err
		}
		ep.downUntil.Store(t.now().Add(t.cooldown).UnixNano())
		if i == len(order)-1 || !canFailover(req, written) {
			return resp, err
		}
		discard(resp)
	}
	return nil, ErrNoEndpoints
}

// match finds the configured address that best fits the request.
func (t *transport) match(u *url.URL) (*endpoint, string, error) {
	if t.err != nil {
		return nil, "", t.err
	}
	var best *endpoint
	var bestRel string
	for _, ep := range t.endpoints {
		rel, ok := ep.relative(u)
		if ok && (best == nil || moreSpecific(ep, best)) {
			best, bestRel = ep, rel
		}
	}
	if best == nil {
		return nil, "", ErrUnknownEndpoint
	}
	return best, bestRel, nil
}

// moreSpecific reports whether endpoint a is a closer fit than b, by longer path then more query keys.
func moreSpecific(a, b *endpoint) bool {
	if len(a.url.Path) != len(b.url.Path) {
		return len(a.url.Path) > len(b.url.Path)
	}
	return len(a.query) > len(b.query)
}

// order lists healthy addresses first and recently failed ones last.
func (t *transport) order() []*endpoint {
	now := t.now().UnixNano()
	healthy := make([]*endpoint, 0, len(t.endpoints))
	var cooling []*endpoint
	for _, ep := range t.endpoints {
		if ep.downUntil.Load() > now {
			cooling = append(cooling, ep)
			continue
		}
		healthy = append(healthy, ep)
	}
	return append(healthy, cooling...)
}

// prepare copies the request for one attempt, pointing it at the target and reloading the body on retries.
func prepare(req *http.Request, target *url.URL, attempt int) (*http.Request, error) {
	out := req.Clone(req.Context())
	out.URL = target
	out.Host = ""
	if attempt > 0 && req.GetBody != nil {
		body, err := req.GetBody()
		if err != nil {
			return nil, fmt.Errorf("upstream: replay body: %w", err)
		}
		out.Body = body
	}
	return out, nil
}

// send makes one attempt, notes whether the request went out and applies the per-attempt time limit.
func (t *transport) send(req *http.Request) (*http.Response, bool, error) {
	var written atomic.Bool
	ctx := httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
		WroteRequest: func(httptrace.WroteRequestInfo) {
			written.Store(true)
		},
	})
	if t.attemptTimeout <= 0 || !idempotent(req) {
		resp, err := t.base.RoundTrip(req.WithContext(ctx))
		return resp, written.Load(), err
	}
	ctx, cancel := context.WithCancel(ctx)
	timer := time.AfterFunc(t.attemptTimeout, cancel)
	resp, err := t.base.RoundTrip(req.WithContext(ctx))
	if !timer.Stop() {
		discard(resp)
		cancel()
		return nil, written.Load(), ErrAttemptTimeout
	}
	if err != nil {
		cancel()
		return nil, written.Load(), err
	}
	resp.Body = &cancelOnClose{ReadCloser: resp.Body, cancel: cancel}
	return resp, written.Load(), nil
}

// cancelOnClose is a reply body that releases the attempt's timer when closed.
type cancelOnClose struct {
	io.ReadCloser
	cancel context.CancelFunc
}

// Close closes the reply body and then releases the attempt.
func (c *cancelOnClose) Close() error {
	defer c.cancel()
	return c.ReadCloser.Close()
}

// canFailover reports whether it is safe to try the request on another address.
func canFailover(req *http.Request, written bool) bool {
	if !replayable(req) {
		return false
	}
	return !written || idempotent(req)
}

// replayable reports whether the request body can be sent again.
func replayable(req *http.Request) bool {
	return req.Body == nil || req.Body == http.NoBody || req.GetBody != nil
}

// idempotent reports whether the request is safe to repeat, by method or by an explicit mark.
func idempotent(req *http.Request) bool {
	switch req.Method {
	case "", http.MethodGet, http.MethodHead, http.MethodOptions:
		return true
	}
	marked, _ := req.Context().Value(idempotentKey{}).(bool)
	return marked
}

// discard reads a little of an unwanted reply and closes it so the connection can be reused.
func discard(resp *http.Response) {
	if resp == nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, drainLimit))
	_ = resp.Body.Close()
}

// closeBody closes the request body if there is one.
func closeBody(req *http.Request) {
	if req.Body != nil {
		_ = req.Body.Close()
	}
}
