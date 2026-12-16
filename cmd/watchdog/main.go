// Package main is the watchdog command. It runs beside the services, outside any of them, and every interval checks
// each service's health address and each database's and Redis's port. A target failing several checks in a row is
// posted as critical (and again when it recovers), a service answering "degraded" as a warning, and a target that
// keeps failing on and off, as a crash-looping service does, as a warning. Settings come from WATCHDOG_* and SLACK_*.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	"github.com/EntrypointLabs/ultrafinance-kit/logger"
	"github.com/EntrypointLabs/ultrafinance-kit/notify"
	"github.com/EntrypointLabs/ultrafinance-kit/pqtls"
	"github.com/EntrypointLabs/ultrafinance-kit/worker"
)

// These are the defaults for the check interval, the per-check time limit and the failure counts that raise notices.
const (
	defaultInterval    = 30 * time.Second
	defaultTimeout     = 5 * time.Second
	defaultFailAfter   = 3
	defaultFlapAfter   = 6
	defaultFlapWindow  = 15 * time.Minute
	closeTimeout       = 10 * time.Second
	maxHealthBodyBytes = 4 << 10
	statusDegraded     = "degraded"
)

// target is one thing to check: a health address to GET, or a host and port to connect to.
type target struct {
	name string
	url  string
	addr string
}

// settings holds what the watchdog checks and when it speaks up.
type settings struct {
	targets    []target
	interval   time.Duration
	timeout    time.Duration
	failAfter  int
	flapAfter  int
	flapWindow time.Duration
}

// result is one check's outcome: healthy, degraded or failed, with the reason for a failure.
type result struct {
	degraded bool
	err      error
}

// state is what the watchdog remembers about one target between checks.
type state struct {
	failures     int
	degradations int
	down         bool
	degraded     bool
	since        time.Time
}

// watch checks the targets and turns changes into notices.
type watch struct {
	cfg    settings
	client *http.Client
	notify notify.Notifier
	log    *zap.Logger
	now    func() time.Time
	flaps  *notify.Tally
	mu     sync.Mutex
	states map[string]*state
}

// main reads the settings, then checks the targets every interval until it is stopped.
func main() {
	log, err := logger.New(logger.Config{Level: logLevel(os.Getenv("LOG_LEVEL")), Format: logger.FormatJSON, Service: "watchdog"})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if err := run(log); err != nil {
		log.Error("watchdog stopped", zap.Error(err))
		os.Exit(1)
	}
}

// run builds the watch and its notifier, loops until a stop signal and sends what is still queued.
func run(log *zap.Logger) error {
	cfg, err := loadSettings(os.Getenv)
	if err != nil {
		return err
	}
	notifier, err := notify.NewFromEnv("watchdog", log)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	w := newWatch(cfg, notifier, log)
	log.Info("watchdog started", zap.Int("targets", len(cfg.targets)), zap.Duration("interval", cfg.interval))
	worker.Loop{Name: "watchdog", Every: cfg.interval, Log: log}.Run(ctx, w.round)
	closeCtx, cancel := context.WithTimeout(context.Background(), closeTimeout)
	defer cancel()
	return notifier.Close(closeCtx)
}

// logLevel reads LOG_LEVEL, defaulting to info.
func logLevel(raw string) zapcore.Level {
	level, err := zapcore.ParseLevel(strings.TrimSpace(raw))
	if err != nil {
		return zapcore.InfoLevel
	}
	return level
}

// loadSettings reads the WATCHDOG_* settings through get; at least one target is required.
func loadSettings(get func(string) string) (settings, error) {
	cfg := settings{interval: defaultInterval, timeout: defaultTimeout, failAfter: defaultFailAfter, flapAfter: defaultFlapAfter, flapWindow: defaultFlapWindow}
	var errs []error
	for _, d := range []struct {
		name string
		into *time.Duration
	}{{"WATCHDOG_INTERVAL", &cfg.interval}, {"WATCHDOG_TIMEOUT", &cfg.timeout}, {"WATCHDOG_FLAP_WINDOW", &cfg.flapWindow}} {
		if raw := strings.TrimSpace(get(d.name)); raw != "" {
			v, err := time.ParseDuration(raw)
			if err != nil || v <= 0 {
				errs = append(errs, fmt.Errorf("%s must be a positive duration", d.name))
				continue
			}
			*d.into = v
		}
	}
	for _, n := range []struct {
		name string
		into *int
	}{{"WATCHDOG_FAIL_AFTER", &cfg.failAfter}, {"WATCHDOG_FLAP_AFTER", &cfg.flapAfter}} {
		if raw := strings.TrimSpace(get(n.name)); raw != "" {
			v, err := strconv.Atoi(raw)
			if err != nil || v < 1 {
				errs = append(errs, fmt.Errorf("%s must be a whole number of at least 1", n.name))
				continue
			}
			*n.into = v
		}
	}
	httpTargets, err := parseTargets(get("WATCHDOG_HTTP_TARGETS"), true)
	errs = append(errs, err)
	tcpTargets, err := parseTargets(get("WATCHDOG_TCP_TARGETS"), false)
	errs = append(errs, err)
	cfg.targets = append(httpTargets, tcpTargets...)
	if len(cfg.targets) == 0 {
		errs = append(errs, errors.New("set WATCHDOG_HTTP_TARGETS or WATCHDOG_TCP_TARGETS"))
	}
	if err := errors.Join(errs...); err != nil {
		return settings{}, fmt.Errorf("watchdog: %w", err)
	}
	return cfg, nil
}

// parseTargets reads a comma-separated list of name=address pairs, as health URLs or as host:port.
func parseTargets(raw string, web bool) ([]target, error) {
	var out []target
	for item := range strings.SplitSeq(raw, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		name, addr, ok := strings.Cut(item, "=")
		name, addr = strings.TrimSpace(name), strings.TrimSpace(addr)
		if !ok || name == "" || addr == "" {
			return nil, fmt.Errorf("target %q must look like name=address", item)
		}
		if web {
			if !strings.HasPrefix(addr, "http://") && !strings.HasPrefix(addr, "https://") {
				return nil, fmt.Errorf("target %s must be an http or https address", name)
			}
			out = append(out, target{name: name, url: addr})
			continue
		}
		if _, _, err := net.SplitHostPort(addr); err != nil {
			return nil, fmt.Errorf("target %s must be host:port", name)
		}
		out = append(out, target{name: name, addr: addr})
	}
	return out, nil
}

// newWatch returns a watch over the settings' targets that tells n about changes.
func newWatch(cfg settings, n notify.Notifier, log *zap.Logger) *watch {
	return &watch{
		cfg: cfg, client: pqtls.Client(cfg.timeout), notify: n, log: log, now: time.Now,
		flaps: notify.NewTally(cfg.flapAfter, cfg.flapWindow), states: map[string]*state{},
	}
}

// round checks every target at once and records each result; it never fails, so the loop never backs off.
func (w *watch) round(ctx context.Context) error {
	var wg sync.WaitGroup
	for _, t := range w.cfg.targets {
		wg.Go(func() {
			w.record(ctx, t, w.check(ctx, t))
		})
	}
	wg.Wait()
	return nil
}

// check runs one target's check within the time limit.
func (w *watch) check(ctx context.Context, t target) result {
	ctx, cancel := context.WithTimeout(ctx, w.cfg.timeout)
	defer cancel()
	if t.url == "" {
		conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", t.addr)
		if err != nil {
			return result{err: fmt.Errorf("cannot connect: %w", err)}
		}
		_ = conn.Close()
		return result{}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, t.url, nil)
	if err != nil {
		return result{err: err}
	}
	resp, err := w.client.Do(req)
	if err != nil {
		return result{err: fmt.Errorf("no answer: %w", err)}
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxHealthBodyBytes))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return result{err: fmt.Errorf("answered %d", resp.StatusCode)}
	}
	var health struct {
		Status string `json:"status"`
	}
	_ = json.Unmarshal(body, &health)
	return result{degraded: health.Status == statusDegraded}
}

// record updates the target's state and posts a notice when it goes down, comes back, degrades, recovers or flaps.
func (w *watch) record(ctx context.Context, t target, r result) {
	now := w.now()
	w.mu.Lock()
	s, ok := w.states[t.name]
	if !ok {
		s = &state{}
		w.states[t.name] = s
	}
	var notices []notify.Notice
	if r.err != nil {
		if s.failures == 0 {
			s.since = now
		}
		s.failures++
		if s.failures == w.cfg.failAfter {
			s.down = true
			notices = append(notices, w.notice(notify.Critical, t, "is down", fmt.Sprintf("%d checks in a row failed since %s: %v", s.failures, s.since.UTC().Format(time.RFC3339), r.err), s.since))
		}
		if _, flapping := w.flaps.Add(t.name); flapping && !s.down {
			notices = append(notices, w.notice(notify.Warning, t, "keeps failing checks", fmt.Sprintf("%d failed checks in the last %s, recovering in between, as a crash-looping service does. Latest: %v", w.cfg.flapAfter, w.cfg.flapWindow, r.err), now))
		}
	} else {
		if s.down {
			notices = append(notices, w.notice(notify.Critical, t, "recovered", fmt.Sprintf("Answering again after failing since %s.", s.since.UTC().Format(time.RFC3339)), now))
		}
		s.failures, s.down = 0, false
	}
	switch {
	case r.err == nil && r.degraded:
		s.degradations++
		if s.degradations == w.cfg.failAfter {
			s.degraded = true
			notices = append(notices, w.notice(notify.Warning, t, "is degraded", "Answers status degraded: its business Redis is unreachable and Postgres is counting rate limits in its place.", now))
		}
	case r.err == nil:
		if s.degraded {
			notices = append(notices, w.notice(notify.Warning, t, "is no longer degraded", "Answers status ok again.", now))
		}
		s.degradations, s.degraded = 0, false
	}
	w.mu.Unlock()
	for _, n := range notices {
		w.log.Warn("watchdog notice", zap.String("target", t.name), zap.String("title", n.Title), zap.String("summary", n.Summary))
		w.notify.Notify(ctx, n)
	}
}

// notice builds the notice for a change in a target, keyed by target, change and when it began so each change posts once.
func (w *watch) notice(severity notify.Severity, t target, change, summary string, since time.Time) notify.Notice {
	where := t.url
	if where == "" {
		where = t.addr
	}
	return notify.Notice{
		Severity: severity, Title: t.name + " " + change, Summary: summary,
		Fields:    []notify.Field{notify.F("Target", t.name), notify.F("Checked", where)},
		DedupeKey: fmt.Sprintf("watchdog:%s:%s:%d", t.name, change, since.Unix()),
	}
}
