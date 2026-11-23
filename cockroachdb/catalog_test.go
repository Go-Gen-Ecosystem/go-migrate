// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cockroachdb_test

import (
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/cockroachdb"
)

const createEvents = "CREATE TABLE events (id UUID PRIMARY KEY, label STRING NOT NULL)"

func catalogFiles(up, down string) fstest.MapFS {
	files := fstest.MapFS{"1_events.up.sql": {Data: []byte(up)}}
	if down != "" {
		files["1_events.down.sql"] = &fstest.MapFile{Data: []byte(down)}
	}
	return files
}

func mustCatalog(t *testing.T, files fs.FS) *cockroachdb.Catalog {
	t.Helper()
	catalog, err := cockroachdb.ParseCatalog(files)
	if err != nil {
		t.Fatal(err)
	}
	return catalog
}

func TestCatalogOrdersCanonicalVersionsAndCompilesBothDirections(t *testing.T) {
	files := fstest.MapFS{
		"nested/000_zero.UP.SQL":   {Data: []byte("CREATE TABLE zero_table (id UUID PRIMARY KEY)")},
		"nested/000_zero.down.sql": {Data: []byte("DROP TABLE ZERO_TABLE")},
		"01.02_fractional.up.sql":  {Data: []byte("CREATE TABLE fractional_table (id UUID PRIMARY KEY)")},
		"2_later.up.sql":           {Data: []byte("CREATE TABLE later_table (id UUID PRIMARY KEY)")},
		"10_last.up.sql":           {Data: []byte("CREATE TABLE last_table (id UUID PRIMARY KEY)")},
		".hidden/1_invalid.up.sql": {Data: []byte("not SQL")},
		".ignored.up.sql":          {Data: []byte("not SQL")},
		"README.md":                {Data: []byte("ancillary")},
	}
	catalog := mustCatalog(t, files)
	metadata := catalog.Migrations()
	versions := make([]string, 0, len(metadata))
	for _, migration := range metadata {
		versions = append(versions, migration.Version)
		if migration.NoTx || migration.Repeatable || migration.Conditional {
			t.Fatalf("catalog invented unsupported execution metadata: %+v", migration)
		}
	}
	if !slices.Equal(versions, []string{"0", "1.2", "2", "10"}) || metadata[0].Description != "zero" || !metadata[0].Reversible || metadata[1].Reversible {
		t.Fatalf("ordered metadata=%+v", metadata)
	}
	if !strings.Contains(metadata[0].Source, "nested/000_zero.UP.SQL") || !strings.Contains(metadata[0].Source, "nested/000_zero.down.sql") {
		t.Fatalf("paired source identity lost: %s", metadata[0].Source)
	}
	up, err := catalog.Statement("000.0", migrate.Up)
	if err != nil || up.Table != "zero_table" || up.PrimaryKey != "id" || len(up.Columns) != 1 || up.Columns[0].Type != "UUID" || !up.Columns[0].NotNull {
		t.Fatalf("zero Up=%+v error=%v", up, err)
	}
	down, err := catalog.Statement("0", migrate.Down)
	if err != nil || down.Table != up.Table || len(down.Columns) != 0 || down.PrimaryKey != "" {
		t.Fatalf("zero Down=%+v error=%v", down, err)
	}
	if sql, err := down.SQL("warehouse"); err != nil || sql != `DROP TABLE "warehouse"."zero_table"` {
		t.Fatalf("qualified Down=%q error=%v", sql, err)
	}
}

func TestCatalogReturnsIndependentMetadataAndStatements(t *testing.T) {
	files := catalogFiles(createEvents, "DROP TABLE events")
	catalog := mustCatalog(t, files)
	metadata := catalog.Migrations()
	checksum := metadata[0].Checksum
	metadata[0].Version, metadata[0].Checksum = "modified", "modified"
	up, err := catalog.Statement("1", migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	up.Table, up.PrimaryKey = "modified", "modified"
	up.Columns[0].Name, up.Columns[0].Type, up.Columns[0].NotNull = "modified", "BYTES", false
	if _, err := up.SQL("warehouse"); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatalf("caller-mutated invalid primary key accepted: %v", err)
	}
	for i := range files["1_events.up.sql"].Data {
		files["1_events.up.sql"].Data[i] = 'x'
	}
	again, err := catalog.Statement("01.00", migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	want := `CREATE TABLE "warehouse"."events" ("id" UUID NOT NULL, "label" STRING NOT NULL, PRIMARY KEY ("id"))`
	if sql, err := again.SQL("warehouse"); err != nil || sql != want {
		t.Fatalf("catalog aliased caller storage: sql=%q error=%v", sql, err)
	}
	if got := catalog.Migrations(); got[0].Version != "1" || got[0].Checksum != checksum {
		t.Fatalf("metadata aliased caller storage: %+v", got)
	}
	for _, schema := range []string{"", "other.schema", `bad"schema`, "two schemas", "bad\x00schema", strings.Repeat("a", 64)} {
		if _, err := again.SQL(schema); !errors.Is(err, migrate.ErrInvalidArgument) {
			t.Fatalf("invalid target schema accepted: %q error=%v", schema, err)
		}
	}
}

func TestCatalogChecksumCoversCanonicalUpSemantics(t *testing.T) {
	checksum := func(up, down string) string {
		t.Helper()
		value := mustCatalog(t, catalogFiles(up, down)).Migrations()[0].Checksum
		decoded, err := hex.DecodeString(value)
		if err != nil || len(decoded) != 32 {
			t.Fatalf("checksum is not SHA-256: %q", value)
		}
		return value
	}
	want := checksum(createEvents, "")
	for _, up := range []string{
		"create table EVENTS (ID uuid primary key, LABEL string not null);",
		`CREATE TABLE "events" ("id" UUID NOT NULL, "label" STRING NOT NULL, PRIMARY KEY ("id"))`,
		"/*\n-- +migrate Up notransaction\n-- +goose NO TRANSACTION\n*/\n" + createEvents + "; -- ordinary comment",
	} {
		if got := checksum(up, "drop table EVENTS;"); got != want {
			t.Fatalf("spelling/comments/Down changed semantic checksum: got=%s want=%s", got, want)
		}
	}
	for _, up := range []string{
		`CREATE TABLE "Events" (id UUID PRIMARY KEY, label STRING NOT NULL)`,
		`CREATE TABLE events (id UUID PRIMARY KEY, "Label" STRING NOT NULL)`,
		"CREATE TABLE events (id UUID PRIMARY KEY, label BYTES NOT NULL)",
		"CREATE TABLE events (id UUID PRIMARY KEY, label STRING)",
		"CREATE TABLE events (label STRING NOT NULL, id UUID PRIMARY KEY)",
		"CREATE TABLE events (id UUID NOT NULL, label STRING PRIMARY KEY)",
	} {
		if checksum(up, "") == want {
			t.Fatalf("significant typed field omitted from checksum: %s", up)
		}
	}
}

func TestCatalogRejectsInvalidPairsAndSourceFormats(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files fstest.MapFS
		want  error
	}{
		{"canonical duplicate", fstest.MapFS{"01_events.up.sql": {Data: []byte(createEvents)}, "1_events.up.sql": {Data: []byte(createEvents)}}, migrate.ErrDuplicateVersion},
		{"zero duplicate", fstest.MapFS{"0_events.up.sql": {Data: []byte(createEvents)}, "00.0_events.up.sql": {Data: []byte(createEvents)}}, migrate.ErrDuplicateVersion},
		{"conflicting pair description", fstest.MapFS{"1_events.up.sql": {Data: []byte(createEvents)}, "1_other.down.sql": {Data: []byte("DROP TABLE events")}}, migrate.ErrDuplicateVersion},
		{"missing Up", fstest.MapFS{"1_events.down.sql": {Data: []byte("DROP TABLE events")}}, migrate.ErrMissingUp},
		{"combined filename", fstest.MapFS{"1_events.sql": {Data: []byte(createEvents)}}, migrate.ErrBadFileName},
		{"repeatable", fstest.MapFS{"R__events.sql": {Data: []byte(createEvents)}}, migrate.ErrBadFileName},
		{"foreign CQL", fstest.MapFS{"1_events.up.cql": {Data: []byte("private-payload")}}, migrate.ErrInvalidArgument},
		{"foreign Cypher", fstest.MapFS{"1_events.up.cypher": {Data: []byte("private-payload")}}, migrate.ErrInvalidArgument},
		{"foreign JSON", fstest.MapFS{"1_events.up.json": {Data: []byte("private-payload")}}, migrate.ErrInvalidArgument},
		{"symlink", fstest.MapFS{"1_events.up.sql": {Data: []byte(createEvents), Mode: fs.ModeSymlink}}, migrate.ErrInvalidArgument},
		{"different Down table", catalogFiles(createEvents, "DROP TABLE other"), migrate.ErrInvalidArgument},
		{"different quoted Down identity", catalogFiles(createEvents, `DROP TABLE "Events"`), migrate.ErrInvalidArgument},
		{"Up must create", catalogFiles("DROP TABLE events", ""), migrate.ErrInvalidArgument},
		{"Down must drop", catalogFiles(createEvents, createEvents), migrate.ErrInvalidArgument},
		{"multiple Up statements", catalogFiles(createEvents+"; DROP TABLE events", ""), migrate.ErrInvalidArgument},
		{"qualified source target", catalogFiles("CREATE TABLE public.events (id UUID PRIMARY KEY)", ""), migrate.ErrInvalidArgument},
		{"duplicate canonical table", fstest.MapFS{"1_events.up.sql": {Data: []byte(createEvents)}, "2_other.up.sql": {Data: []byte("CREATE TABLE EVENTS (id UUID PRIMARY KEY)")}}, migrate.ErrInvalidArgument},
	} {
		t.Run(tc.name, func(t *testing.T) {
			catalog, err := cockroachdb.ParseCatalog(tc.files)
			if catalog != nil || !errors.Is(err, tc.want) || strings.Contains(err.Error(), "private-payload") {
				t.Fatalf("invalid catalog=%+v error=%v", catalog, err)
			}
		})
	}
	for _, directive := range []string{"-- +migrate Up", "-- +migrate Up notransaction", "-- +goose Up", "-- +goose NO TRANSACTION"} {
		catalog, err := cockroachdb.ParseCatalog(catalogFiles(directive+"\n"+createEvents, ""))
		if catalog != nil || !errors.Is(err, migrate.ErrInvalidArgument) {
			t.Fatalf("SQL directive was silently ignored: %s error=%v", directive, err)
		}
	}
}

func TestCatalogSelectorsAndEmptyInput(t *testing.T) {
	if catalog, err := cockroachdb.ParseCatalog(nil); catalog != nil || !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatalf("nil filesystem=%+v error=%v", catalog, err)
	}
	if catalog := mustCatalog(t, fstest.MapFS{}); len(catalog.Migrations()) != 0 {
		t.Fatal("empty catalog invented migrations")
	}
	var nilCatalog *cockroachdb.Catalog
	if nilCatalog.Migrations() != nil {
		t.Fatal("nil catalog metadata")
	}
	if _, err := nilCatalog.Statement("1", migrate.Up); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatal(err)
	}
	catalog := mustCatalog(t, catalogFiles(createEvents, ""))
	for _, tc := range []struct {
		version   string
		direction migrate.Direction
		want      error
	}{
		{"1", migrate.Down, migrate.ErrIrreversible},
		{"2", migrate.Up, migrate.ErrVersionNotFound},
		{"", migrate.Up, migrate.ErrInvalidVersion},
		{"invalid", migrate.Up, migrate.ErrInvalidVersion},
		{"1..2", migrate.Up, migrate.ErrInvalidVersion},
		{strings.Repeat("1", 129), migrate.Up, migrate.ErrInvalidVersion},
		{"1", migrate.Direction(-1), migrate.ErrInvalidArgument},
	} {
		if _, err := catalog.Statement(tc.version, tc.direction); !errors.Is(err, tc.want) {
			t.Fatalf("selector %q/%v error=%v want=%v", tc.version, tc.direction, err, tc.want)
		}
	}
}

func TestCatalogBoundsFilesAndInputBytes(t *testing.T) {
	assertLimit := func(t *testing.T, files fstest.MapFS) {
		t.Helper()
		catalog, err := cockroachdb.ParseCatalog(files)
		if catalog != nil || !errors.Is(err, migrate.ErrInvalidArgument) || !strings.Contains(err.Error(), "limit") {
			t.Fatalf("catalog limit not enforced: catalog=%+v error=%v", catalog, err)
		}
	}
	t.Run("one file", func(t *testing.T) {
		assertLimit(t, catalogFiles(strings.Repeat(" ", 64<<10)+createEvents, ""))
	})
	t.Run("file count", func(t *testing.T) {
		files := make(fstest.MapFS, 10001)
		for i := range 10001 {
			files[fmt.Sprintf("%d_table.up.sql", i)] = &fstest.MapFile{Data: []byte(fmt.Sprintf("CREATE TABLE table_%d (id UUID PRIMARY KEY)", i))}
		}
		assertLimit(t, files)
	})
	t.Run("aggregate bytes", func(t *testing.T) {
		// All MapFiles share one 64 KiB source buffer. This exercises the
		// aggregate read bound without allocating a 64 MiB fixture in memory.
		data := []byte(strings.Repeat(" ", (64<<10)-len(createEvents)) + createEvents)
		files := make(fstest.MapFS, 1025)
		for i := range 1025 {
			files[fmt.Sprintf("%d_events.up.sql", i)] = &fstest.MapFile{Data: data}
		}
		assertLimit(t, files)
	})
}
