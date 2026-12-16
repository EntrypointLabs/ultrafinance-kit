package postgres

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
	"github.com/uptrace/bun/driver/pgdriver"
	"github.com/uptrace/bun/migrate"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

// integrationConfig builds a config from POSTGRES_TEST_DSN, or skips the test when it is not set.
func integrationConfig(t *testing.T) Config {
	t.Helper()
	dsn := os.Getenv("POSTGRES_TEST_DSN")
	if dsn == "" {
		t.Skip("POSTGRES_TEST_DSN not set")
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("parse POSTGRES_TEST_DSN: %v", err)
	}
	password, _ := u.User.Password()
	return Config{
		Host:            u.Hostname(),
		Port:            u.Port(),
		User:            u.User.Username(),
		Password:        password,
		Database:        strings.TrimPrefix(u.Path, "/"),
		SSLMode:         u.Query().Get("sslmode"),
		ApplicationName: "ultrafinance-kit-test",
	}
}

// TestEndToEnd connects to a real database and checks that health and a simple query work.
func TestEndToEnd(t *testing.T) {
	db, err := New(t.Context(), integrationConfig(t), WithQueryLogger(zap.NewNop()))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	t.Run("health", func(t *testing.T) {
		if err := db.Health(t.Context()); err != nil {
			t.Fatalf("Health: %v", err)
		}
	})
	t.Run("select", func(t *testing.T) {
		var one int
		if err := db.NewSelect().ColumnExpr("1").Scan(t.Context(), &one); err != nil || one != 1 {
			t.Fatalf("select 1 = %d, %v", one, err)
		}
	})
}

// TestDSN checks that the connection string is built correctly from the settings.
func TestDSN(t *testing.T) {
	t.Parallel()
	t.Run("escapes special characters", func(t *testing.T) {
		t.Parallel()
		cfg := Config{
			Host:            "db.internal",
			User:            "app user",
			Password:        `p@ss:w/rd?#%&=+ "x"`,
			Database:        "ledger db",
			ApplicationName: "svc&name=evil",
		}
		u, err := url.Parse(cfg.DSN())
		if err != nil {
			t.Fatalf("DSN does not parse: %v", err)
		}
		password, _ := u.User.Password()
		if u.User.Username() != cfg.User || password != cfg.Password {
			t.Fatalf("credentials round trip: user=%q password=%q", u.User.Username(), password)
		}
		if u.Host != "db.internal:5432" || u.Path != "/ledger db" {
			t.Fatalf("host=%q path=%q", u.Host, u.Path)
		}
		q := u.Query()
		if q.Get("sslmode") != "verify-full" || q.Get("application_name") != cfg.ApplicationName || len(q) != 2 {
			t.Fatalf("query = %v", q)
		}
	})
	t.Run("ipv6 host", func(t *testing.T) {
		t.Parallel()
		cfg := Config{Host: "::1", Port: "6432", User: "u", Database: "d", SSLMode: "disable"}
		if got, want := cfg.DSN(), "postgres://u:@[::1]:6432/d?sslmode=disable"; got != want {
			t.Fatalf("DSN = %q, want %q", got, want)
		}
	})
}

// TestPasswordRedaction checks that the password never shows up in printed config or connection errors.
func TestPasswordRedaction(t *testing.T) {
	t.Parallel()
	t.Run("string", func(t *testing.T) {
		t.Parallel()
		cfg := Config{Host: "h", User: "u", Password: "s3cr3t!", Database: "d"}
		for _, s := range []string{cfg.String(), fmt.Sprint(cfg), fmt.Sprintf("%+v", cfg), fmt.Sprintf("%#v", cfg), fmt.Sprint(&cfg)} {
			if strings.Contains(s, "s3cr3t") {
				t.Fatalf("password leaked: %s", s)
			}
		}
		if !strings.Contains(cfg.String(), "u:xxxxx@h:5432/d") {
			t.Fatalf("String = %q", cfg.String())
		}
	})
	t.Run("ping failure", func(t *testing.T) {
		t.Parallel()
		cfg := Config{Host: "127.0.0.1", Port: "1", User: "u", Password: "s3cr3t", Database: "d", SSLMode: "disable", DialTimeout: 200 * time.Millisecond}
		_, err := New(t.Context(), cfg)
		if err == nil {
			t.Fatal("expected ping error")
		}
		if strings.Contains(err.Error(), "s3cr3t") {
			t.Fatalf("password leaked in error: %v", err)
		}
	})
}

// TestValidate checks which configs are accepted and that New refuses a bad one without crashing.
func TestValidate(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		cfg     Config
		wantErr bool
	}{
		{name: "valid", cfg: Config{Host: "h", User: "u", Database: "d"}},
		{name: "missing host", cfg: Config{User: "u", Database: "d"}, wantErr: true},
		{name: "missing user", cfg: Config{Host: "h", Database: "d"}, wantErr: true},
		{name: "missing database", cfg: Config{Host: "h", User: "u"}, wantErr: true},
		{name: "bad sslmode", cfg: Config{Host: "h", User: "u", Database: "d", SSLMode: "sometimes"}, wantErr: true},
		{name: "require skips server checks", cfg: Config{Host: "h", User: "u", Database: "d", SSLMode: "require"}, wantErr: true},
		{name: "prefer skips server checks", cfg: Config{Host: "h", User: "u", Database: "d", SSLMode: "prefer"}, wantErr: true},
		{name: "verify-full", cfg: Config{Host: "h", User: "u", Database: "d", SSLMode: "verify-full"}},
		{name: "disable", cfg: Config{Host: "h", User: "u", Database: "d", SSLMode: "disable"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := tt.cfg.withDefaults().validate()
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
	t.Run("new rejects invalid config", func(t *testing.T) {
		t.Parallel()
		if _, err := New(t.Context(), Config{Host: "h", User: "u", Database: "d", SSLMode: "bogus"}); err == nil {
			t.Fatal("expected error")
		}
	})
}

// TestQueryHookLogging checks the log level and fields written for successful and failed queries, and that logged query text never carries values.
func TestQueryHookLogging(t *testing.T) {
	t.Parallel()
	db := bun.NewDB(sql.OpenDB(pgdriver.NewConnector(pgdriver.WithAddr("127.0.0.1:1"))), pgdialect.New())
	t.Cleanup(func() { _ = db.Close() })
	tests := []struct {
		name      string
		logQuery  bool
		err       error
		wantLevel zapcore.Level
		wantQuery bool
	}{
		{name: "success hides query", wantLevel: zapcore.DebugLevel},
		{name: "query text opt-in", logQuery: true, wantLevel: zapcore.DebugLevel, wantQuery: true},
		{name: "failure", err: errors.New("boom"), wantLevel: zapcore.ErrorLevel},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			core, logs := observer.New(zapcore.DebugLevel)
			hook := &queryHook{logger: zap.New(core), logQuery: tt.logQuery}
			event := &bun.QueryEvent{
				IQuery:    db.NewSelect().Table("account").Column("id").Where("email = ?", "secret-value"),
				Query:     `SELECT "id" FROM "account" WHERE (email = 'secret-value')`,
				StartTime: time.Now(),
				Err:       tt.err,
			}
			hook.AfterQuery(hook.BeforeQuery(t.Context(), event), event)

			entries := logs.All()
			if len(entries) != 1 {
				t.Fatalf("entries = %d", len(entries))
			}
			entry := entries[0]
			if entry.Level != tt.wantLevel {
				t.Fatalf("level = %s", entry.Level)
			}
			fields := entry.ContextMap()
			if fields["operation"] != "SELECT" {
				t.Fatalf("fields = %v", fields)
			}
			query, ok := fields["query"].(string)
			if ok != tt.wantQuery {
				t.Fatalf("query field present=%v, want %v", ok, tt.wantQuery)
			}
			if strings.Contains(query, "secret-value") || (ok && !strings.Contains(query, "email = ?")) {
				t.Fatalf("query logged as %q, want the text without its values", query)
			}
		})
	}
}

// TestMigrateOnceAcrossReplicas starts five replicas migrating the same database at once and proves the files run once.
func TestMigrateOnceAcrossReplicas(t *testing.T) {
	db, err := New(t.Context(), integrationConfig(t), WithQueryLogger(zap.NewNop()))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	suffix := strings.ToLower(rand.Text())
	hits, records, locks := "mt_hits_"+suffix, "mt_records_"+suffix, "mt_locks_"+suffix
	t.Cleanup(func() {
		for _, table := range []string{hits, records, locks} {
			_, _ = db.ExecContext(context.Background(), "drop table if exists "+table)
		}
	})
	files := fstest.MapFS{
		"20260101000000_hits.up.sql":   {Data: []byte("create table " + hits + " (id int);")},
		"20260101000100_insert.up.sql": {Data: []byte("insert into " + hits + " values (1);")},
	}
	var after atomic.Int32
	errs := make([]error, 5)
	var wg sync.WaitGroup
	for i := range errs {
		list := migrate.NewMigrations()
		if err := list.Discover(files); err != nil {
			t.Fatalf("discover: %v", err)
		}
		m := migrate.NewMigrator(db.DB, list, migrate.WithTableName(records), migrate.WithLocksTableName(locks))
		wg.Go(func() {
			_, errs[i] = Migrate(t.Context(), db.DB, "migrate-test:"+suffix, m, func(context.Context) error {
				after.Add(1)
				return nil
			})
		})
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatalf("Migrate: %v", err)
		}
	}
	var rows, applied int
	if err := db.NewSelect().Table(hits).ColumnExpr("count(*)").Scan(t.Context(), &rows); err != nil || rows != 1 {
		t.Fatalf("insert ran %d times: %v", rows, err)
	}
	if err := db.NewSelect().Table(records).ColumnExpr("count(*)").Scan(t.Context(), &applied); err != nil || applied != 2 {
		t.Fatalf("%d migrations recorded: %v", applied, err)
	}
	if after.Load() != 5 {
		t.Fatalf("follow-up ran %d times, want once per replica", after.Load())
	}
}

// TestMigrateAfterCrashedRun leaves bun's lock row behind as a crashed migrator would and proves the next start still migrates.
func TestMigrateAfterCrashedRun(t *testing.T) {
	db, err := New(t.Context(), integrationConfig(t), WithQueryLogger(zap.NewNop()))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	suffix := strings.ToLower(rand.Text())
	hits, records, locks := "mc_hits_"+suffix, "mc_records_"+suffix, "mc_locks_"+suffix
	t.Cleanup(func() {
		for _, table := range []string{hits, records, locks} {
			_, _ = db.ExecContext(context.Background(), "drop table if exists "+table)
		}
	})
	list := migrate.NewMigrations()
	if err := list.Discover(fstest.MapFS{"20260101000000_hits.up.sql": {Data: []byte("create table " + hits + " (id int);")}}); err != nil {
		t.Fatalf("discover: %v", err)
	}
	m := migrate.NewMigrator(db.DB, list, migrate.WithTableName(records), migrate.WithLocksTableName(locks))
	if err := m.Init(t.Context()); err != nil {
		t.Fatalf("init: %v", err)
	}
	if err := m.Lock(t.Context()); err != nil {
		t.Fatalf("leave stale lock: %v", err)
	}
	if _, err := Migrate(t.Context(), db.DB, "migrate-crash:"+suffix, m, nil); err != nil {
		t.Fatalf("Migrate after a crashed run: %v", err)
	}
	var applied int
	if err := db.NewSelect().Table(records).ColumnExpr("count(*)").Scan(t.Context(), &applied); err != nil || applied != 1 {
		t.Fatalf("%d migrations recorded: %v", applied, err)
	}
}

// TestHybridGroups checks a TLS sslmode gets the post-quantum groups and sslmode=disable stays without TLS.
func TestHybridGroups(t *testing.T) {
	for _, mode := range []string{"require", "verify-full", "disable"} {
		c := pgdriver.NewConnector(pgdriver.WithDSN("postgres://u:p@db.internal:5432/d?sslmode="+mode), withHybridGroups).Config()
		if mode == "disable" {
			if c.TLSConfig != nil {
				t.Fatal("sslmode=disable must not use TLS")
			}
			continue
		}
		if !slices.Contains(c.TLSConfig.CurvePreferences, tls.X25519MLKEM768) || c.TLSConfig.MinVersion != tls.VersionTLS12 {
			t.Fatalf("%s: tls config %+v", mode, c.TLSConfig)
		}
	}
}

// TestReadParts checks that rows come back by part name, that JSON stays JSON, numbers and addresses stay text with every digit, other bytes become hex and an empty part is an empty list.
func TestReadParts(t *testing.T) {
	db, err := New(t.Context(), integrationConfig(t))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	got, err := ReadParts(t.Context(), db.DB, []Part{
		{Name: "one", Query: `select ?::int as n, '{"a":1}'::jsonb as doc, '\x0a0b'::bytea as raw, 'x' as t, 12.5::numeric as amount, 123456789012345678901234567890::numeric(78,0) as big, '203.0.113.5'::inet as ip`, Args: []any{7}},
		{Name: "none", Query: `select 1 as n where false`},
	})
	if err != nil {
		t.Fatalf("ReadParts: %v", err)
	}
	if len(got["none"]) != 0 || got["none"] == nil {
		t.Fatalf("empty part = %#v, want an empty list", got["none"])
	}
	raw, err := json.Marshal(got["one"])
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	want := `[{"amount":"12.5","big":"123456789012345678901234567890","doc":{"a":1},"ip":"203.0.113.5","n":7,"raw":"0a0b","t":"x"}]`
	if string(raw) != want {
		t.Fatalf("rows = %s, want %s", raw, want)
	}
}
