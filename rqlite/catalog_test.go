// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package rqlite

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/tableddl"
	_ "modernc.org/sqlite"
)

func catalogFiles(up, down string) fstest.MapFS {
	files := fstest.MapFS{"001_events.up.sql": {Data: []byte(up)}}
	if down != "" {
		files["001_events.down.sql"] = &fstest.MapFile{Data: []byte(down)}
	}
	return files
}

func TestCatalogCanonicalSQLiteMainSQLAndChecksum(t *testing.T) {
	up := `/* ordinary comment */ CREATE TABLE "Events" ("ID" INTEGER PRIMARY KEY, Payload BLOB, Score REAL, Name TEXT NOT NULL);`
	c, err := ParseCatalog(catalogFiles(up, `DROP TABLE "EVENTS";`))
	if err != nil {
		t.Fatal(err)
	}
	rows := c.Migrations()
	if len(rows) != 1 || rows[0].Version != "1" || !rows[0].Reversible || rows[0].NoTx || rows[0].Source != "001_events.up.sql | 001_events.down.sql" {
		t.Fatalf("metadata: %+v", rows)
	}
	create, err := c.Statement("01.0", migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	want := `CREATE TABLE "main"."events" ("id" INTEGER NOT NULL, "payload" BLOB, "score" REAL, "name" TEXT NOT NULL, PRIMARY KEY ("id"))`
	if got, err := create.SQL(); err != nil || got != want {
		t.Fatalf("canonical create=%q %v", got, err)
	}
	if create.Table != "events" || create.PrimaryKey != "id" || len(create.Columns) != 4 || !create.Columns[0].NotNull {
		t.Fatalf("canonical statement: %+v", create)
	}
	digest := sha256.Sum256([]byte(strings.Replace(want, `"main".`, "", 1)))
	if rows[0].Checksum != hex.EncodeToString(digest[:]) {
		t.Fatalf("checksum did not cover canonical SQL: %+v", rows[0])
	}
	drop, err := c.Statement("1", migrate.Down)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := drop.SQL(); err != nil || got != `DROP TABLE "main"."events"` {
		t.Fatalf("canonical drop=%q %v", got, err)
	}
	other, err := ParseCatalog(catalogFiles(`create table events (id integer primary key,payload blob,score real,name text not null)`, ""))
	if err != nil || other.Migrations()[0].Checksum != rows[0].Checksum {
		t.Fatalf("format, ASCII case or optional Down changed definition: %v", err)
	}
}

func TestCatalogSQLiteASCIIIdentityAndOwnership(t *testing.T) {
	for _, up := range []string{
		`CREATE TABLE "Events" ("Id" TEXT, PRIMARY KEY ("ID"))`,
		`CREATE TABLE EVENTS (ID TEXT, PRIMARY KEY (id))`,
	} {
		if _, err := ParseCatalog(catalogFiles(up, `DROP TABLE events`)); err != nil {
			t.Fatalf("ASCII identity was treated as case-sensitive: %v", err)
		}
	}
	for _, name := range []string{"sqlite_schema", "SQLITE_MASTER", "sqlite_sequence", "gomigrate_control", "GoMigrate_Table", "pragma_table_info", "main", "temp", "rowid", "_ROWID_", "OID"} {
		for _, up := range []string{
			`CREATE TABLE "` + name + `" (id INTEGER PRIMARY KEY)`,
			`CREATE TABLE events ("` + name + `" INTEGER PRIMARY KEY)`,
			`CREATE TABLE events (id INTEGER PRIMARY KEY,"` + name + `" TEXT)`,
		} {
			if _, err := ParseCatalog(catalogFiles(up, "")); !errors.Is(err, migrate.ErrInvalidArgument) {
				t.Fatalf("protected SQLite name %s admitted: %v", name, err)
			}
		}
	}
	for _, files := range []fstest.MapFS{
		{
			"1_first.up.sql":  {Data: []byte(`CREATE TABLE "Events" (id INTEGER PRIMARY KEY)`)},
			"2_second.up.sql": {Data: []byte(`CREATE TABLE "EVENTS" (id INTEGER PRIMARY KEY)`)},
		},
		catalogFiles(`CREATE TABLE events ("ID" INTEGER PRIMARY KEY, "id" TEXT)`, ""),
		catalogFiles(`CREATE TABLE events (id INTEGER PRIMARY KEY)`, `DROP TABLE other`),
	} {
		if _, err := ParseCatalog(files); !errors.Is(err, migrate.ErrInvalidArgument) {
			t.Fatalf("case-fold collision or foreign rollback admitted: %v", err)
		}
	}
}

func TestSQLiteQuotedFoldingIsAnExplicitProfileOption(t *testing.T) {
	profile := statementProfile
	profile.FoldQuotedIdentifiers = false
	profile.Identifier = func(name string) bool { return validIdentifier(asciiFold(name)) }
	parsed, ok := tableddl.Parse[Column](`CREATE TABLE "Events" ("ID" TEXT PRIMARY KEY)`, profile)
	if !ok || parsed.Table != "Events" || parsed.PrimaryKey != "ID" || parsed.Columns[0].Name != "ID" {
		t.Fatalf("default profile lost quoted case: %+v", parsed)
	}
	profile.FoldQuotedIdentifiers = true
	parsed, ok = tableddl.Parse[Column](`CREATE TABLE "Events" ("ID" TEXT, PRIMARY KEY ("Id"))`, profile)
	if !ok || parsed.Table != "events" || parsed.PrimaryKey != "id" || parsed.Columns[0].Name != "id" {
		t.Fatalf("SQLite profile lost ASCII quoted folding: %+v", parsed)
	}
	for _, comment := range []string{"-- + arithmetic means addition\n", "/* + an ordinary arithmetic symbol */", "-- liquibase is discussed here\n"} {
		if _, err := ParseCatalog(catalogFiles(comment+`CREATE TABLE events (id INTEGER PRIMARY KEY)`, "")); err != nil {
			t.Fatalf("ordinary comment treated as a directive: %q %v", comment, err)
		}
	}
	if _, err := ParseCatalog(catalogFiles(`CREATE TABLE "from" ("select" TEXT PRIMARY KEY)`, "")); err != nil {
		t.Fatalf("explicit quoted keywords rejected: %v", err)
	}
}

func TestCatalogRejectsUnsupportedGrammar(t *testing.T) {
	for _, up := range []string{
		`CREATE TABLE events (id INT PRIMARY KEY)`,
		`CREATE TABLE events (id REAL PRIMARY KEY)`,
		`CREATE TABLE events (id BLOB PRIMARY KEY)`,
		`CREATE TABLE events (id INTEGER)`,
		`CREATE TABLE events (id INTEGER PRIMARY KEY, other TEXT PRIMARY KEY)`,
		`CREATE TABLE events (id INTEGER, other TEXT, PRIMARY KEY(id,other))`,
		`CREATE TABLE main.events (id INTEGER PRIMARY KEY)`,
		`CREATE TABLE temp.events (id INTEGER PRIMARY KEY)`,
		`CREATE TEMP TABLE events (id INTEGER PRIMARY KEY)`,
		`CREATE TABLE IF NOT EXISTS events (id INTEGER PRIMARY KEY)`,
		`CREATE TABLE events (id INTEGER PRIMARY KEY AUTOINCREMENT)`,
		`CREATE TABLE events (id INTEGER PRIMARY KEY) WITHOUT ROWID`,
		`CREATE TABLE events (id INTEGER PRIMARY KEY) STRICT`,
		`CREATE TABLE events (id TEXT PRIMARY KEY COLLATE NOCASE)`,
		`CREATE TABLE events (id TEXT PRIMARY KEY, other TEXT DEFAULT 'private-value')`,
		`CREATE TABLE events (id INTEGER PRIMARY KEY); DROP TABLE other`,
		`CREATE TABLE events (id INTEGER PRIMARY KEY);;`,
		`CREATE TABLE from (id INTEGER PRIMARY KEY)`,
		`CREATE TABLE events (select INTEGER PRIMARY KEY)`,
		`-- +migrate Up` + "\n" + `CREATE TABLE events (id INTEGER PRIMARY KEY)`,
		`/* +goose Up */ CREATE TABLE events (id INTEGER PRIMARY KEY)`,
		`--liquibase formatted sql` + "\n" + `CREATE TABLE events (id INTEGER PRIMARY KEY)`,
		`CREATE TABLE "K" (id INTEGER PRIMARY KEY)`,
		`CREATE TABLE "évents" (id INTEGER PRIMARY KEY)`,
		`CREATE TABLE events (id INTEGER PRIMARY KEY)` + "\x00",
		"-- \xff\nCREATE TABLE events (id INTEGER PRIMARY KEY)",
		strings.Repeat(" ", 64<<10) + `CREATE TABLE events (id INTEGER PRIMARY KEY)`,
	} {
		if _, err := ParseCatalog(catalogFiles(up, "")); !errors.Is(err, migrate.ErrInvalidArgument) || strings.Contains(err.Error(), "private-value") {
			t.Fatalf("unsupported grammar or SQL disclosure: %v", err)
		}
	}
}

func TestCatalogCopiesAndLookupErrors(t *testing.T) {
	c, err := ParseCatalog(fstest.MapFS{
		"10_last.up.sql": {Data: []byte(`CREATE TABLE last_table (id INTEGER PRIMARY KEY)`)},
		"2_first.up.sql": {Data: []byte(`CREATE TABLE first_table (id TEXT PRIMARY KEY)`)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := c.Migrations(); len(got) != 2 || got[0].Version != "2" || got[1].Version != "10" {
		t.Fatalf("numeric order: %+v", got)
	}
	before := c.Migrations()
	changed := c.Migrations()
	changed[0].Checksum = "mutated"
	if !reflect.DeepEqual(before, c.Migrations()) {
		t.Fatal("metadata slice aliases the catalog")
	}
	statement, err := c.Statement("2", migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	statement.Columns[0].Name = "rowid"
	if _, err := statement.SQL(); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatal("caller-mutated ownership alias emitted")
	}
	copy, err := c.Statement("2", migrate.Up)
	if err != nil || copy.Columns[0].Name != "id" {
		t.Fatal("statement slice aliases the catalog")
	}
	for _, tc := range []struct {
		version string
		dir     migrate.Direction
		want    error
	}{{"2", migrate.Down, migrate.ErrIrreversible}, {"3", migrate.Up, migrate.ErrVersionNotFound}, {"bad", migrate.Up, migrate.ErrInvalidVersion}, {"2", migrate.Direction(99), migrate.ErrInvalidArgument}} {
		if _, err := c.Statement(tc.version, tc.dir); !errors.Is(err, tc.want) {
			t.Fatalf("lookup %q/%v: %v", tc.version, tc.dir, err)
		}
	}
	if _, err := ParseCatalog(nil); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatal(err)
	}
	var absent *Catalog
	if absent.Migrations() != nil {
		t.Fatal("nil catalog invented metadata")
	}
	if _, err := absent.Statement("1", migrate.Up); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatal(err)
	}
}

func TestCatalogEmittedSQLRunsOnSQLiteAndKeepsMainOwnership(t *testing.T) {
	c, err := ParseCatalog(catalogFiles(`CREATE TABLE "Events" ("ID" TEXT PRIMARY KEY, value REAL, payload BLOB)`, `DROP TABLE "EVENTS"`))
	if err != nil {
		t.Fatal(err)
	}
	// This resource is an isolated in-memory SQLite database, owned by this
	// test and closed by Cleanup on success or failure. It creates no files.
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	if _, err := db.ExecContext(t.Context(), `CREATE TEMP TABLE events (unrelated TEXT)`); err != nil {
		t.Fatal(err)
	}
	up, err := c.Statement("1", migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	statement, err := up.SQL()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), statement); err != nil {
		t.Fatalf("compiled SQL rejected by SQLite: %v", err)
	}
	if _, err := db.ExecContext(t.Context(), `INSERT INTO main.events (id) VALUES (NULL)`); err == nil {
		t.Fatal("emitted TEXT primary key admitted NULL")
	}
	if _, err := db.ExecContext(t.Context(), `INSERT INTO main.events (id,value,payload) VALUES ('one',1.5,x'01')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), `CREATE TABLE main."EVENTS" (id INTEGER)`); err == nil {
		t.Fatal("SQLite table identity unexpectedly became case-sensitive")
	}
	down, err := c.Statement("1", migrate.Down)
	if err != nil {
		t.Fatal(err)
	}
	statement, err = down.SQL()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), statement); err != nil {
		t.Fatal(err)
	}
	var mainTables, tempTables int
	if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM main.sqlite_schema WHERE name='events'`).Scan(&mainTables); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM temp.sqlite_schema WHERE name='events'`).Scan(&tempTables); err != nil {
		t.Fatal(err)
	}
	if mainTables != 0 || tempTables != 1 {
		t.Fatalf("DROP escaped its main-database ownership: main=%d temp=%d", mainTables, tempTables)
	}
}
