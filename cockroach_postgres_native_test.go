// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package migrate_test

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"net"
	"os"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

// This is intentionally the public PostgreSQL composition against CockroachDB,
// not a native CockroachDB executor. A successful no-op compatibility function
// must never be mistaken for cross-session exclusion by the migration runner.
func TestCockroachPostgresNativeRejectsNoOpAdvisoryLock(t *testing.T) {
	dsn := os.Getenv("GOMIGRATE_TEST_COCKROACH_DSN")
	if dsn == "" {
		t.Skip("GOMIGRATE_TEST_COCKROACH_DSN not set for the owned local fixture")
	}
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil || cfg.Database == "" || !cockroachFixtureLoopback(cfg.Host) {
		t.Fatal("CockroachDB lock proof requires a valid explicit database on a numeric loopback fixture")
	}
	for _, fallback := range cfg.Fallbacks {
		if !cockroachFixtureLoopback(fallback.Host) {
			t.Fatal("CockroachDB lock proof refuses non-loopback fallback routes")
		}
	}
	var entropy [16]byte
	if _, err := rand.Read(entropy[:]); err != nil {
		t.Fatal("cannot generate isolated lock-proof identifiers")
	}
	token := hex.EncodeToString(entropy[:])
	history, application := "gm_crdb_history_"+token, "gm_crdb_app_"+token
	var key int64
	for _, b := range entropy[:7] {
		key = key<<8 | int64(b)
	}
	key |= 1
	t.Logf("project=go-migrate owner=%s run=%s resources=three private SQL sessions; expected absent tables=%s,%s; termination=test completion/failure closes sessions; unexpected tables retained", t.Name(), token, history, application)
	db := sql.OpenDB(stdlib.GetConnector(*cfg))
	db.SetMaxOpenConns(3)
	db.SetMaxIdleConns(3)
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error("close private CockroachDB test pool failed")
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	var version, database, schema string
	if err := db.QueryRowContext(ctx, "SELECT version(), current_database(), current_schema()").Scan(&version, &database, &schema); err != nil || !strings.Contains(version, "CockroachDB") || database != cfg.Database || !cockroachFixtureIdentifier(schema) {
		t.Fatal("cannot certify the local CockroachDB target and current schema")
	}
	assertAbsent := func(ctx context.Context) {
		t.Helper()
		var count int
		if err := db.QueryRowContext(ctx, "SELECT count(*) FROM information_schema.tables WHERE table_catalog = current_database() AND table_schema = $1 AND table_name IN ($2, $3)", schema, history, application).Scan(&count); err != nil {
			t.Error("cannot verify physical absence of isolated lock-proof tables")
		} else if count != 0 {
			t.Error("PostgreSQL migration path created an isolated table on CockroachDB; retained for owner inspection")
		}
	}
	assertAbsent(ctx)
	if t.Failed() {
		return
	}
	t.Cleanup(func() {
		verify, stop := context.WithTimeout(context.Background(), 15*time.Second)
		defer stop()
		assertAbsent(verify)
	})
	first, err := db.Conn(ctx)
	if err != nil {
		t.Fatal("reserve first independent SQL session failed")
	}
	t.Cleanup(func() {
		if err := first.Close(); err != nil {
			t.Error("close first SQL session failed")
		}
	})
	second, err := db.Conn(ctx)
	if err != nil {
		t.Fatal("reserve second independent SQL session failed")
	}
	t.Cleanup(func() {
		if err := second.Close(); err != nil {
			t.Error("close second SQL session failed")
		}
	})
	for i, conn := range []*sql.Conn{first, second} {
		var acquired bool
		if err := conn.QueryRowContext(ctx, "SELECT pg_try_advisory_lock($1)", key).Scan(&acquired); err != nil || !acquired {
			t.Fatalf("CockroachDB no-op advisory lock proof failed on independent session %d", i+1)
		}
	}
	t.Log("both independently pinned SQL sessions accepted the same advisory-lock key simultaneously")
	name := `"` + schema + `"."` + application + `"`
	m, err := migrate.New(db, "postgres", migrate.WithTable(schema+"."+history), migrate.WithFS(fstest.MapFS{
		"001_lock_proof.sql": {Data: []byte("-- +migrate Up\nCREATE TABLE " + name + " (id INT PRIMARY KEY);\n-- +migrate Down\nDROP TABLE " + name + ";")},
	}))
	if err != nil {
		t.Fatal("build public PostgreSQL migration composition failed")
	}
	if _, err := m.Up(ctx); !errors.Is(err, migrate.ErrUnsupportedDialect) {
		t.Fatal("PostgreSQL Up did not reject CockroachDB before history or application DDL")
	}
	assertAbsent(ctx)
}

func cockroachFixtureLoopback(host string) bool {
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func cockroachFixtureIdentifier(name string) bool {
	if name == "" || len(name) > 63 {
		return false
	}
	for _, c := range name {
		if c != '_' && (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') {
			return false
		}
	}
	return true
}
