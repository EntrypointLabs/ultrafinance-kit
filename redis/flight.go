package redis

import (
	"context"
	"errors"
	"sync"
)

var errFlightPanicked = errors.New("redis: loader panicked")

// flightCall tracks one load that is in progress and the result it produced.
type flightCall struct {
	done  chan struct{}
	value any
	err   error
}

// flight makes sure only one load runs per key at a time while other callers wait for its result.
type flight struct {
	mu    sync.Mutex
	calls map[string]*flightCall
}

// do runs fn for a key unless it is already running, in which case it waits and shares that result.
func (f *flight) do(ctx context.Context, key string, fn func() (any, error)) (any, error) {
	f.mu.Lock()
	if call, ok := f.calls[key]; ok {
		f.mu.Unlock()
		select {
		case <-call.done:
			return call.value, call.err
		case <-ctx.Done():
			return nil, context.Cause(ctx)
		}
	}
	if f.calls == nil {
		f.calls = make(map[string]*flightCall)
	}
	call := &flightCall{done: make(chan struct{}), err: errFlightPanicked}
	f.calls[key] = call
	f.mu.Unlock()

	defer func() {
		f.mu.Lock()
		delete(f.calls, key)
		f.mu.Unlock()
		close(call.done)
	}()

	call.value, call.err = fn()
	return call.value, call.err
}
