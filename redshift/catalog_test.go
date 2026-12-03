// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package redshift

import (
	"errors"
	"strings"
	"testing"
	"testing/fstest"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/jackc/pgx/v5/pgconn"
)

func TestCatalogStatementCanonicalizesVersionSelectors(t *testing.T) {
	c, err := ParseCatalog(fstest.MapFS{
		"0001_items.up.sql":   {Data: []byte("CREATE TABLE items(id INTEGER)")},
		"0001_items.down.sql": {Data: []byte("DROP TABLE items")},
		"02.010_other.up.sql": {Data: []byte("CREATE TABLE other(id INTEGER)")},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range []string{"1", "0001", "01.0.00"} {
		for _, dir := range []migrate.Direction{migrate.Up, migrate.Down} {
			s, err := c.Statement(v, dir)
			if err != nil || s.Table != "items" || s.create != (dir == migrate.Up) {
				t.Fatalf("Statement(%q, %v) = %+v, %v", v, dir, s, err)
			}
		}
	}
	for _, tc := range []struct {
		selector string
		want     error
	}{
		{"bad", migrate.ErrInvalidVersion}, {"", migrate.ErrInvalidVersion}, {"1..2", migrate.ErrInvalidVersion},
		{strings.Repeat("0", 129), migrate.ErrInvalidVersion}, {"0003", migrate.ErrVersionNotFound},
		{"2.10.0", migrate.ErrIrreversible},
	} {
		if _, err := c.Statement(tc.selector, migrate.Down); !errors.Is(err, tc.want) {
			t.Errorf("Statement(%q, Down) = %v, want %v", tc.selector, err, tc.want)
		}
	}
}

func TestCatalogRejectsUnboundedOrAmbiguousSQL(t *testing.T) {
	for _, sql := range []string{
		`CREATE TABLE stage".events(id INTEGER)`,
		`CREATE TABLE "stage.events(id INTEGER)`,
		`CREATE TABLE stage."events(id INTEGER)`,
		`CREATE TABLE K.events(id INTEGER)`,
		`CREATE TABLE "stage".events"(id INTEGER)`,
		`CREATE TABLE events(id INTEGER); DROP TABLE foreign_table`,
		`CREATE TABLE events(id INTEGER DEFAULT 1)`,
		`CREATE TABLE events(id INTEGER PRIMARY KEY)`,
		`CREATE TABLE events(id INTEGER REFERENCES foreign_table)`,
		`CREATE TABLE IF NOT EXISTS events(id INTEGER)`,
		`CREATE TEMP TABLE events(id INTEGER)`,
		`CREATE EXTERNAL TABLE events(id INTEGER)`,
		`CREATE TABLE events AS SELECT 1`,
		`CREATE TABLE events(id INTEGER) DISTSTYLE AUTO`,
		`CREATE TABLE events(id VARCHAR(500))`,
		`CREATE TABLE events(id INTEGER, id INTEGER)`,
		`CREATE TABLE gomigrate_rs_control(id INTEGER)`,
		`-- +migrate NoTransaction` + "\n" + `CREATE TABLE events(id INTEGER)`,
		`/* +goose NO TRANSACTION */ CREATE TABLE events(id INTEGER)`,
		`CREATE TABLE stage.events(id INTEGER); COMMIT`,
	} {
		t.Run(sql, func(t *testing.T) {
			_, err := ParseCatalog(fstest.MapFS{"1_events.up.sql": {Data: []byte(sql)}})
			if !errors.Is(err, migrate.ErrInvalidArgument) {
				t.Fatalf("unsupported SQL admitted: %v", err)
			}
		})
	}
}

func TestCatalogQualifiedPairsAndResolvedAliasGuard(t *testing.T) {
	cat, err := ParseCatalog(fstest.MapFS{
		"1_events.up.sql":   {Data: []byte(`CREATE TABLE "stage"."events"(id INTEGER NOT NULL, message VARCHAR)`)},
		"1_events.down.sql": {Data: []byte(`DROP TABLE "stage"."events"`)},
	})
	if err != nil {
		t.Fatal(err)
	}
	up, err := cat.Statement("1", migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	canonical, err := up.SQL("stage")
	if err != nil || canonical != `CREATE TABLE "stage"."events" ("id" INTEGER NOT NULL ENCODE RAW, "message" VARCHAR ENCODE RAW) DISTSTYLE EVEN` {
		t.Fatalf("qualified canonical SQL: %q %v", canonical, err)
	}
	up.Columns[0].Name = `id"; DROP TABLE foreign_table; --`
	if _, err = up.SQL("stage"); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatalf("mutated typed statement admitted: %v", err)
	}
	if _, err = cat.Statement("1", migrate.Up); err != nil {
		t.Fatal(err)
	}
	_, db := newWire(t)
	other := testTarget()
	other.Schema = "other"
	if _, err = NewRunner(db, other, cat); !errors.Is(err, ErrConfig) {
		t.Fatalf("authored schema mismatch admitted: %v", err)
	}
	aliases, err := ParseCatalog(fstest.MapFS{
		"1_events.up.sql": {Data: []byte(`CREATE TABLE stage.events(id INTEGER)`)},
		"2_events.up.sql": {Data: []byte(`CREATE TABLE events(id INTEGER)`)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = NewRunner(db, testTarget(), aliases); !errors.Is(err, ErrConfig) {
		t.Fatalf("qualified/unqualified aliases admitted: %v", err)
	}
}

func TestErrorsAndInvalidInputsStayOfflineAndRedacted(t *testing.T) {
	w, db := newWire(t)
	r, err := NewRunner(db, testTarget(), testCatalog(t))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = r.Execute(t.Context(), migrate.Up, "invalid"); !errors.Is(err, migrate.ErrPlanChanged) || w.locks != 0 || w.ddl != 0 {
		t.Fatalf("invalid approval reached database: %v", err)
	}
	if _, _, err = r.Receipt(t.Context(), "invalid"); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatalf("invalid receipt ID: %v", err)
	}
	bad := testTarget()
	bad.RestoreGeneration = "private-key"
	if _, err = NewRunner(db, bad, testCatalog(t)); !errors.Is(err, ErrConfig) || strings.Contains(err.Error(), "private-key") {
		t.Fatalf("bad target exposed: %v", err)
	}
	raw := &pgconn.PgError{Code: "23502", Message: "private-password", Detail: "private-host", InternalQuery: "private SQL"}
	err = databaseError(t.Context(), raw)
	if !errors.Is(err, ErrDatabase) || errors.Is(err, raw) || strings.Contains(err.Error(), "private") || !strings.Contains(err.Error(), "23502") {
		t.Fatalf("driver diagnostics escaped redaction: %v", err)
	}
}

func TestBareMarkersAndChangedShapeArePreserved(t *testing.T) {
	for _, change := range []string{"bare_table_marker", "bare_control_marker", "added_column", "copied_marker_replacement"} {
		t.Run(change, func(t *testing.T) {
			w, _, r := testRunner(t)
			up, err := r.Plan(t.Context(), migrate.Up)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = r.Execute(t.Context(), migrate.Up, up.ID); err != nil {
				t.Fatal(err)
			}
			down, err := r.Plan(t.Context(), migrate.Down)
			if err != nil {
				t.Fatal(err)
			}
			want := ErrEvidence
			switch change {
			case "bare_table_marker":
				mustExec(t, w, `UPDATE rs_meta SET comment=$1 WHERE name='events'`, up.Marker)
			case "bare_control_marker":
				binding, err := r.InspectBinding(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				mustExec(t, w, `UPDATE rs_meta SET comment=$1 WHERE name='gomigrate_rs_control'`, binding.Instance)
				want = ErrControlState
			case "added_column":
				mustExec(t, w, `ALTER TABLE stage.events ADD COLUMN foreign_column INTEGER`)
			case "copied_marker_replacement":
				conn := &wireConn{w: w}
				for _, q := range []string{down.DDL, up.DDL, up.MetadataSQL} {
					if _, err := conn.ExecContext(t.Context(), q, nil); err != nil {
						t.Fatal(err)
					}
				}
			}
			before := w.ddl
			if _, err = r.Execute(t.Context(), migrate.Down, down.ID); !errors.Is(err, want) || w.ddl != before || objectCount(t, w, "events") != 1 {
				t.Fatalf("changed table was not preserved: %v", err)
			}
		})
	}
}
