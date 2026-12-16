// Tally turns a stream of single failures into one notice: it counts events per key in a fixed window and says when a
// key reaches its threshold, once per window, so "sign-in codes failing" or "venue unreachable" is raised only when it
// keeps happening. Reset clears a key, for example after the next success.

package notify

import (
	"sync"
	"time"
)

// tallyEntry is one key's count and when its window began.
type tallyEntry struct {
	start time.Time
	count int
}

// Tally counts events per key and reports when a key reaches the threshold inside the window.
type Tally struct {
	threshold int
	window    time.Duration
	now       func() time.Time

	mu      sync.Mutex
	entries map[string]*tallyEntry
}

// NewTally returns a Tally that fires when a key sees threshold events within window.
func NewTally(threshold int, window time.Duration) *Tally {
	return &Tally{threshold: max(threshold, 1), window: window, now: time.Now, entries: map[string]*tallyEntry{}}
}

// Add counts one event for key and returns the count in the current window and whether it just reached the threshold.
func (t *Tally) Add(key string) (int, bool) {
	now := t.now()
	t.mu.Lock()
	defer t.mu.Unlock()
	for k, e := range t.entries {
		if now.Sub(e.start) >= t.window {
			delete(t.entries, k)
		}
	}
	e, ok := t.entries[key]
	if !ok {
		e = &tallyEntry{start: now}
		t.entries[key] = e
	}
	e.count++
	return e.count, e.count == t.threshold
}

// Since returns when the key's current window began, or the zero time when it has none.
func (t *Tally) Since(key string) time.Time {
	t.mu.Lock()
	defer t.mu.Unlock()
	if e, ok := t.entries[key]; ok {
		return e.start
	}
	return time.Time{}
}

// Reset forgets the key's count, so the next event starts a new window.
func (t *Tally) Reset(key string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.entries, key)
}
