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
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

// Cockroach opens only the explicitly supplied loopback fixture. It neither
// provisions objects nor prints connection information or vendor errors.
func Cockroach(t *testing.T) (*sql.DB, string) {
	t.Helper()
	dsn := os.Getenv("GOMIGRATE_TEST_COCKROACH_DSN")
	if dsn == "" {
		t.Skip("GOMIGRATE_TEST_COCKROACH_DSN not set for the owned local fixture")
	}
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil || cfg.Database == "" || !cockroachLoopback(cfg.Host) {
		t.Fatal("CockroachDB proof requires an explicit database on a numeric loopback fixture")
	}
	allowed := map[string]bool{net.JoinHostPort(cfg.Host, strconv.Itoa(int(cfg.Port))): true}
	for _, fallback := range cfg.Fallbacks {
		if !cockroachLoopback(fallback.Host) {
			t.Fatal("CockroachDB proof refuses non-loopback fallback routes")
		}
		allowed[net.JoinHostPort(fallback.Host, strconv.Itoa(int(fallback.Port)))] = true
	}
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	cfg.DialFunc = func(ctx context.Context, network, address string) (net.Conn, error) {
		if network != "tcp" || !allowed[address] {
			return nil, errors.New("CockroachDB fixture refused an unregistered connection route")
		}
		return dialer.DialContext(ctx, network, address)
	}
	db := sql.OpenDB(stdlib.GetConnector(*cfg))
	db.SetMaxOpenConns(3)
	db.SetMaxIdleConns(3)
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error("close private CockroachDB test pool failed")
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	var version, database string
	if err := db.QueryRowContext(ctx, "SELECT pg_catalog.version(), current_database()").Scan(&version, &database); err != nil || !strings.HasPrefix(version, "CockroachDB ") || database != cfg.Database {
		t.Fatal("cannot certify the local CockroachDB fixture identity")
	}
	return db, database
}

func cockroachLoopback(host string) bool {
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
