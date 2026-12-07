package redis

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	goredis "github.com/redis/go-redis/v9"
)

// scanCount is how many keys to ask Redis for in each step when searching for keys to delete.
const scanCount = 500

// Bytes reads the raw stored value for a key, or returns ErrCacheMiss if nothing is stored.
func (c *Client) Bytes(ctx context.Context, key string) ([]byte, error) {
	data, err := c.rdb.Get(ctx, c.key(key)).Bytes()
	if errors.Is(err, goredis.Nil) {
		return nil, fmt.Errorf("%w: %s", ErrCacheMiss, key)
	}
	if err != nil {
		return nil, fmt.Errorf("redis: get %s: %w", key, err)
	}
	return data, nil
}

// Get reads a stored value and turns it back from JSON, reporting false when nothing is stored.
func Get[T any](ctx context.Context, c *Client, key string) (T, bool, error) {
	var value T
	data, err := c.Bytes(ctx, key)
	if errors.Is(err, ErrCacheMiss) {
		return value, false, nil
	}
	if err != nil {
		return value, false, err
	}
	if err := json.Unmarshal(data, &value); err != nil {
		return value, false, fmt.Errorf("redis: decode %s: %w", key, err)
	}
	return value, true, nil
}

// Set saves a value as JSON under a key and lets it expire after ttl.
func Set[T any](ctx context.Context, c *Client, key string, value T, ttl time.Duration) error {
	data, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("redis: encode %s: %w", key, err)
	}
	if err := c.rdb.Set(ctx, c.key(key), data, ttl).Err(); err != nil {
		return fmt.Errorf("redis: set %s: %w", key, err)
	}
	return nil
}

// Delete removes the given keys and does nothing when no keys are passed.
func (c *Client) Delete(ctx context.Context, keys ...string) error {
	if len(keys) == 0 {
		return nil
	}
	full := make([]string, len(keys))
	for i, key := range keys {
		full[i] = c.key(key)
	}
	if err := c.rdb.Del(ctx, full...).Err(); err != nil {
		return fmt.Errorf("redis: delete: %w", err)
	}
	return nil
}

// DeleteNamespace removes every key that starts with the given prefix, on every server in a cluster.
func (c *Client) DeleteNamespace(ctx context.Context, subPrefix string) error {
	pattern := escapeGlob(c.key(subPrefix)) + "*"
	cluster, ok := c.rdb.(*goredis.ClusterClient)
	if !ok {
		return unlinkMatching(ctx, c.rdb, pattern)
	}
	return cluster.ForEachMaster(ctx, func(ctx context.Context, node *goredis.Client) error {
		return unlinkMatching(ctx, node, pattern)
	})
}

// unlinkMatching walks through all keys matching a pattern on one server and removes them in batches.
func unlinkMatching(ctx context.Context, rdb goredis.Cmdable, pattern string) error {
	var cursor uint64
	for {
		keys, next, err := rdb.Scan(ctx, cursor, pattern, scanCount).Result()
		if err != nil {
			return fmt.Errorf("redis: scan %s: %w", pattern, err)
		}
		if err := unlinkBatch(ctx, rdb, keys); err != nil {
			return err
		}
		if next == 0 {
			return nil
		}
		cursor = next
	}
}

// unlinkBatch removes a list of keys in a single round trip to Redis.
func unlinkBatch(ctx context.Context, rdb goredis.Cmdable, keys []string) error {
	if len(keys) == 0 {
		return nil
	}
	pipe := rdb.Pipeline()
	for _, key := range keys {
		pipe.Unlink(ctx, key)
	}
	if _, err := pipe.Exec(ctx); err != nil {
		return fmt.Errorf("redis: unlink: %w", err)
	}
	return nil
}

// globEscaper marks the special search characters in a key so they are matched literally.
var globEscaper = strings.NewReplacer(`\`, `\\`, `*`, `\*`, `?`, `\?`, `[`, `\[`, `]`, `\]`)

// escapeGlob makes a text safe to use as an exact prefix in a Redis key search.
func escapeGlob(s string) string {
	return globEscaper.Replace(s)
}

// Remember returns the cached value for a key, or loads it once with fn, saves it and returns it.
func Remember[T any](ctx context.Context, c *Client, key string, ttl time.Duration, fn func(context.Context) (T, error)) (T, error) {
	value, found, err := Get[T](ctx, c, key)
	if err != nil || found {
		return value, err
	}
	shared, err := c.flight.do(ctx, key, func() (any, error) {
		loaded, err := fn(ctx)
		if err != nil {
			return nil, err
		}
		if err := Set(ctx, c, key, loaded, ttl); err != nil {
			return nil, err
		}
		return loaded, nil
	})
	if err != nil {
		var zero T
		return zero, err
	}
	return shared.(T), nil
}
