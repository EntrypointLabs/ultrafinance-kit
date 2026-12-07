package task

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"github.com/hibiken/asynq"
)

var ErrEmptyIdempotencyKey = errors.New("task: idempotency key is empty")

// Option is a setting applied to a background job when it is created or queued.
type Option func(typeName string) (asynq.Option, error)

// Queue puts the job on the named queue.
func Queue(name string) Option { return fixed(asynq.Queue(name)) }

// MaxRetry sets how many times a failed job is tried again.
func MaxRetry(n int) Option { return fixed(asynq.MaxRetry(n)) }

// Timeout sets how long one run of the job may take.
func Timeout(d time.Duration) Option { return fixed(asynq.Timeout(d)) }

// Deadline sets the time by which the job must finish.
func Deadline(t time.Time) Option { return fixed(asynq.Deadline(t)) }

// ProcessIn delays the job by the given amount of time.
func ProcessIn(d time.Duration) Option { return fixed(asynq.ProcessIn(d)) }

// ProcessAt schedules the job to run at the given time.
func ProcessAt(t time.Time) Option { return fixed(asynq.ProcessAt(t)) }

// Unique stops an identical job being queued again for the given time.
func Unique(ttl time.Duration) Option { return fixed(asynq.Unique(ttl)) }

// Retention keeps a finished job's record for the given time.
func Retention(d time.Duration) Option { return fixed(asynq.Retention(d)) }

// IdempotencyKey gives the job a fixed ID from a key so the same job is never queued twice.
func IdempotencyKey(key string) Option {
	return func(typeName string) (asynq.Option, error) {
		if strings.TrimSpace(key) == "" {
			return nil, ErrEmptyIdempotencyKey
		}
		return asynq.TaskID(TaskID(typeName, key)), nil
	}
}

// TaskID builds a fixed job ID from the job type and a key.
func TaskID(typeName, key string) string {
	sum := sha256.Sum256([]byte(typeName + "\x00" + key))
	return hex.EncodeToString(sum[:])
}

// fixed wraps a ready-made queue setting as an Option.
func fixed(o asynq.Option) Option {
	return func(string) (asynq.Option, error) { return o, nil }
}

// resolve turns a list of Options into queue settings for a job type, stopping at the first error.
func resolve(typeName string, opts []Option) ([]asynq.Option, error) {
	out := make([]asynq.Option, 0, len(opts))
	for _, opt := range opts {
		o, err := opt(typeName)
		if err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, nil
}
