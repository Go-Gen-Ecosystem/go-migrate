// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package yugabytedb_test

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/yugabytedb"
)

func catalog(t *testing.T, up string) *yugabytedb.Catalog {
	t.Helper()
	c, err := yugabytedb.ParseCatalog(fstest.MapFS{"001_events.up.sql": {Data: []byte(up)}})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestCatalogCompilesYSQLTypesAndQualifiedNames(t *testing.T) {
	c, err := yugabytedb.ParseCatalog(fstest.MapFS{
		"nested/001_events.up.sql":   {Data: []byte(`/* outer /* nested */ comment */ CREATE TABLE "Events" (Id INT PRIMARY KEY, payload BYTEA, "Label" TEXT NOT NULL);`)},
		"nested/001_events.down.sql": {Data: []byte(`DROP TABLE "Events";`)},
		"nested/.ignored.up.sql":     {Data: []byte("private-invalid-data")},
		"notes.txt":                  {Data: []byte("documentation")},
		"010_other.up.sql":           {Data: []byte("CREATE TABLE other (id UUID PRIMARY KEY)")},
	})
	if err != nil {
		t.Fatal(err)
	}
	metadata := c.Migrations()
	if len(metadata) != 2 || metadata[0].Version != "1" || metadata[1].Version != "10" || !metadata[0].NoTx || !metadata[0].Reversible || metadata[1].Reversible {
		t.Fatalf("metadata=%+v", metadata)
	}
	st, err := c.Statement("0001", migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	sql, err := st.SQL("App")
	want := `CREATE TABLE "App"."Events" ("id" pg_catalog."int4" NOT NULL, "payload" pg_catalog."bytea", "Label" pg_catalog."text" NOT NULL, PRIMARY KEY ("id"))`
	if err != nil || sql != want {
		t.Fatalf("SQL=%s %v", sql, err)
	}
	digest := sha256.Sum256([]byte(strings.Replace(want, `"App".`, "", 1)))
	if metadata[0].Checksum != hex.EncodeToString(digest[:]) || !strings.Contains(metadata[0].Source, "nested/001_events.down.sql") {
		t.Fatalf("checksum/source=%+v", metadata[0])
	}
	down, err := c.Statement("1", migrate.Down)
	if err != nil {
		t.Fatal(err)
	}
	if sql, err := down.SQL("App"); err != nil || sql != `DROP TABLE "App"."Events"` {
		t.Fatalf("Down=%s %v", sql, err)
	}
	metadata[0].Version = "changed"
	st.Columns[0].Name = "changed"
	again, err := c.Statement("1", migrate.Up)
	if err != nil || again.Columns[0].Name != "id" || c.Migrations()[0].Version != "1" {
		t.Fatal("catalog exposed mutable storage")
	}
	for _, schema := range []string{"", "pg_catalog", "PG_Temp", "yb_internal", "information_schema", "gomigrate_control", "app.other", "bad;private", `bad"name`, strings.Repeat("x", 64)} {
		if sql, err := again.SQL(schema); !errors.Is(err, migrate.ErrInvalidArgument) || sql != "" {
			t.Fatalf("unsafe schema accepted: %q %v", schema, err)
		}
	}
	again.Columns[0].Type = "INTEGER; private-payload"
	if sql, err := again.SQL("App"); !errors.Is(err, migrate.ErrInvalidArgument) || sql != "" {
		t.Fatalf("mutated statement accepted: %s %v", sql, err)
	}
}

func TestCatalogCanonicalAliasesRetainPhysicalWidths(t *testing.T) {
	builtins := map[string]string{"SMALLINT": "int2", "INTEGER": "int4", "BIGINT": "int8", "BOOLEAN": "bool", "REAL": "float4", "FLOAT8": "float8", "TEXT": "text", "BYTEA": "bytea", "UUID": "uuid", "DATE": "date", "TIME": "time", "TIMESTAMP": "timestamp", "TIMESTAMPTZ": "timestamptz"}
	for _, group := range [][]string{{"SMALLINT", "INT2"}, {"INTEGER", "INT", "INT4"}, {"BIGINT", "INT8"}, {"BOOLEAN", "BOOL"}, {"REAL", "FLOAT4"}, {"FLOAT8"}, {"TEXT"}, {"BYTEA"}, {"UUID"}, {"DATE"}, {"TIME"}, {"TIMESTAMP"}, {"TIMESTAMPTZ"}} {
		t.Run(group[0], func(t *testing.T) {
			var first string
			for _, alias := range group {
				c := catalog(t, "CREATE TABLE events (id "+alias+" PRIMARY KEY)")
				st, err := c.Statement("1", migrate.Up)
				if err != nil || st.Columns[0].Type != group[0] {
					t.Fatalf("alias=%s structure=%+v %v", alias, st, err)
				}
				sql, err := st.SQL("App")
				expected := `CREATE TABLE "App"."events" ("id" pg_catalog."` + builtins[group[0]] + `" NOT NULL, PRIMARY KEY ("id"))`
				if err != nil || sql != expected {
					t.Fatalf("type not bound to built-in catalog: %s %v", sql, err)
				}
				if first == "" {
					first = c.Migrations()[0].Checksum
				} else if c.Migrations()[0].Checksum != first {
					t.Fatalf("synonymous %s changed checksum", alias)
				}
			}
		})
	}
	widths := make([]string, 0, 3)
	for _, typ := range []string{"INT2", "INT4", "INT8"} {
		widths = append(widths, catalog(t, "CREATE TABLE events (id "+typ+" PRIMARY KEY)").Migrations()[0].Checksum)
	}
	if widths[0] == widths[1] || widths[0] == widths[2] || widths[1] == widths[2] {
		t.Fatal("different signed widths collapsed")
	}
	a := catalog(t, "CREATE TABLE events (id INT PRIMARY KEY, name TEXT)")
	b := catalog(t, "-- commentaire unicode: ação\n create table EVENTS (id INTEGER, name TEXT, PRIMARY KEY (id));")
	if !reflect.DeepEqual(a.Migrations(), b.Migrations()) {
		t.Fatalf("trivia/PK qualifier changed canonical metadata: %+v %+v", a.Migrations(), b.Migrations())
	}
}

func TestCatalogRejectsUnsupportedYSQLWithoutPayloadLeak(t *testing.T) {
	for _, sql := range []string{
		"CREATE TABLE events (id STRING PRIMARY KEY)", "CREATE TABLE events (id BYTES PRIMARY KEY)",
		"CREATE TABLE events (id SERIAL PRIMARY KEY)", "CREATE TABLE events (id DECIMAL PRIMARY KEY)", "CREATE TABLE events (id FLOAT PRIMARY KEY)", "CREATE TABLE events (id VARCHAR(8) PRIMARY KEY)",
		"CREATE TABLE events (id INTEGER)", "CREATE TABLE events (id INTEGER PRIMARY KEY, other INTEGER PRIMARY KEY)", "CREATE TABLE events (id INTEGER, other TEXT, PRIMARY KEY(id,other))",
		"CREATE TABLE events (id INTEGER PRIMARY KEY ASC)", "CREATE TABLE events (id INTEGER, PRIMARY KEY(id HASH))",
		"CREATE TABLE events (id INTEGER PRIMARY KEY) SPLIT INTO 2 TABLETS", "CREATE TABLE events (id INTEGER PRIMARY KEY) TABLEGROUP private_payload", "CREATE TABLE events (id INTEGER PRIMARY KEY) TABLESPACE private_payload",
		"CREATE TABLE events (id INTEGER DEFAULT 1 PRIMARY KEY)", "CREATE TABLE events (id INTEGER PRIMARY KEY, other INTEGER REFERENCES private_payload(id))",
		"CREATE TABLE IF NOT EXISTS events (id INTEGER PRIMARY KEY)", "CREATE TEMP TABLE events (id INTEGER PRIMARY KEY)", "CREATE TABLE app.events (id INTEGER PRIMARY KEY)", "DROP TABLE IF EXISTS events", "DROP TABLE events CASCADE",
		"CREATE TABLE events (id INTEGER PRIMARY KEY);DROP TABLE private_payload", "CREATE TABLE events (id INTEGER PRIMARY KEY);;",
		"-- +migrate Up\nCREATE TABLE events (id INTEGER PRIMARY KEY)", "-- +GoOsE NO TRANSACTION\nCREATE TABLE events (id INTEGER PRIMARY KEY)",
		"CREATE TABLE events (id INTEGER PRIMARY KEY) /* unclosed", "CREATE TABLE events (id INTEGER PRIMARY KEY); -- comment\n private_payload",
		"CREATE TABLE events (id INTEGER PRIMARY KEY, id TEXT)", "CREATE TABLE select (id INTEGER PRIMARY KEY)", "CREATE TABLE events (select INTEGER PRIMARY KEY)", "CREATE TABLE nonconcurrently (id INTEGER PRIMARY KEY)",
		"CREATE TABLE pg_events (id INTEGER PRIMARY KEY)", "CREATE TABLE yb_events (id INTEGER PRIMARY KEY)", "CREATE TABLE GoMigrate_control (id INTEGER PRIMARY KEY)",
		"CREATE TABLE events (ybctid INTEGER PRIMARY KEY)", `CREATE TABLE events ("ctid" INTEGER PRIMARY KEY)`, "CREATE TABLE events (xmin INTEGER PRIMARY KEY)", "CREATE TABLE events (oid INTEGER PRIMARY KEY)",
		"CREATE TABLE " + strings.Repeat("a", 64) + " (id INTEGER PRIMARY KEY)", "CREATE TABLE events (" + strings.Repeat("a", 64) + " INTEGER PRIMARY KEY)", "CREATE TABLE naïve (id INTEGER PRIMARY KEY)",
	} {
		t.Run(sql, func(t *testing.T) {
			_, err := yugabytedb.ParseCatalog(fstest.MapFS{"1_events.up.sql": {Data: []byte(sql)}})
			if !errors.Is(err, migrate.ErrInvalidArgument) || strings.Contains(err.Error(), "private_payload") {
				t.Fatalf("unsupported syntax accepted/leaked: %v", err)
			}
		})
	}
	// A keyword is legal when quoted; similarly, a system column's spelling can
	// name a table, rather than being misclassified as a column declaration.
	for _, sql := range []string{`CREATE TABLE "select" ("from" INTEGER PRIMARY KEY)`, `CREATE TABLE ctid (id INTEGER PRIMARY KEY)`, `CREATE TABLE "Events" ("Id" INTEGER PRIMARY KEY, "id" TEXT)`} {
		catalog(t, sql)
	}
}

func TestCatalogPairingSelectorsAndFormatBoundaries(t *testing.T) {
	up := []byte("CREATE TABLE events (id INTEGER PRIMARY KEY)")
	for _, tc := range []struct {
		files fstest.MapFS
		want  error
	}{
		{fstest.MapFS{"1_events.up.sql": {Data: up}, "1_events.down.sql": {Data: []byte("DROP TABLE other")}}, migrate.ErrInvalidArgument},
		{fstest.MapFS{"1_events.up.sql": {Data: up}, "2_other.up.sql": {Data: up}}, migrate.ErrInvalidArgument},
		{fstest.MapFS{"1_events.up.sql": {Data: up}, "01_other.up.sql": {Data: []byte("CREATE TABLE other (id INTEGER PRIMARY KEY)")}}, migrate.ErrDuplicateVersion},
		{fstest.MapFS{"1_events.down.sql": {Data: []byte("DROP TABLE events")}}, migrate.ErrMissingUp},
		{fstest.MapFS{"1_events.up.sql": {Data: up}, "2_other.up.cypher": {Data: []byte("private_payload")}}, migrate.ErrInvalidArgument},
	} {
		if _, err := yugabytedb.ParseCatalog(tc.files); !errors.Is(err, tc.want) {
			t.Fatalf("pair/format=%v want %v", err, tc.want)
		}
	}
	c := catalog(t, string(up))
	for _, version := range []string{"", "private_payload", "1..0", strings.Repeat("1", 129)} {
		if _, err := c.Statement(version, migrate.Up); !errors.Is(err, migrate.ErrInvalidVersion) {
			t.Fatalf("version=%q err=%v", version, err)
		}
	}
	if _, err := c.Statement("2", migrate.Up); !errors.Is(err, migrate.ErrVersionNotFound) {
		t.Fatal(err)
	}
	if _, err := c.Statement("1", migrate.Down); !errors.Is(err, migrate.ErrIrreversible) {
		t.Fatal(err)
	}
	if _, err := c.Statement("1", migrate.Direction(8)); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatal(err)
	}
	empty, err := yugabytedb.ParseCatalog(fstest.MapFS{})
	if err != nil || len(empty.Migrations()) != 0 {
		t.Fatalf("empty=%+v %v", empty, err)
	}
}
