// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package config

import (
	"errors"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-gen-ecosystem/go-migrate/internal/dialect"
	modernsqlite "modernc.org/sqlite"
)

func TestSQLiteCGOResolvesPhysicalDialectAndParsedOptions(t *testing.T) {
	for _, tc := range []struct {
		name                             string
		db                               Database
		prefix, busyKey, busyValue, lock string
	}{
		{name: "ordinary path", db: Database{DSN: "app.db"}, prefix: "app.db?", busyKey: "_busy_timeout", busyValue: "10000", lock: "immediate"},
		{name: "name field", db: Database{Name: "named.db"}, prefix: "named.db?", busyKey: "_busy_timeout", busyValue: "10000", lock: "immediate"},
		{name: "file URI", db: Database{DSN: "file:app.db?mode=rwc&cache=private"}, prefix: "file:app.db?mode=rwc&cache=private&", busyKey: "_busy_timeout", busyValue: "10000", lock: "immediate"},
		{name: "legacy URI prefix", db: Database{DSN: "sqlite3://app.db"}, prefix: "app.db?", busyKey: "_busy_timeout", busyValue: "10000", lock: "immediate"},
		{name: "filename substrings are not options", db: Database{DSN: "_busy_timeout_txlock.db"}, prefix: "_busy_timeout_txlock.db?", busyKey: "_busy_timeout", busyValue: "10000", lock: "immediate"},
		{name: "other values are not option keys", db: Database{DSN: "app.db?note=_busy_timeout%3D7_txlock"}, prefix: "app.db?note=_busy_timeout%3D7_txlock&", busyKey: "_busy_timeout", busyValue: "10000", lock: "immediate"},
		{name: "caller options", db: Database{DSN: "app.db?_busy_timeout=23&_txlock=exclusive&_foreign_keys=on"}, prefix: "app.db?_busy_timeout=23&_txlock=exclusive&_foreign_keys=on", busyKey: "_busy_timeout", busyValue: "23", lock: "exclusive"},
		{name: "timeout alias", db: Database{DSN: "app.db?_timeout=17"}, prefix: "app.db?_timeout=17&", busyKey: "_timeout", busyValue: "17", lock: "immediate"},
		{name: "encoded keys", db: Database{DSN: "file:app.db?%5fbusy_timeout=19&%5ftxlock=deferred"}, prefix: "file:app.db?%5fbusy_timeout=19&%5ftxlock=deferred", busyKey: "_busy_timeout", busyValue: "19", lock: "deferred"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.db.Driver = " SQLite3-CGO "
			physical, dsn, err := Resolve(tc.db)
			if err != nil || physical != dialect.SQLite || !strings.HasPrefix(dsn, tc.prefix) {
				t.Fatalf("Resolve=%s %s %v", physical, dsn, err)
			}
			_, raw, _ := strings.Cut(dsn, "?")
			query, err := url.ParseQuery(raw)
			if err != nil || len(query[tc.busyKey]) != 1 || query.Get(tc.busyKey) != tc.busyValue || len(query["_txlock"]) != 1 || query.Get("_txlock") != tc.lock {
				t.Fatalf("parsed SQLite options=%v error=%v", query, err)
			}
			if tc.busyKey == "_timeout" && query.Has("_busy_timeout") {
				t.Fatal("default overrode caller timeout alias")
			}
			if query.Has("_pragma") {
				t.Fatal("mattn selector received modernc-only pragma defaults")
			}
		})
	}
	if _, _, err := Resolve(Database{Driver: SQLiteCGODriver}); !errors.Is(err, ErrNoDatabase) {
		t.Fatalf("empty SQLite database=%v", err)
	}
	if _, _, err := Resolve(Database{Driver: SQLiteCGODriver, DSN: "app.db?note=fixture-secret%zz"}); err == nil || strings.Contains(err.Error(), "fixture-secret") {
		t.Fatalf("malformed SQLite options were not redacted: %v", err)
	}
}

func TestLegacySQLiteSelectorsStillUseModernc(t *testing.T) {
	for _, selector := range []string{"sqlite", "sqlite3"} {
		t.Run(selector, func(t *testing.T) {
			db, physical, err := Open(t.Context(), Database{Driver: selector, DSN: ":memory:"})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := db.Close(); err != nil {
					t.Error(err)
				}
			})
			if _, modern := db.Driver().(*modernsqlite.Driver); !modern || physical != dialect.SQLite {
				t.Fatalf("legacy selector changed driver: %T (%s)", db.Driver(), physical)
			}
		})
	}
}

func TestSQLiteCGOConfigurationRetainsSelectorOffline(t *testing.T) {
	cfg, err := Load(filepath.Join(t.TempDir(), "missing.yaml"), false, Overrides{Driver: SQLiteCGODriver}, env(nil), ForLint)
	if err != nil || cfg.Database.Driver != SQLiteCGODriver {
		t.Fatalf("offline selector=%+v error=%v", cfg.Database, err)
	}
	d, err := dialect.Lookup(cfg.Database.Driver)
	if err != nil || d.Name() != dialect.SQLite {
		t.Fatalf("native driver dialect=%v error=%v", d, err)
	}
}
