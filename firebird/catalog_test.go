// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package firebird_test

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"testing"
	"testing/fstest"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/firebird"
)

func TestCatalogBindsVersionToFirebirdSQL(t *testing.T) {
	const canonical = `CREATE TABLE "VISITS" ("ID" BIGINT NOT NULL, "SeenAt" TIMESTAMP, PRIMARY KEY ("ID"))`
	files := fstest.MapFS{
		"nested/001_visits.up.sql":   {Data: []byte(`create table visits (id bigint primary key, "SeenAt" timestamp)`)},
		"nested/001_visits.down.sql": {Data: []byte("drop table VISITS;")},
		"10_visits_mixed.up.sql":     {Data: []byte(`CREATE TABLE "visits" (id INTEGER PRIMARY KEY)`)},
	}
	catalog, err := firebird.ParseCatalog(files)
	if err != nil {
		t.Fatal(err)
	}
	items := catalog.Migrations()
	sum := sha256.Sum256([]byte(canonical))
	if len(items) != 2 || items[0].Version != "1" || items[1].Version != "10" ||
		items[0].Checksum != hex.EncodeToString(sum[:]) || !items[0].Reversible || items[1].Reversible ||
		items[0].Source != "nested/001_visits.up.sql | nested/001_visits.down.sql" {
		t.Fatalf("unexpected catalog metadata: %+v", items)
	}
	up, err := catalog.Statement("01", migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	if sql, err := up.SQL(); err != nil || sql != canonical {
		t.Fatalf("up SQL = %q, error %v", sql, err)
	}
	down, err := catalog.Statement("1", migrate.Down)
	if err != nil {
		t.Fatal(err)
	}
	if sql, err := down.SQL(); err != nil || sql != `DROP TABLE "VISITS"` {
		t.Fatalf("down SQL = %q, error %v", sql, err)
	}
	items[0].Version = "999"
	up.Columns[0].Type = "DATE"
	unchanged, err := catalog.Statement("1", migrate.Up)
	if err != nil || unchanged.Columns[0].Type != "BIGINT" || catalog.Migrations()[0].Version != "1" {
		t.Fatal("caller mutated the compiled catalog")
	}
	for _, tc := range []struct {
		version string
		dir     migrate.Direction
		want    error
	}{
		{"1", migrate.Direction(7), migrate.ErrInvalidArgument},
		{"invalid", migrate.Up, migrate.ErrInvalidVersion},
		{"2", migrate.Up, migrate.ErrVersionNotFound},
		{"10", migrate.Down, migrate.ErrIrreversible},
	} {
		if _, err := catalog.Statement(tc.version, tc.dir); !errors.Is(err, tc.want) {
			t.Fatalf("select version=%q direction=%d: %v", tc.version, tc.dir, err)
		}
	}
}

func TestCatalogProtectsTablesAcrossFirebirdNameFolding(t *testing.T) {
	const up = "CREATE TABLE visits(id INTEGER PRIMARY KEY)"
	for _, tc := range []struct{ file, sql string }{
		{"2_again.up.sql", `CREATE TABLE "VISITS"(other_id INTEGER PRIMARY KEY)`},
		{"1_visits.down.sql", `DROP TABLE "visits"`},
		{"1_visits.down.sql", "RECREATE TABLE visits(id INTEGER PRIMARY KEY)"},
	} {
		_, err := firebird.ParseCatalog(fstest.MapFS{
			"1_visits.up.sql": {Data: []byte(up)},
			tc.file:           {Data: []byte(tc.sql)},
		})
		if !errors.Is(err, migrate.ErrInvalidArgument) {
			t.Fatalf("accepted incompatible file %q: %v", tc.file, err)
		}
	}
}
