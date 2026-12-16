// The Dispatcher: Notify drops a repeat of a dedupe key seen inside the window and queues the rest; one goroutine
// checks the key once more on the shared locker, so replicas post a key once, sends to each channel with a time limit
// and a few retries, and at the end of a window posts "N more in the last ..." for the repeats it held back.

package notify

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-kit/lock"
	"github.com/EntrypointLabs/ultrafinance-kit/worker"
)

// These are the defaults for the dedupe window, the queue, the tries per channel and how long one try and one wait may take.
const (
	defaultWindow   = 5 * time.Minute
	defaultQueue    = 256
	defaultAttempts = 3
	defaultTimeout  = 10 * time.Second
	firstBackoff    = time.Second
	maxBackoff      = 30 * time.Second
	maxRetryAfter   = time.Minute
	lockPrefix      = "notify:"
)

// Routes names the channels each severity goes to; a severity with none is only logged.
type Routes map[Severity][]Channel

// Option changes one optional setting of a Dispatcher.
type Option func(*Dispatcher)

// WithLocker shares the dedupe keys through a locker, such as lock.NewRedis on the business Redis, so replicas post a key once.
func WithLocker(l lock.Locker) Option {
	return func(d *Dispatcher) {
		d.locker = l
	}
}

// WithWindow sets how long a dedupe key stays taken, and so when held-back repeats are summed up, for notices that set no Window.
func WithWindow(window time.Duration) Option {
	return func(d *Dispatcher) {
		d.window = window
	}
}

// WithQueue sets how many notices may wait to be sent before new ones are dropped and logged.
func WithQueue(size int) Option {
	return func(d *Dispatcher) {
		d.queueSize = size
	}
}

// WithAttempts sets how many times one notice is tried on one channel and how long each try may take.
func WithAttempts(attempts int, timeout time.Duration) Option {
	return func(d *Dispatcher) {
		d.attempts, d.timeout = attempts, timeout
	}
}

// job is one notice waiting to be sent and whether its dedupe key must be checked on the shared locker first.
type job struct {
	notice Notice
	shared bool
}

// seen is one dedupe key's open window: when it ends, how many repeats were held back and the latest of them.
type seen struct {
	until   time.Time
	repeats int
	last    Notice
}

// Dispatcher is the Notifier services use: it dedupes, queues and sends notices to the channels of their severity.
type Dispatcher struct {
	source    string
	routes    Routes
	log       *zap.Logger
	locker    lock.Locker
	window    time.Duration
	queueSize int
	attempts  int
	timeout   time.Duration
	now       func() time.Time

	queue  chan job
	stop   chan struct{}
	done   chan struct{}
	ctx    context.Context
	cancel context.CancelFunc

	mu     sync.Mutex
	seen   map[string]*seen
	closed bool
}

// New starts a Dispatcher that sends notices from the named service to routes; call Close to send what is queued and stop.
func New(source string, routes Routes, log *zap.Logger, opts ...Option) *Dispatcher {
	d := &Dispatcher{
		source: source, routes: routes, log: cmp.Or(log, zap.NewNop()).With(zap.String("component", "notify")),
		window: defaultWindow, queueSize: defaultQueue, attempts: defaultAttempts, timeout: defaultTimeout,
		now: time.Now, stop: make(chan struct{}), done: make(chan struct{}), seen: map[string]*seen{},
	}
	for _, opt := range opts {
		opt(d)
	}
	d.window = max(d.window, time.Second)
	d.attempts = max(d.attempts, 1)
	d.timeout = max(d.timeout, time.Second)
	d.queue = make(chan job, max(d.queueSize, 1))
	d.ctx, d.cancel = context.WithCancel(context.Background())
	go d.run()
	return d
}

// Notify queues the notice unless its dedupe key was seen inside the window, in which case it is counted for the summary.
func (d *Dispatcher) Notify(_ context.Context, n Notice) {
	n = d.prepare(n)
	now := d.now()
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		d.log.Warn("notice dropped: notifications are shutting down", zap.String("title", n.Title), zap.String("dedupe_key", n.DedupeKey))
		return
	}
	if s, ok := d.seen[n.DedupeKey]; ok && now.Before(s.until) {
		s.repeats++
		s.last = n
		d.mu.Unlock()
		return
	}
	d.seen[n.DedupeKey] = &seen{until: now.Add(n.Window)}
	d.mu.Unlock()
	d.enqueue(job{notice: n, shared: true})
}

// Close stops taking notices, sends what is queued and any held-back summaries, and gives up on the rest when ctx ends.
func (d *Dispatcher) Close(ctx context.Context) error {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		<-d.done
		return nil
	}
	d.closed = true
	d.mu.Unlock()
	close(d.stop)
	select {
	case <-d.done:
		d.cancel()
		return nil
	case <-ctx.Done():
		d.cancel()
		<-d.done
		return fmt.Errorf("notify: notices left unsent: %w", ctx.Err())
	}
}

// prepare fills in the time, the source, a known severity, a title and a dedupe key the caller left empty.
func (d *Dispatcher) prepare(n Notice) Notice {
	if n.At.IsZero() {
		n.At = d.now()
	}
	n.Source = cmp.Or(n.Source, d.source)
	switch n.Severity {
	case Critical, Warning, Info:
	default:
		n.Severity = Warning
	}
	n.Title = cmp.Or(n.Title, "Untitled notice")
	n.DedupeKey = cmp.Or(n.DedupeKey, n.Source+":"+string(n.Severity)+":"+n.Title)
	if n.Window <= 0 {
		n.Window = d.window
	}
	return n
}

// enqueue hands a job to the sender without waiting, dropping and logging it when the queue is full.
func (d *Dispatcher) enqueue(j job) {
	select {
	case d.queue <- j:
	default:
		d.log.Error("notice dropped: queue full", zap.String("severity", string(j.notice.Severity)),
			zap.String("title", j.notice.Title), zap.String("dedupe_key", j.notice.DedupeKey))
	}
}

// run sends queued notices and summarises held-back repeats each window until Close, then sends what is left.
func (d *Dispatcher) run() {
	defer close(d.done)
	ticker := time.NewTicker(max(d.window/5, 200*time.Millisecond))
	defer ticker.Stop()
	for {
		select {
		case j := <-d.queue:
			d.deliver(j)
		case <-ticker.C:
			d.summarise(false)
		case <-d.stop:
			d.summarise(true)
			for {
				select {
				case j := <-d.queue:
					d.deliver(j)
				default:
					return
				}
			}
		}
	}
}

// summarise queues a "N more" notice per key whose window ended with repeats (all: every open window) and forgets quiet keys.
func (d *Dispatcher) summarise(all bool) {
	now := d.now()
	var out []Notice
	d.mu.Lock()
	for key, s := range d.seen {
		if !all && now.Before(s.until) {
			continue
		}
		if s.repeats == 0 {
			delete(d.seen, key)
			continue
		}
		out = append(out, repeated(s.last, s.repeats))
		s.until, s.repeats = now.Add(s.last.Window), 0
	}
	d.mu.Unlock()
	for _, n := range out {
		d.enqueue(job{notice: n})
	}
}

// repeated turns the latest held-back notice into its summary, saying how many more came in its window.
func repeated(n Notice, count int) Notice {
	n.Summary = fmt.Sprintf("%d more in the last %s. Latest: %s", count, n.Window, n.Summary)
	return n
}

// deliver checks a fresh key on the shared locker and sends the notice to every channel of its severity.
func (d *Dispatcher) deliver(j job) {
	n := j.notice
	if j.shared && d.locker != nil {
		_, err := d.locker.Acquire(d.ctx, lockPrefix+n.DedupeKey, n.Window)
		if errors.Is(err, lock.ErrNotAcquired) {
			return
		}
		if err != nil {
			d.log.Warn("notice dedupe store unavailable; posting anyway", zap.String("dedupe_key", n.DedupeKey), zap.Error(err))
		}
	}
	channels := d.routes[n.Severity]
	if len(channels) == 0 {
		d.log.Info("notice not posted: no channel for its severity", zap.String("severity", string(n.Severity)), zap.String("title", n.Title))
		return
	}
	for _, ch := range channels {
		d.send(ch, n)
	}
}

// send tries one channel up to the attempt limit, waiting between tries as the channel asks or with backoff, and logs a final failure.
func (d *Dispatcher) send(ch Channel, n Notice) {
	for attempt := 1; ; attempt++ {
		ctx, cancel := context.WithTimeout(d.ctx, d.timeout)
		err := ch.Send(ctx, n)
		cancel()
		if err == nil {
			return
		}
		if errors.Is(err, ErrPermanent) || attempt >= d.attempts || d.ctx.Err() != nil {
			d.log.Error("notice not delivered", zap.String("channel", ch.Name()), zap.String("severity", string(n.Severity)),
				zap.String("title", n.Title), zap.String("dedupe_key", n.DedupeKey), zap.Int("attempts", attempt), zap.Error(err))
			return
		}
		wait := worker.Jitter(worker.Backoff(firstBackoff, maxBackoff, attempt))
		if later, ok := errors.AsType[*RetryAfterError](err); ok {
			wait = min(max(later.Wait, 0), maxRetryAfter)
		}
		timer := time.NewTimer(wait)
		select {
		case <-d.ctx.Done():
			timer.Stop()
		case <-timer.C:
		}
	}
}
