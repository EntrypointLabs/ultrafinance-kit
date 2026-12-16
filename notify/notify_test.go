// Tests for staff notifications: the Slack channel against a fake Slack (payload, token header, ok:false codes and
// Retry-After), the Dispatcher's routing by severity, dedupe and "N more" summaries, the shared Redis dedupe across
// replicas, retries, the unconfigured fallback, and Tally's threshold and window.

package notify

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	goredis "github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"go.uber.org/goleak"
	"go.uber.org/zap/zaptest"

	"github.com/EntrypointLabs/ultrafinance-kit/lock"
)

// TestMain checks no test leaves a goroutine running.
func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

// fakeSlack records each post and answers with the queued replies, then with ok:true.
type fakeSlack struct {
	mu      sync.Mutex
	posts   []map[string]any
	auth    []string
	replies []func(http.ResponseWriter)
}

// ServeHTTP records the post and writes the next queued reply.
func (f *fakeSlack) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	f.mu.Lock()
	f.posts = append(f.posts, body)
	f.auth = append(f.auth, r.Header.Get("Authorization"))
	var reply func(http.ResponseWriter)
	if len(f.replies) > 0 {
		reply, f.replies = f.replies[0], f.replies[1:]
	}
	f.mu.Unlock()
	if reply != nil {
		reply(w)
		return
	}
	_, _ = w.Write([]byte(`{"ok":true,"ts":"1.2"}`))
}

// count returns how many posts arrived.
func (f *fakeSlack) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.posts)
}

// newSlack starts a fake Slack and a Slack channel pointed at it.
func newSlack(t *testing.T, channel string) (*fakeSlack, *Slack) {
	t.Helper()
	fake := &fakeSlack{}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	s, err := NewSlack(SlackConfig{Token: "xoxb-secret", Channel: channel, APIURL: srv.URL, Client: srv.Client()})
	require.NoError(t, err)
	return fake, s
}

// TestSlackPayload checks the token header, the channel, the fallback text and the Block Kit layout with escaping.
func TestSlackPayload(t *testing.T) {
	fake, s := newSlack(t, "C123")
	at := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	n := Notice{
		Severity: Critical, Title: "Till float short", Summary: "Till <x> needs 10 & has 4", Source: "wallet", At: at,
		Fields: []Field{F("Till", "abc"), F("Needed", 10)}, Link: "https://admin.ultrafinance.xyz/tills/abc",
	}
	require.NoError(t, s.Send(context.Background(), n))
	require.Equal(t, "Bearer xoxb-secret", fake.auth[0])
	post := fake.posts[0]
	require.Equal(t, "C123", post["channel"])
	require.Equal(t, "[CRITICAL] wallet: Till float short. Till &lt;x&gt; needs 10 &amp; has 4", post["text"])
	var raw strings.Builder
	enc := json.NewEncoder(&raw)
	enc.SetEscapeHTML(false)
	require.NoError(t, enc.Encode(post["blocks"]))
	blocks := raw.String()
	require.Contains(t, blocks, `"type":"header"`)
	require.Contains(t, blocks, ":rotating_light: Critical: Till float short")
	require.Contains(t, blocks, `*Till*\nabc`)
	require.Contains(t, blocks, "*Service:* wallet")
	require.Contains(t, blocks, "<!date^1797415200^")
	require.Contains(t, blocks, "<https://admin.ultrafinance.xyz/tills/abc|Open>")
	require.NotContains(t, s.Name()+SlackConfig{Token: "xoxb-secret"}.String(), "xoxb-secret")
}

// TestSlackErrors checks ok:false codes are permanent or retryable and that rate limits carry Retry-After.
func TestSlackErrors(t *testing.T) {
	fake, s := newSlack(t, "C1")
	ctx := context.Background()
	n := Notice{Severity: Warning, Title: "t", Source: "x", At: time.Now()}
	answer := func(status int, header, body string) func(http.ResponseWriter) {
		return func(w http.ResponseWriter) {
			if header != "" {
				w.Header().Set("Retry-After", header)
			}
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
		}
	}
	fake.replies = []func(http.ResponseWriter){
		answer(200, "", `{"ok":false,"error":"not_in_channel"}`),
		answer(429, "7", ``),
		answer(200, "3", `{"ok":false,"error":"ratelimited"}`),
		answer(200, "", `{"ok":false,"error":"internal_error"}`),
		answer(503, "", ``),
	}
	err := s.Send(ctx, n)
	require.ErrorIs(t, err, ErrPermanent)
	require.Contains(t, err.Error(), "not_in_channel")
	later, ok := errors.AsType[*RetryAfterError](s.Send(ctx, n))
	require.True(t, ok)
	require.Equal(t, 7*time.Second, later.Wait)
	later, ok = errors.AsType[*RetryAfterError](s.Send(ctx, n))
	require.True(t, ok)
	require.Equal(t, 3*time.Second, later.Wait)
	err = s.Send(ctx, n)
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrPermanent)
	require.Error(t, s.Send(ctx, n))
	_, err = NewSlack(SlackConfig{Channel: "C1"})
	require.Error(t, err)
}

// memChannel records what it is sent and fails the first failures sends.
type memChannel struct {
	name     string
	mu       sync.Mutex
	sent     []Notice
	failures int
	err      error
}

// Name returns the channel's name.
func (c *memChannel) Name() string {
	return c.name
}

// Send records the notice or fails while failures remain.
func (c *memChannel) Send(_ context.Context, n Notice) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.failures > 0 {
		c.failures--
		return c.err
	}
	c.sent = append(c.sent, n)
	return nil
}

// notices returns a copy of what was sent.
func (c *memChannel) notices() []Notice {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]Notice{}, c.sent...)
}

// closeNow closes the dispatcher, failing the test when it cannot send everything.
func closeNow(t *testing.T, d *Dispatcher) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, d.Close(ctx))
}

// TestDispatcherRoutesBySeverity sends each severity to its own channel only, and drops a severity with none.
func TestDispatcherRoutesBySeverity(t *testing.T) {
	crit, warn := &memChannel{name: "crit"}, &memChannel{name: "warn"}
	d := New("wallet", Routes{Critical: {crit}, Warning: {warn}}, zaptest.NewLogger(t))
	ctx := context.Background()
	d.Notify(ctx, Notice{Severity: Critical, Title: "down"})
	d.Notify(ctx, Notice{Severity: Warning, Title: "slow"})
	d.Notify(ctx, Notice{Severity: Info, Title: "signed up"})
	d.Notify(ctx, Notice{Severity: "bogus", Title: "unknown severity"})
	closeNow(t, d)
	require.Len(t, crit.notices(), 1)
	require.Equal(t, "wallet", crit.notices()[0].Source)
	require.False(t, crit.notices()[0].At.IsZero())
	require.Len(t, warn.notices(), 2, "an unknown severity is treated as a warning")
	d.Notify(ctx, Notice{Severity: Critical, Title: "after close"})
	require.Len(t, crit.notices(), 1)
}

// TestDispatcherDedupesAndSummarises posts a key once per window and then one "N more" summary for the repeats.
func TestDispatcherDedupesAndSummarises(t *testing.T) {
	ch := &memChannel{name: "c"}
	d := New("routing", Routes{Warning: {ch}}, zaptest.NewLogger(t), WithWindow(time.Second))
	ctx := context.Background()
	for i := range 5 {
		d.Notify(ctx, Notice{Severity: Warning, Title: "venue slow", Summary: "try " + string(rune('a'+i)), DedupeKey: "venue:slow"})
	}
	d.Notify(ctx, Notice{Severity: Warning, Title: "other", DedupeKey: "other"})
	require.Eventually(t, func() bool { return len(ch.notices()) == 3 }, 5*time.Second, 20*time.Millisecond)
	got := ch.notices()
	require.Equal(t, "try a", got[0].Summary)
	require.Equal(t, "4 more in the last 1s. Latest: try e", got[2].Summary)
	closeNow(t, d)
	require.Len(t, ch.notices(), 3)
}

// TestDispatcherSharedDedupe posts a key once across two replicas sharing a Redis locker, for the notice's own window.
func TestDispatcherSharedDedupe(t *testing.T) {
	mr := miniredis.RunT(t)
	client := goredis.NewClient(&goredis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	ch := &memChannel{name: "c"}
	locker := lock.NewRedis(client, lock.WithKeyPrefix("test:"))
	a := New("wallet", Routes{Critical: {ch}}, zaptest.NewLogger(t), WithLocker(locker))
	b := New("wallet", Routes{Critical: {ch}}, zaptest.NewLogger(t), WithLocker(locker))
	n := Notice{Severity: Critical, Title: "mismatch", DedupeKey: "reconcile:1", Window: time.Hour}
	a.Notify(context.Background(), n)
	closeNow(t, a)
	b.Notify(context.Background(), n)
	closeNow(t, b)
	require.Len(t, ch.notices(), 1)
	require.Equal(t, time.Hour, mr.TTL("test:notify:reconcile:1"), "the notice's own window holds the key")
}

// TestDispatcherRetries retries a failing channel, gives up on a permanent refusal and never blocks the caller.
func TestDispatcherRetries(t *testing.T) {
	flaky := &memChannel{name: "flaky", failures: 1, err: &RetryAfterError{Wait: 10 * time.Millisecond, Err: errors.New("busy")}}
	broken := &memChannel{name: "broken", failures: 100, err: ErrPermanent}
	d := New("vendoring", Routes{Info: {broken, flaky}}, zaptest.NewLogger(t), WithAttempts(3, time.Second))
	start := time.Now()
	d.Notify(context.Background(), Notice{Severity: Info, Title: "signed up"})
	require.Less(t, time.Since(start), 100*time.Millisecond)
	closeNow(t, d)
	require.Len(t, flaky.notices(), 1)
	require.Empty(t, broken.notices())
	require.Equal(t, 99, broken.failures, "a permanent refusal is tried once")
}

// TestUnconfigured checks no token gives the logging notifier and a token posts only severities with a channel.
func TestUnconfigured(t *testing.T) {
	log := zaptest.NewLogger(t)
	svc, err := Env{}.Notifier("wallet", log)
	require.NoError(t, err)
	_, isLog := svc.(*Log)
	require.True(t, isLog)
	svc.Notify(context.Background(), Notice{Severity: Critical, Title: "x"})
	require.NoError(t, svc.Close(context.Background()))
	Nop{}.Notify(context.Background(), Notice{})

	routes, err := Env{SlackBotToken: "xoxb-1", ChannelCritical: "C1"}.Routes()
	require.NoError(t, err)
	require.Len(t, routes[Critical], 1)
	require.Empty(t, routes[Info])
	require.NotContains(t, Env{SlackBotToken: "xoxb-1"}.String(), "xoxb-1")

	t.Setenv("SLACK_BOT_TOKEN", " xoxb-2 ")
	t.Setenv("SLACK_CHANNEL_INFO", "C9")
	require.Equal(t, Env{SlackBotToken: "xoxb-2", ChannelInfo: "C9"}, EnvFromOS())
	svc, err = NewFromEnv("wallet", log)
	require.NoError(t, err)
	_, isDispatcher := svc.(*Dispatcher)
	require.True(t, isDispatcher)
	require.NoError(t, svc.Close(context.Background()))
}

// TestTally fires once when a key reaches the threshold inside the window and starts over after Reset or the window.
func TestTally(t *testing.T) {
	now := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	tl := NewTally(3, time.Minute)
	tl.now = func() time.Time { return now }
	fired := 0
	for range 5 {
		if _, ok := tl.Add("venue"); ok {
			fired++
		}
	}
	require.Equal(t, 1, fired)
	require.Equal(t, now, tl.Since("venue"))
	tl.Reset("venue")
	require.True(t, tl.Since("venue").IsZero())
	tl.Add("venue")
	tl.Add("venue")
	now = now.Add(2 * time.Minute)
	count, ok := tl.Add("venue")
	require.Equal(t, 1, count)
	require.False(t, ok)
	require.True(t, strings.HasPrefix(cut("abcdef", 4), "abc"))
}
