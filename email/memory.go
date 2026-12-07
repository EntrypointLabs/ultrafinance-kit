// Provides the in-memory Sender that tests and local runs use instead of a real provider. It keeps every
// accepted message for later inspection and treats retry keys the way Resend does: a repeat returns the
// first ID without recording again, and a key reused for a different message is refused.

package email

import (
	"context"
	"fmt"
	"reflect"
	"sync"
)

// memoryDelivery is a message the in-memory sender accepted and the ID it gave back.
type memoryDelivery struct {
	msg Message
	id  string
}

// MemorySender keeps accepted emails in memory instead of sending them, so tests can check what was sent.
type MemorySender struct {
	mu         sync.Mutex
	err        error
	messages   []Message
	deliveries map[string]memoryDelivery
}

// NewMemorySender creates an empty in-memory sender for tests and local runs.
func NewMemorySender() *MemorySender {
	return &MemorySender{deliveries: map[string]memoryDelivery{}}
}

// Send records the message once per key, answers a repeat with the first ID and refuses a key reused for another message.
func (s *MemorySender) Send(_ context.Context, msg Message) (string, error) {
	if err := msg.validate(); err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return "", s.err
	}
	earlier, ok := s.deliveries[msg.IdempotencyKey]
	if ok && !reflect.DeepEqual(earlier.msg, msg) {
		return "", fmt.Errorf("%w: %w", ErrRefused, ErrIdempotencyKeyReused)
	}
	if ok {
		return earlier.id, nil
	}
	id := fmt.Sprintf("memory-%d", len(s.messages)+1)
	s.messages = append(s.messages, msg)
	s.deliveries[msg.IdempotencyKey] = memoryDelivery{msg: msg, id: id}
	return id, nil
}

// Messages returns a copy of every message accepted so far, oldest first.
func (s *MemorySender) Messages() []Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Message{}, s.messages...)
}

// FailWith makes every later Send return the given error, or work again when given nil.
func (s *MemorySender) FailWith(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.err = err
}
