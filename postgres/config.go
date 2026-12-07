package postgres

import (
	"cmp"
	"errors"
	"fmt"
	"net"
	"net/url"
	"time"
)

// These are the connection settings used when the config leaves a value empty.
const (
	defaultPort            = "5432"
	defaultSSLMode         = "require"
	defaultMaxOpenConns    = 25
	defaultMaxIdleConns    = 10
	defaultConnMaxLifetime = 30 * time.Minute
	defaultConnMaxIdleTime = 5 * time.Minute
	defaultDialTimeout     = 5 * time.Second
	defaultReadTimeout     = 10 * time.Second
	defaultWriteTimeout    = 5 * time.Second
)

// sslModes lists the encryption modes Postgres accepts for a connection.
var sslModes = map[string]bool{
	"disable":     true,
	"allow":       true,
	"prefer":      true,
	"require":     true,
	"verify-ca":   true,
	"verify-full": true,
}

// Config holds the settings needed to connect to Postgres and size its connection pool.
type Config struct {
	Host            string
	Port            string
	User            string
	Password        string
	Database        string
	SSLMode         string
	ApplicationName string
	MaxOpenConns    int
	MaxIdleConns    int
	ConnMaxLifetime time.Duration
	ConnMaxIdleTime time.Duration
	DialTimeout     time.Duration
	ReadTimeout     time.Duration
	WriteTimeout    time.Duration
}

// withDefaults returns a copy of the config with every empty setting filled with its default.
func (c Config) withDefaults() Config {
	c.Port = cmp.Or(c.Port, defaultPort)
	c.SSLMode = cmp.Or(c.SSLMode, defaultSSLMode)
	c.MaxOpenConns = cmp.Or(c.MaxOpenConns, defaultMaxOpenConns)
	c.MaxIdleConns = cmp.Or(c.MaxIdleConns, defaultMaxIdleConns)
	c.ConnMaxLifetime = cmp.Or(c.ConnMaxLifetime, defaultConnMaxLifetime)
	c.ConnMaxIdleTime = cmp.Or(c.ConnMaxIdleTime, defaultConnMaxIdleTime)
	c.DialTimeout = cmp.Or(c.DialTimeout, defaultDialTimeout)
	c.ReadTimeout = cmp.Or(c.ReadTimeout, defaultReadTimeout)
	c.WriteTimeout = cmp.Or(c.WriteTimeout, defaultWriteTimeout)
	return c
}

// validate checks that host, user and database are set and that the encryption mode is known.
func (c Config) validate() error {
	var errs []error
	if c.Host == "" {
		errs = append(errs, errors.New("host is required"))
	}
	if c.User == "" {
		errs = append(errs, errors.New("user is required"))
	}
	if c.Database == "" {
		errs = append(errs, errors.New("database is required"))
	}
	if !sslModes[c.SSLMode] {
		errs = append(errs, fmt.Errorf("unsupported sslmode %q", c.SSLMode))
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("postgres: invalid config: %w", err)
	}
	return nil
}

// url builds the connection address from the config, filling in defaults first.
func (c Config) url() *url.URL {
	c = c.withDefaults()
	query := url.Values{}
	query.Set("sslmode", c.SSLMode)
	if c.ApplicationName != "" {
		query.Set("application_name", c.ApplicationName)
	}
	return &url.URL{
		Scheme:   "postgres",
		User:     url.UserPassword(c.User, c.Password),
		Host:     net.JoinHostPort(c.Host, c.Port),
		Path:     "/" + c.Database,
		RawQuery: query.Encode(),
	}
}

// DSN returns the full connection string, including the password.
func (c Config) DSN() string {
	return c.url().String()
}

// String describes the connection for logs with the password hidden.
func (c Config) String() string {
	return c.url().Redacted()
}

// GoString describes the config the same way as String so the password stays hidden.
func (c Config) GoString() string {
	return c.String()
}
