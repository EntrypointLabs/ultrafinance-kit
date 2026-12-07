package middleware

import (
	"context"
	"crypto/rand"
	"sync"
	"time"
)

// DefaultIdempotencyMaxEntries is how many keys the in-memory store holds by default.
const DefaultIdempotencyMaxEntries = 10_000

// memoryEntry is one stored record and the time it expires.
type memoryEntry struct {
	record    IdempotencyRecord
	expiresAt time.Time
}

// MemoryIdempotencyStore keeps request keys and answers in this process's memory, up to a fixed number.
type MemoryIdempotencyStore struct {
	mu         sync.Mutex
	maxEntries int
	now        func() time.Time
	entries    map[string]memoryEntry
	nextExpiry time.Time
}

// NewMemoryIdempotencyStore creates an empty in-memory store that holds at most maxEntries keys.
func NewMemoryIdempotencyStore(maxEntries int) *MemoryIdempotencyStore {
	return &MemoryIdempotencyStore{
		maxEntries: maxEntries,
		now:        time.Now,
		entries:    map[string]memoryEntry{},
	}
}

// Claim reserves a key for a new request, or reports whether an earlier one is running, finished or different.
func (s *MemoryIdempotencyStore) Claim(
	_ context.Context,
	key, fingerprint string,
	ttl time.Duration,
) (IdempotencyRecord, ClaimOutcome, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	entry, ok := s.entries[key]
	if ok && now.Before(entry.expiresAt) {
		return entry.record, outcomeFor(entry.record, fingerprint), nil
	}
	delete(s.entries, key)
	if len(s.entries) >= s.maxEntries && !now.Before(s.nextExpiry) {
		s.evictExpiredLocked(now)
	}
	if len(s.entries) >= s.maxEntries {
		return IdempotencyRecord{}, 0, ErrIdempotencyStoreFull
	}
	claim := IdempotencyRecord{Fingerprint: fingerprint, Token: rand.Text()}
	s.putLocked(key, claim, now.Add(ttl))
	return claim, ClaimAcquired, nil
}

// heldLocked reports whether the key is still reserved under token, and expects the lock to be held.
func (s *MemoryIdempotencyStore) heldLocked(key, token string) bool {
	entry, ok := s.entries[key]
	return ok && !entry.record.Completed && entry.record.Token == token && s.now().Before(entry.expiresAt)
}

// Complete saves the final answer for a key that is still reserved by the same claim.
func (s *MemoryIdempotencyStore) Complete(
	_ context.Context,
	key string,
	record IdempotencyRecord,
	ttl time.Duration,
) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.heldLocked(key, record.Token) {
		return ErrIdempotencyClaimLost
	}
	s.putLocked(key, record, s.now().Add(ttl))
	return nil
}

// Release forgets a key reserved by the same claim so the request can be tried again.
func (s *MemoryIdempotencyStore) Release(_ context.Context, key, token string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.heldLocked(key, token) {
		delete(s.entries, key)
	}
	return nil
}

// putLocked stores a record and remembers the soonest expiry time, and expects the lock to be held.
func (s *MemoryIdempotencyStore) putLocked(key string, record IdempotencyRecord, expiresAt time.Time) {
	if len(s.entries) == 0 || expiresAt.Before(s.nextExpiry) {
		s.nextExpiry = expiresAt
	}
	s.entries[key] = memoryEntry{record: record, expiresAt: expiresAt}
}

// evictExpiredLocked removes expired records and finds the next expiry time, and expects the lock to be held.
func (s *MemoryIdempotencyStore) evictExpiredLocked(now time.Time) {
	var next time.Time
	for key, entry := range s.entries {
		if !now.Before(entry.expiresAt) {
			delete(s.entries, key)
			continue
		}
		if next.IsZero() || entry.expiresAt.Before(next) {
			next = entry.expiresAt
		}
	}
	s.nextExpiry = next
}
