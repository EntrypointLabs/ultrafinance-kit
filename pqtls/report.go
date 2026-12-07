// Startup readiness logging: Report connects once to each https upstream with the shared setting and logs the TLS
// version and key exchange group it agreed, and whether that group is post-quantum. It runs each probe with a short
// timeout, only logs, and never fails or delays startup when called with go; Probe is the single check it runs.

package pqtls

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/url"
	"sort"
	"sync"
	"time"

	"go.uber.org/zap"
)

// probeTimeout bounds one readiness connection.
const probeTimeout = 5 * time.Second

// Result is what one TLS connection agreed.
type Result struct {
	Version     string
	Group       tls.CurveID
	PostQuantum bool
}

// Probe opens one TLS connection to the host of rawURL with the shared setting and returns what was agreed.
func Probe(ctx context.Context, rawURL string) (Result, error) {
	return probe(ctx, rawURL, Config)
}

// probe opens one TLS connection to rawURL with the setting config builds for its host.
func probe(ctx context.Context, rawURL string, config func(string) *tls.Config) (Result, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return Result{}, fmt.Errorf("pqtls: parse %q: %w", rawURL, err)
	}
	if u.Scheme != "https" && u.Scheme != "wss" {
		return Result{}, errors.New("pqtls: not a TLS address")
	}
	host := u.Hostname()
	port := u.Port()
	if port == "" {
		port = "443"
	}
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	d := tls.Dialer{NetDialer: &net.Dialer{}, Config: config(host)}
	conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(host, port))
	if err != nil {
		return Result{}, fmt.Errorf("pqtls: dial %s: %w", host, err)
	}
	defer func() { _ = conn.Close() }()
	state := conn.(*tls.Conn).ConnectionState()
	return Result{Version: tls.VersionName(state.Version), Group: state.CurveID, PostQuantum: PostQuantum(state.CurveID)}, nil
}

// Report probes each named https upstream at once and logs what each agreed; plain http and empty addresses are skipped.
func Report(ctx context.Context, log *zap.Logger, upstreams map[string]string) {
	names := make([]string, 0, len(upstreams))
	for name, raw := range upstreams {
		if u, err := url.Parse(raw); err == nil && (u.Scheme == "https" || u.Scheme == "wss") {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	var wg sync.WaitGroup
	for _, name := range names {
		wg.Go(func() {
			host := hostOf(upstreams[name])
			res, err := Probe(ctx, upstreams[name])
			if err != nil {
				log.Warn("tls readiness probe failed", zap.String("upstream", name), zap.String("host", host), zap.Error(err))
				return
			}
			log.Info("tls readiness", zap.String("upstream", name), zap.String("host", host),
				zap.String("version", res.Version), zap.String("group", res.Group.String()), zap.Bool("post_quantum", res.PostQuantum))
		})
	}
	wg.Wait()
}

// hostOf returns the host of an address, never its path, query or credentials.
func hostOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Host
}
