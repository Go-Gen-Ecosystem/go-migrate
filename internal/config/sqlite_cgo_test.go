//go:build cgo

// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package config

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/go-gen-ecosystem/go-migrate/internal/dialect"
)

func TestSQLiteCGORealDriverPragmas(t *testing.T) {
	for _, tc := range []struct {
		name, dsn   string
		busy        int
		foreignKeys bool
	}{
		{name: "default", dsn: ":memory:", busy: 10000},
		{name: "caller timeout alias", dsn: ":memory:?_timeout=17&_foreign_keys=on", busy: 17, foreignKeys: true},
		{name: "file URI", dsn: "file:" + filepath.ToSlash(filepath.Join(t.TempDir(), "native.db")) + "?mode=rwc&_busy_timeout=29", busy: 29},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, physical, err := Open(t.Context(), Database{Driver: SQLiteCGODriver, DSN: tc.dsn})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := db.Close(); err != nil {
					t.Error(err)
				}
			})
			if reflect.TypeOf(db.Driver()).Elem().PkgPath() != "github.com/mattn/go-sqlite3" || physical != dialect.SQLite {
				t.Fatalf("mattn selector opened %T (%s)", db.Driver(), physical)
			}
			var busy int
			if err := db.QueryRowContext(t.Context(), "PRAGMA busy_timeout").Scan(&busy); err != nil || busy != tc.busy {
				t.Fatalf("busy_timeout=%d error=%v, want %d", busy, err, tc.busy)
			}
			if tc.foreignKeys {
				var enabled int
				if err := db.QueryRowContext(t.Context(), "PRAGMA foreign_keys").Scan(&enabled); err != nil || enabled != 1 {
					t.Fatalf("caller foreign_keys=%d error=%v", enabled, err)
				}
			}
		})
	}
}

func TestSQLiteCGOConnectErrorsAreRedactedAndCancelable(t *testing.T) {
	_, _, err := Open(t.Context(), Database{Driver: SQLiteCGODriver, DSN: ":memory:?_busy_timeout=fixture-secret"})
	if err == nil || strings.Contains(err.Error(), "fixture-secret") {
		t.Fatalf("driver diagnostic was not redacted: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, _, err = Open(ctx, Database{Driver: SQLiteCGODriver, DSN: ":memory:"})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled SQLite open=%v", err)
	}
}
