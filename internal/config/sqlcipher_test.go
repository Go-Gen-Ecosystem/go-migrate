// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package config

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-gen-ecosystem/go-migrate/internal/dialect"
	"github.com/go-gen-ecosystem/go-migrate/sqlcipher"
)

func sqlcipherTestURI(t *testing.T) string {
	t.Helper()
	path, err := filepath.Abs("keyed.db")
	if err != nil {
		t.Fatal(err)
	}
	path = filepath.ToSlash(path)
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	return (&url.URL{Scheme: SQLCipherDriver, Path: path}).String()
}

func TestSQLCipherCanonicalSelectionAndKeyCapture(t *testing.T) {
	key := strings.Repeat("a", 64)
	for _, tc := range []struct {
		name      string
		db        Database
		overrides Overrides
		values    map[string]string
	}{
		{name: "explicit profile", db: Database{Driver: SQLCipherDriver, DSN: "keyed.db"}},
		{name: "name-only URI", db: Database{Name: sqlcipherTestURI(t)}},
		{name: "URI inferred", db: Database{DSN: sqlcipherTestURI(t)}},
		{name: "env bare path retains YAML profile", db: Database{Driver: SQLCipherDriver, DSN: "old.db"}, values: map[string]string{EnvDSN: "keyed.db"}},
		{name: "flag bare path retains env profile", values: map[string]string{EnvDriver: SQLCipherDriver}, overrides: Overrides{DSN: "keyed.db"}},
		{name: "ambient bare path retains YAML profile", db: Database{Driver: SQLCipherDriver}, values: map[string]string{EnvDatabaseURL: "keyed.db"}},
		{name: "selected DSN does not expand unused name", db: Database{Driver: SQLCipherDriver, DSN: "keyed.db", Name: "${UNUSED_SQLCIPHER_NAME}"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			values := map[string]string{EnvSQLCipherKey: key}
			for k, v := range tc.values {
				values[k] = v
			}
			db := tc.db
			if err := db.resolve(tc.overrides, false, env(values), ForConnection); err != nil {
				t.Fatal(err)
			}
			want, err := filepath.Abs("keyed.db")
			if err != nil {
				t.Fatal(err)
			}
			if db.Driver != SQLCipherDriver || db.DSN != want || db.Name != "" || db.sqlcipherKey == nil || db.sqlcipherKey() != key {
				t.Fatalf("keyed selector was lost before physical connection: driver=%q path=%q", db.Driver, db.DSN)
			}
			values[EnvSQLCipherKey] = strings.Repeat("b", 64)
			if db.sqlcipherKey() != key {
				t.Fatal("loaded operator key was replaced by a later lookup")
			}
			name, dsn, err := Resolve(db)
			if err != nil || name != dialect.SQLite || dsn != want || strings.Contains(dsn, key) {
				t.Fatalf("Resolve lost physical SQLite identity or leaked key: %q %q %v", name, dsn, err)
			}
			encoded, err := json.Marshal(db)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(encoded), key) || strings.Contains(fmt.Sprintf("%+v", db), key) {
				t.Fatal("resolved configuration exposed the captured key")
			}
		})
	}
	var db = Database{Driver: SQLCipherDriver, DSN: "keyed.db"}
	if err := db.resolve(Overrides{}, true, env(nil), ForDatabase); err != nil || db.sqlcipherKey == nil || db.sqlcipherKey() != "" {
		t.Fatal("absent injected key was not captured independently of ambient environment")
	}
}

func TestSQLCipherRejectsURIConflictsAndOptionsBeforeOpening(t *testing.T) {
	for _, db := range []Database{
		{Driver: SQLCipherDriver, DSN: "sqlcipher:relative.db"},
		{Driver: SQLCipherDriver, DSN: "sqlcipher:/private.db"},
		{Driver: SQLCipherDriver, DSN: "sqlcipher://host/private.db"},
		{Driver: SQLCipherDriver, DSN: "sqlcipher://user:sensitive@host/private.db"},
		{Driver: SQLCipherDriver, DSN: "sqlcipher:///private.db?key=sensitive"},
		{Driver: SQLCipherDriver, DSN: "sqlcipher:///private.db#sensitive"},
		{Driver: SQLCipherDriver, DSN: "sqlcipher:///private%3Fkey=sensitive"},
		{Driver: SQLCipherDriver, DSN: "sqlcipher:////host/private.db"},
		{Driver: SQLCipherDriver, DSN: "sqlcipher:///%2Fhost/private.db"},
		{Driver: SQLCipherDriver, DSN: "sqlcipher:///%5C%5Chost/private.db"},
		{Driver: SQLCipherDriver, DSN: `\\host\private.db`},
		{Driver: SQLCipherDriver, DSN: "file:private.db"},
		{Driver: SQLCipherDriver, DSN: "sqlite://private.db"},
		{Driver: SQLCipherDriver, DSN: ":memory:"},
		{Driver: SQLCipherDriver, DSN: "private.db?_pragma_key=sensitive"},
		{Driver: SQLCipherDriver, DSN: "private.db", Params: map[string]string{"key": "sensitive"}},
		{Driver: "sqlite", DSN: sqlcipherTestURI(t)},
		{Driver: "sqlite3-cgo", DSN: "sqlcipher:malformed.db"},
		{Driver: "postgres", Name: sqlcipherTestURI(t)},
	} {
		name, path, err := Resolve(db)
		if !errors.Is(err, sqlcipher.ErrInvalidConfig) || path != "" || strings.Contains(fmt.Sprint(err), "sensitive") {
			t.Fatalf("unsafe keyed configuration escaped validation: dialect=%q path=%q error=%v", name, path, err)
		}
		conn, _, err := Open(t.Context(), db)
		if conn != nil {
			_ = conn.Close()
			t.Fatal("invalid or foreign keyed selector opened a pool")
		}
		if !errors.Is(err, sqlcipher.ErrInvalidConfig) {
			t.Fatalf("invalid selector reached connection creation: %v", err)
		}
	}
	var nilContext context.Context
	if conn, _, err := Open(nilContext, Database{Driver: SQLCipherDriver, DSN: "private.db"}); conn != nil || !errors.Is(err, sqlcipher.ErrInvalidConfig) {
		t.Fatalf("nil context did not fail closed: %v", err)
	}
}

func TestSQLCipherPlainPercentFilenameUsesSharedLocalPathRules(t *testing.T) {
	path, err := filepath.Abs("literal%filename.db")
	if err != nil {
		t.Fatal(err)
	}
	uriPath := filepath.ToSlash(path)
	if !strings.HasPrefix(uriPath, "/") {
		uriPath = "/" + uriPath
	}
	for _, input := range []string{path, (&url.URL{Scheme: SQLCipherDriver, Path: uriPath}).String()} {
		name, got, err := Resolve(Database{Driver: SQLCipherDriver, DSN: input})
		if err != nil || name != dialect.SQLite || got != path {
			t.Fatalf("plain/URI percent filename diverged: %q %v", got, err)
		}
	}
}

func TestSQLCipherOfflineProfileNeverReadsKeyOrConnection(t *testing.T) {
	for _, use := range []Use{ForLint, ForCreate} {
		db := Database{Driver: SQLCipherDriver, DSN: "${SQLCIPHER_PRIVATE_PATH}", Password: "${SQLCIPHER_PRIVATE_PASSWORD}"}
		lookup := func(key string) (string, bool) {
			if key == EnvSQLCipherKey || strings.HasPrefix(key, "SQLCIPHER_PRIVATE_") {
				t.Fatalf("offline operation resolved private field %s", key)
			}
			return "", false
		}
		if err := db.resolve(Overrides{}, true, lookup, use); err != nil || db.Driver != SQLCipherDriver || db.DSN != "" || db.sqlcipherKey != nil {
			t.Fatalf("offline keyed selector=%q error=%v", db.Driver, err)
		}
	}
}

func TestSQLCipherLoadCarriesOnlyInjectedOperatorKey(t *testing.T) {
	t.Logf("project=go-migrate owner=%s resource=planned private configuration directory; no database connection; termination=testing cleanup", t.Name())
	dir := t.TempDir()
	t.Logf("project=go-migrate owner=%s resource=%s; termination=testing cleanup", t.Name(), dir)
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("database:\n  driver: sqlcipher\n  dsn: keyed.db\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvSQLCipherKey, strings.Repeat("e", 64))
	for _, key := range []string{"", strings.Repeat("f", 64)} {
		values := map[string]string{}
		if key != "" {
			values[EnvSQLCipherKey] = key
		}
		cfg, err := Load(path, true, Overrides{}, env(values), ForConnection)
		if err != nil || cfg.Database.Driver != SQLCipherDriver || cfg.Database.sqlcipherKey == nil || cfg.Database.sqlcipherKey() != key {
			t.Fatal("Load lost its injected key/absence before connection creation")
		}
		if strings.Contains(fmt.Sprintf("%+v", cfg), strings.Repeat("e", 64)) {
			t.Fatal("Load adopted ambient key outside its supplied lookup")
		}
	}
}
