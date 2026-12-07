package pqtls

import (
	"context"
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// TestConfig checks the shared setting offers the hybrid groups, keeps classical fallbacks and hands out copies.
func TestConfig(t *testing.T) {
	c := Config("example.com")
	if c.MinVersion != tls.VersionTLS12 || c.ServerName != "example.com" {
		t.Fatalf("unexpected config %+v", c)
	}
	for _, g := range []tls.CurveID{tls.X25519MLKEM768, tls.SecP256r1MLKEM768, tls.X25519} {
		if !slices.Contains(c.CurvePreferences, g) {
			t.Fatalf("group %s missing", g)
		}
	}
	c.CurvePreferences[0] = tls.CurveP521
	if Groups[0] != tls.X25519MLKEM768 {
		t.Fatal("Config must return a copy of the groups")
	}
	if got := Transport().TLSClientConfig.CurvePreferences; !slices.Contains(got, tls.X25519MLKEM768) {
		t.Fatalf("transport groups = %v", got)
	}
	if Transport() != Transport() {
		t.Fatal("transport must be shared")
	}
	if cl := Client(time.Second); cl.Timeout != time.Second || cl.Transport != Transport() {
		t.Fatalf("unexpected client %+v", cl)
	}
	if !PostQuantum(tls.X25519MLKEM768) || PostQuantum(tls.X25519) {
		t.Fatal("PostQuantum misclassifies groups")
	}
}

// TestProbe checks a hybrid server is reported post-quantum, a classical-only one is not, and http is skipped.
func TestProbe(t *testing.T) {
	newServer := func(t *testing.T, groups ...tls.CurveID) *httptest.Server {
		t.Helper()
		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		srv.TLS = &tls.Config{CurvePreferences: groups}
		srv.StartTLS()
		t.Cleanup(srv.Close)
		return srv
	}
	trusting := func(srv *httptest.Server) func(string) *tls.Config {
		return func(host string) *tls.Config {
			c := Config(host)
			c.RootCAs = srv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
			return c
		}
	}
	hybrid := newServer(t)
	res, err := probe(context.Background(), hybrid.URL, trusting(hybrid))
	if err != nil {
		t.Fatal(err)
	}
	if !res.PostQuantum || res.Group != tls.X25519MLKEM768 || res.Version != "TLS 1.3" {
		t.Fatalf("hybrid server result %+v", res)
	}
	classical := newServer(t, tls.X25519)
	res, err = probe(context.Background(), classical.URL, trusting(classical))
	if err != nil {
		t.Fatal(err)
	}
	if res.PostQuantum || res.Group != tls.X25519 {
		t.Fatalf("classical server result %+v", res)
	}
	if _, err := Probe(context.Background(), "http://example.com"); err == nil {
		t.Fatal("plain http must not be probed")
	}
}

// TestReport checks failures are logged as warnings with only the host, and plain http upstreams are skipped.
func TestReport(t *testing.T) {
	core, logs := observer.New(zapcore.InfoLevel)
	Report(context.Background(), zap.New(core), map[string]string{
		"down":  "https://127.0.0.1:1/path?api_key=secret",
		"plain": "http://127.0.0.1:1",
		"empty": "",
	})
	entries := logs.All()
	if len(entries) != 1 || entries[0].Level != zapcore.WarnLevel {
		t.Fatalf("expected one warning, got %+v", entries)
	}
	for _, f := range entries[0].Context {
		if strings.Contains(f.String, "secret") {
			t.Fatal("probe log leaked the address query")
		}
	}
}
