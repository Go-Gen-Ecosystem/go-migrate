// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package config

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func TestQLSelectionKeepsNativeFileProfile(t *testing.T) {
	for _, tc := range []struct {
		db       Database
		override Overrides
		values   map[string]string
	}{
		{db: Database{Driver: QLDriver, DSN: "native.db"}},
		{db: Database{Driver: QLDriver, DSN: "old.db"}, values: map[string]string{EnvDSN: "native.db"}},
		{db: Database{Driver: QLDriver}, values: map[string]string{EnvDatabaseURL: "native.db"}},
		{values: map[string]string{EnvDriver: QLDriver}, override: Overrides{DSN: "native.db"}},
		{db: Database{Driver: QLDriver, Name: "${QL_FILENAME}"}, values: map[string]string{"QL_FILENAME": "native.db"}},
		{db: Database{Driver: QLDriver, DSN: "native.db", Name: "${UNUSED_QL_NAME}"}},
	} {
		db := tc.db
		if err := db.resolve(tc.override, false, env(tc.values), ForConnection); err != nil {
			t.Fatal(err)
		}
		want, err := filepath.Abs("native.db")
		if err != nil {
			t.Fatal(err)
		}
		if db.Driver != QLDriver || db.DSN != want || db.Name != "" {
			t.Fatalf("native QL selector lost: driver=%q path=%q", db.Driver, db.DSN)
		}
		if got, err := QLFilename(db); err != nil || got != want {
			t.Fatalf("native filename=%q err=%v", got, err)
		}
		if _, path, err := Resolve(db); !errors.Is(err, ErrQLConfig) || path != "" {
			t.Fatal("generic SQL pool accepted native QL selection")
		}
	}
}

func TestQLRejectsURIAndForeignDriverBeforeFileAccess(t *testing.T) {
	for _, db := range []Database{
		{Driver: QLDriver, DSN: "ql:///native.db"},
		{Driver: QLDriver, DSN: "ql:relative.db"},
		{Driver: QLDriver, DSN: "ql2:///native.db"},
		{Driver: QLDriver, DSN: "ql-mem:native.db"},
		{Driver: QLDriver, DSN: "memory://native.db"},
		{Driver: QLDriver, DSN: "file://native.db"},
		{Driver: QLDriver, DSN: ":memory:"},
		{Driver: QLDriver, DSN: "native.db?note=private-detail"},
		{Driver: QLDriver, DSN: "native.db#private-detail"},
		{Driver: QLDriver, DSN: "native.db", Params: map[string]string{"removeemptywal": "1"}},
		{Driver: "sqlite", DSN: "ql:///native.db"},
		{Driver: "sqlite", DSN: "ql2:malformed.db"},
		{Driver: "postgres", Name: "ql:///native.db"},
	} {
		if path, err := QLFilename(db); !errors.Is(err, ErrQLConfig) || path != "" || strings.Contains(err.Error(), "private-detail") {
			t.Fatalf("unverified QL filename=%q err=%v", path, err)
		}
		if pool, _, err := Open(t.Context(), db); !errors.Is(err, ErrQLConfig) || pool != nil {
			if pool != nil {
				_ = pool.Close()
			}
			t.Fatalf("QL selection reached generic database/sql open: %v", err)
		}
	}
}

func TestQLCanLintWithoutResolvingDatabase(t *testing.T) {
	db := Database{Driver: QLDriver, DSN: "${QL_PRIVATE_FILE}", Password: "${QL_PRIVATE_PASSWORD}"}
	lookup := func(key string) (string, bool) {
		if strings.HasPrefix(key, "QL_PRIVATE_") {
			t.Fatalf("offline QL resolved connection field %s", key)
		}
		return "", false
	}
	if err := db.resolve(Overrides{}, true, lookup, ForLint); err != nil || db.Driver != QLDriver || db.DSN != "" {
		t.Fatalf("offline QL selection failed: %v", err)
	}
}

func TestQLLikeUnusedNameDoesNotReplaceExplicitDSN(t *testing.T) {
	for _, db := range []Database{
		{Driver: "postgres", DSN: "postgres://localhost/app", Name: "ql:///unused.db"},
		{Driver: "sqlite", DSN: "ordinary.db", Name: "ql:///unused.db"},
	} {
		if qlSelected(db) {
			t.Fatal("unused Name selected the native QL profile")
		}
		name, path, err := Resolve(db)
		if err != nil || name != db.Driver || path == "" {
			t.Fatalf("unused QL-like Name rejected explicit DSN: dialect=%q error=%v", name, err)
		}
	}
}
