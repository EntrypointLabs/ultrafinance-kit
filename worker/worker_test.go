// Tests for the worker loop: rounds repeat, failures back off and alert once, panics are survived, and the loop
// stops promptly when its context ends. Backoff is checked on its own for its doubling and its cap.

package worker

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestLoopAlertsOnceAndSurvivesPanics fails and panics a few rounds in a row, then recovers.
func TestLoopAlertsOnceAndSurvivesPanics(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var rounds, alerts atomic.Int32
	l := Loop{
		Name: "test", Every: time.Millisecond, MaxBackoff: 4 * time.Millisecond, AlertAfter: 3,
		Alert: func(context.Context, string, int, error) { alerts.Add(1) },
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		l.Run(ctx, func(context.Context) error {
			n := rounds.Add(1)
			switch {
			case n == 2:
				panic("boom")
			case n <= 5:
				return errors.New("provider down")
			case n >= 10:
				cancel()
			}
			return nil
		})
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("loop did not stop")
	}
	require.EqualValues(t, 1, alerts.Load())
	require.GreaterOrEqual(t, rounds.Load(), int32(10))
}

// TestWaitBacksOffWithCap doubles the wait per failure and never passes the cap plus its jitter.
func TestWaitBacksOffWithCap(t *testing.T) {
	l := Loop{Every: 100 * time.Millisecond, MaxBackoff: time.Second}
	require.Less(t, l.wait(0), 121*time.Millisecond)
	require.GreaterOrEqual(t, l.wait(3), 400*time.Millisecond)
	for f := range 20 {
		require.LessOrEqual(t, l.wait(f), 1200*time.Millisecond)
	}
}

// TestJitterAddsUpToAFifth checks Jitter adds between nothing and a fifth of d, reaching both ends, and leaves zero alone.
func TestJitterAddsUpToAFifth(t *testing.T) {
	require.Zero(t, Jitter(0))
	require.Equal(t, 4*time.Nanosecond, Jitter(4*time.Nanosecond))
	seen := map[time.Duration]bool{}
	for range 1000 {
		got := Jitter(10 * time.Nanosecond)
		require.GreaterOrEqual(t, got, 10*time.Nanosecond)
		require.LessOrEqual(t, got, 12*time.Nanosecond)
		seen[got] = true
	}
	require.Len(t, seen, 3)
	for range 1000 {
		got := Jitter(time.Minute)
		require.GreaterOrEqual(t, got, time.Minute)
		require.LessOrEqual(t, got, time.Minute+12*time.Second)
	}
}

// TestBackoffDoublesUpToLimit checks the wait starts at first, doubles per further failure and stops at limit.
func TestBackoffDoublesUpToLimit(t *testing.T) {
	require.Equal(t, 30*time.Second, Backoff(30*time.Second, time.Hour, 0))
	require.Equal(t, 30*time.Second, Backoff(30*time.Second, time.Hour, 1))
	require.Equal(t, time.Minute, Backoff(30*time.Second, time.Hour, 2))
	require.Equal(t, 4*time.Minute, Backoff(time.Minute, time.Hour, 3))
	require.Equal(t, time.Hour, Backoff(30*time.Second, time.Hour, 1000))
	require.Equal(t, time.Minute, Backoff(2*time.Minute, time.Minute, 1))
	require.Zero(t, Backoff(0, time.Hour, 5))
}

// TestLoopStopsOnCancel returns as soon as the context ends, even mid-wait.
func TestLoopStopsOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		Loop{Name: "idle", Every: time.Hour}.Run(ctx, func(context.Context) error { return nil })
	}()
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("loop kept waiting after cancel")
	}
}

// TestGraceLetsARoundFinish keeps a running round's context alive for Grace after a stop, then cancels it.
func TestGraceLetsARoundFinish(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var finished, cutShort atomic.Bool
	done := make(chan struct{})
	go func() {
		defer close(done)
		Loop{Name: "grace", Every: time.Hour, Grace: 200 * time.Millisecond}.Run(ctx, func(rc context.Context) error {
			cancel()
			select {
			case <-time.After(50 * time.Millisecond):
				finished.Store(rc.Err() == nil)
			case <-rc.Done():
				cutShort.Store(true)
			}
			return nil
		})
	}()
	<-done
	require.True(t, finished.Load())
	require.False(t, cutShort.Load())
}
