// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package testfixture

import (
	"context"
	"database/sql"
	"errors"
	"net"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

// Cockroach opens only the explicitly supplied loopback fixture. It neither
// provisions objects nor prints connection information or vendor errors.
func Cockroach(t *testing.T) (*sql.DB, string) {
	t.Helper()
	return loopbackPGWire(t, "GOMIGRATE_TEST_COCKROACH_DSN", "SELECT current_database() WHERE pg_catalog.version() LIKE 'CockroachDB %'")
}

// Yugabyte opens the owner's explicitly disposable loopback YSQL cluster.
func Yugabyte(t *testing.T) (*sql.DB, string) {
	t.Helper()
	if os.Getenv("GOMIGRATE_TEST_YUGABYTE_DSN") != "" && os.Getenv("GOMIGRATE_TEST_YUGABYTE_DISPOSABLE") != "1" {
		t.Fatal("YSQL conformance requires GOMIGRATE_TEST_YUGABYTE_DISPOSABLE=1")
	}
	return loopbackPGWire(t, "GOMIGRATE_TEST_YUGABYTE_DSN", "SELECT current_database() WHERE pg_catalog.version() LIKE 'PostgreSQL %-YB-%' AND EXISTS (SELECT 1 FROM pg_catalog.yb_servers())")
}

func loopbackPGWire(t *testing.T, variable, identityQuery string) (*sql.DB, string) {
	t.Helper()
	dsn := os.Getenv(variable)
	if dsn == "" {
		t.Skipf("%s not set for the owned local fixture", variable)
	}
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil || cfg.Database == "" || !pgWireLoopback(cfg.Host) {
		t.Fatal("PG-wire proof requires an explicit database on a numeric loopback fixture")
	}
	allowed := map[string]bool{net.JoinHostPort(cfg.Host, strconv.Itoa(int(cfg.Port))): true}
	for _, fallback := range cfg.Fallbacks {
		if !pgWireLoopback(fallback.Host) {
			t.Fatal("PG-wire proof refuses non-loopback fallback routes")
		}
		allowed[net.JoinHostPort(fallback.Host, strconv.Itoa(int(fallback.Port)))] = true
	}
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	cfg.DialFunc = func(ctx context.Context, network, address string) (net.Conn, error) {
		if network != "tcp" || !allowed[address] {
			return nil, errors.New("PG-wire fixture refused an unregistered connection route")
		}
		return dialer.DialContext(ctx, network, address)
	}
	db := sql.OpenDB(stdlib.GetConnector(*cfg))
	db.SetMaxOpenConns(3)
	db.SetMaxIdleConns(3)
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error("close private fixture test pool failed")
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	var database string
	if err := db.QueryRowContext(ctx, identityQuery).Scan(&database); err != nil || database != cfg.Database {
		t.Fatalf("cannot certify the local fixture identity selected by %s", variable)
	}
	return db, database
}

func pgWireLoopback(host string) bool {
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
