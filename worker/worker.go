// A loop for background workers that every replica of a service runs. It calls one round, waits, and repeats until
// its context ends. Failed rounds back off exponentially with random jitter so replicas do not hammer a provider
// that is down, a long run of failures raises one alert, and a panic in a round is logged and counted as a failure.
// Once the context ends no new round starts; a round already running keeps its context for Grace more. Backoff is the
// shared doubling wait and Jitter the shared random spread, both also used by services to schedule a failed row's next attempt.

package worker

import (
	"context"
	"fmt"
	"math/rand/v2"
	"time"

	"go.uber.org/zap"
)

// defaultAlertAfter is how many failed rounds in a row raise the alert when Loop.AlertAfter is not set.
const defaultAlertAfter = 5

// Alerter is told once when a worker has failed AlertAfter rounds in a row.
type Alerter func(ctx context.Context, name string, failures int, err error)

// Loop says how one worker runs.
type Loop struct {
	Name       string
	Every      time.Duration
	MaxBackoff time.Duration
	AlertAfter int
	Grace      time.Duration
	Log        *zap.Logger
	Alert      Alerter
}

// Run calls round every Every until ctx ends, backing off after failures and alerting on a long run of them.
func (l Loop) Run(ctx context.Context, round func(context.Context) error) {
	log := l.Log
	if log == nil {
		log = zap.NewNop()
	}
	log = log.With(zap.String("worker", l.Name))
	alertAfter := l.AlertAfter
	if alertAfter <= 0 {
		alertAfter = defaultAlertAfter
	}
	failures := 0
	for ctx.Err() == nil {
		err := l.runRound(ctx, round)
		switch {
		case ctx.Err() != nil:
			return
		case err == nil:
			if failures >= alertAfter {
				log.Info("worker recovered", zap.Int("failed_rounds", failures))
			}
			failures = 0
		default:
			failures++
			log.Error("worker round failed", zap.Int("failures_in_a_row", failures), zap.Error(err))
			if failures == alertAfter && l.Alert != nil {
				l.Alert(ctx, l.Name, failures, err)
			}
		}
		if !sleep(ctx, l.wait(failures)) {
			return
		}
	}
}

// wait returns how long to rest before the next round: Every after a success, doubling per failure up to MaxBackoff, plus jitter.
func (l Loop) wait(failures int) time.Duration {
	d := l.Every
	if d <= 0 {
		d = time.Second
	}
	limit := l.MaxBackoff
	if limit < d {
		limit = d * 32
	}
	return Jitter(Backoff(d, limit, failures))
}

// Jitter returns d plus up to a fifth of d more at random, so replicas that failed together do not retry together.
func Jitter(d time.Duration) time.Duration {
	return d + time.Duration(rand.Int64N(int64(d)/5+1))
}

// Backoff returns the wait after the given number of failures in a row: first, doubled per failure after the first, at most limit.
func Backoff(first, limit time.Duration, failures int) time.Duration {
	d := first
	for i := 1; i < failures && d > 0 && d < limit; i++ {
		d *= 2
	}
	return min(d, limit)
}

// runRound runs one round on a context that outlives ctx by Grace, so a stop signal does not cut a send in half.
func (l Loop) runRound(ctx context.Context, round func(context.Context) error) error {
	if l.Grace <= 0 {
		return safeRound(ctx, round)
	}
	rc, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	stop := context.AfterFunc(ctx, func() { time.AfterFunc(l.Grace, cancel) })
	defer stop()
	return safeRound(rc, round)
}

// safeRound runs one round and turns a panic into an error.
func safeRound(ctx context.Context, round func(context.Context) error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("worker: round panicked: %v", r)
		}
	}()
	return round(ctx)
}

// sleep waits for d or until ctx ends, and reports whether the full wait passed.
func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
