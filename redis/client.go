// Package redis wraps the Redis client every UltraFinance service shares, on a single node or a cluster.
package redis

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"github.com/EntrypointLabs/ultrafinance-kit/pqtls"
)

var ErrCacheMiss = errors.New("redis: cache miss")

// Config holds the settings needed to connect to Redis.
type Config struct {
	Addrs        []string
	Username     string
	Password     string
	DB           int
	TLS          bool
	Namespace    string
	DialTimeout  time.Duration
	ReadTimeout  time.Duration
	WriteTimeout time.Duration
	PoolSize     int
}

// String describes the config for logs with the password hidden.
func (c Config) String() string {
	password := ""
	if c.Password != "" {
		password = "xxxxx"
	}
	return fmt.Sprintf("redis{addrs=%s user=%s password=%s db=%d tls=%t namespace=%s}",
		strings.Join(c.Addrs, ","), c.Username, password, c.DB, c.TLS, c.Namespace)
}

// GoString describes the config the same way as String so the password stays hidden.
func (c Config) GoString() string {
	return c.String()
}

// validate checks that at least one address and a namespace are set.
func (c Config) validate() error {
	if len(c.Addrs) == 0 {
		return errors.New("redis: at least one address is required")
	}
	if c.Namespace == "" {
		return errors.New("redis: namespace is required")
	}
	return nil
}

// options turns the config into the settings the Redis library expects.
func (c Config) options() *goredis.UniversalOptions {
	opts := &goredis.UniversalOptions{
		Addrs:        c.Addrs,
		Username:     c.Username,
		Password:     c.Password,
		DB:           c.DB,
		DialTimeout:  c.DialTimeout,
		ReadTimeout:  c.ReadTimeout,
		WriteTimeout: c.WriteTimeout,
		PoolSize:     c.PoolSize,
	}
	if c.TLS {
		opts.TLSConfig = pqtls.Config("")
	}
	return opts
}

// Client is a Redis connection that keeps every key inside the service's own namespace.
type Client struct {
	rdb       goredis.UniversalClient
	namespace string
	flight    flight
}

// New checks the config, connects to Redis and makes sure the server answers.
func New(ctx context.Context, cfg Config) (*Client, error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	rdb := goredis.NewUniversalClient(cfg.options())
	if err := rdb.Ping(ctx).Err(); err != nil {
		return nil, errors.Join(fmt.Errorf("redis: ping: %w", err), rdb.Close())
	}
	return &Client{rdb: rdb, namespace: cfg.Namespace}, nil
}

// key adds the client's namespace in front of a key name.
func (c *Client) key(key string) string {
	return c.namespace + ":" + key
}

// Raw gives direct access to the underlying Redis client without the namespace.
func (c *Client) Raw() goredis.UniversalClient {
	return c.rdb
}

// Health checks that Redis is reachable and answering.
func (c *Client) Health(ctx context.Context) error {
	if err := c.rdb.Ping(ctx).Err(); err != nil {
		return fmt.Errorf("redis: ping: %w", err)
	}
	return nil
}

// Close shuts down the connection to Redis.
func (c *Client) Close() error {
	return c.rdb.Close()
}
