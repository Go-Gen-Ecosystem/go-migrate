// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cratedb_test

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/cratedb"
)

func catalog(t *testing.T, up string) *cratedb.Catalog {
	t.Helper()
	c, err := cratedb.ParseCatalog(fstest.MapFS{"001_events.up.sql": {Data: []byte(up)}})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestCatalogCompilesCrateTypesAndExactSchema(t *testing.T) {
	c, err := cratedb.ParseCatalog(fstest.MapFS{
		"nested/001_events.up.sql":   {Data: []byte(`/* local CrateDB definition */ CREATE TABLE Events (Id INT PRIMARY KEY, "Label" STRING NOT NULL, created TIMESTAMP, measured FLOAT, precise DOUBLE);`)},
		"nested/001_events.down.sql": {Data: []byte("DROP TABLE events;")},
		"010_other.up.sql":           {Data: []byte("CREATE TABLE other (id TEXT PRIMARY KEY)")},
		"nested/.hidden.up.sql":      {Data: []byte("private_payload")},
		"notes.txt":                  {Data: []byte("not a migration")},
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
	sql, err := st.SQL("doc")
	want := `CREATE TABLE "doc"."events" ("id" INTEGER NOT NULL, "Label" TEXT NOT NULL, "created" TIMESTAMP, "measured" REAL, "precise" DOUBLE, PRIMARY KEY ("id"))`
	if err != nil || sql != want {
		t.Fatalf("SQL=%s %v", sql, err)
	}
	digest := sha256.Sum256([]byte(strings.Replace(want, `"doc".`, "", 1)))
	if metadata[0].Checksum != hex.EncodeToString(digest[:]) || metadata[0].Source != "nested/001_events.up.sql | nested/001_events.down.sql" {
		t.Fatalf("checksum/source=%+v", metadata[0])
	}
	down, err := c.Statement("1", migrate.Down)
	if err != nil {
		t.Fatal(err)
	}
	if sql, err := down.SQL("billing"); err != nil || sql != `DROP TABLE "billing"."events"` {
		t.Fatalf("Down=%s %v", sql, err)
	}
	metadata[0].Version = "changed"
	st.Table, st.Columns[0].Name = "changed", "changed"
	again, err := c.Statement("1", migrate.Up)
	if err != nil || again.Table != "events" || again.Columns[0].Name != "id" || c.Migrations()[0].Version != "1" {
		t.Fatal("catalog exposed mutable storage")
	}
	for _, schema := range []string{"", `"doc"`, "sys", "SYS", "blob", "BlOb", "information_schema", "INFORMATION_SCHEMA", "pg_catalog", "PG_Catalog", "pg_temp", "pG_Temp", "gomigrate_control", "GoMigrate_Control", "_internal", "app.other", "bad;private_payload", `bad"name`, strings.Repeat("x", 64)} {
		if sql, err := again.SQL(schema); !errors.Is(err, migrate.ErrInvalidArgument) || sql != "" || strings.Contains(err.Error(), "private_payload") {
			t.Fatalf("unsafe schema=%q SQL=%s error=%v", schema, sql, err)
		}
	}
	for _, mutate := range []func(*cratedb.Statement){
		func(s *cratedb.Statement) { s.Table = "_internal" },
		func(s *cratedb.Statement) { s.Columns[0].Name = "_id" },
		func(s *cratedb.Statement) { s.Columns[0].Type = "INTEGER; private_payload" },
		func(s *cratedb.Statement) { s.Columns[0].Type = "INT" },
		func(s *cratedb.Statement) { s.Columns[0].Type = "REAL" },
		func(s *cratedb.Statement) { s.Columns[0].NotNull = false },
		func(s *cratedb.Statement) { s.PrimaryKey = "missing" },
		func(s *cratedb.Statement) { s.Columns = append(s.Columns, s.Columns[0]) },
	} {
		st, err := c.Statement("1", migrate.Up)
		if err != nil {
			t.Fatal(err)
		}
		mutate(&st)
		if sql, err := st.SQL("doc"); !errors.Is(err, migrate.ErrInvalidArgument) || sql != "" || strings.Contains(err.Error(), "private_payload") {
			t.Fatalf("mutated statement admitted: %s %v", sql, err)
		}
	}
}

func TestCatalogCrateAliasesAndStructuralChecksum(t *testing.T) {
	for _, group := range [][]string{{"BYTE"}, {"SMALLINT", "SHORT", "INT2"}, {"INTEGER", "INT", "INT4"}, {"BIGINT", "LONG", "INT8"}, {"TEXT", "STRING", "VARCHAR"}, {"REAL", "FLOAT", "FLOAT4"}, {"DOUBLE", "FLOAT8"}, {"BOOLEAN"}, {"TIMESTAMP"}, {"TIMESTAMPTZ"}} {
		t.Run(group[0], func(t *testing.T) {
			var first string
			for _, alias := range group {
				c := catalog(t, "CREATE TABLE events (id INTEGER PRIMARY KEY, value "+alias+")")
				st, err := c.Statement("1", migrate.Up)
				if err != nil || st.Columns[1].Type != group[0] {
					t.Fatalf("alias=%s columns=%+v error=%v", alias, st.Columns, err)
				}
				if first == "" {
					first = c.Migrations()[0].Checksum
				} else if c.Migrations()[0].Checksum != first {
					t.Fatalf("synonymous %s changed checksum", alias)
				}
			}
		})
	}
	a := catalog(t, "CREATE TABLE events (id INTEGER PRIMARY KEY, label TEXT)")
	b := catalog(t, "-- Unicode prose: ação\n create table EVENTS (id INT NOT NULL, label STRING, PRIMARY KEY(id)); -- trailing")
	if !reflect.DeepEqual(a.Migrations(), b.Migrations()) {
		t.Fatal("trivia or equivalent primary-key syntax changed metadata")
	}
	base := a.Migrations()[0].Checksum
	for _, sql := range []string{
		`CREATE TABLE "Events" ("Id" INTEGER PRIMARY KEY, "id" TEXT)`,
		"CREATE TABLE events (id BIGINT PRIMARY KEY, label TEXT)",
		"CREATE TABLE events (id INTEGER PRIMARY KEY, label TEXT NOT NULL)",
		`CREATE TABLE events (id INTEGER PRIMARY KEY, "Label" TEXT)`,
		"CREATE TABLE events (label TEXT, id INTEGER PRIMARY KEY)",
		"CREATE TABLE events (id INTEGER, label TEXT PRIMARY KEY)",
	} {
		if catalog(t, sql).Migrations()[0].Checksum == base {
			t.Fatalf("structural change retained checksum: %s", sql)
		}
	}
	// CrateDB FLOAT is REAL, while DOUBLE/FLOAT8 retains the wider type.
	if catalog(t, "CREATE TABLE events (id INTEGER PRIMARY KEY,value FLOAT)").Migrations()[0].Checksum == catalog(t, "CREATE TABLE events (id INTEGER PRIMARY KEY,value DOUBLE)").Migrations()[0].Checksum {
		t.Fatal("Crate FLOAT and DOUBLE widths collapsed")
	}
	if catalog(t, "CREATE TABLE events (id INTEGER PRIMARY KEY,value TIMESTAMP)").Migrations()[0].Checksum == catalog(t, "CREATE TABLE events (id INTEGER PRIMARY KEY,value TIMESTAMPTZ)").Migrations()[0].Checksum {
		t.Fatal("timestamp timezone semantics collapsed")
	}
}

func TestCatalogCrateNameCaseAndPrimaryKeyProfile(t *testing.T) {
	for _, sql := range []string{
		`CREATE TABLE "events" ("Id" INTEGER PRIMARY KEY, "id" TEXT)`,
		`CREATE TABLE "select" ("from" INTEGER PRIMARY KEY, "INTEGER" TEXT)`,
		"CREATE TABLE EVENTS (ID INTEGER PRIMARY KEY)",
	} {
		catalog(t, sql)
	}
	for _, typ := range []string{"BYTE", "SHORT", "INT2", "INTEGER", "INT", "INT4", "BIGINT", "LONG", "INT8", "TEXT", "STRING", "VARCHAR"} {
		catalog(t, "CREATE TABLE events (id "+typ+" PRIMARY KEY)")
	}
	for _, typ := range []string{"BOOLEAN", "REAL", "FLOAT", "DOUBLE", "FLOAT8", "TIMESTAMP", "TIMESTAMPTZ"} {
		if _, err := cratedb.ParseCatalog(fstest.MapFS{"1_events.up.sql": {Data: []byte("CREATE TABLE events (id " + typ + " PRIMARY KEY)")}}); !errors.Is(err, migrate.ErrInvalidArgument) {
			t.Fatalf("unproved PK type %s: %v", typ, err)
		}
	}
	// Quoted relation names retain case and therefore identify distinct tables.
	c, err := cratedb.ParseCatalog(fstest.MapFS{
		"1_lower.up.sql":   {Data: []byte(`CREATE TABLE "events" (id INTEGER PRIMARY KEY)`)},
		"1_lower.down.sql": {Data: []byte(`DROP TABLE "events"`)},
		"2_upper.up.sql":   {Data: []byte(`CREATE TABLE "Events" ("Id" INTEGER PRIMARY KEY)`)},
		"2_upper.down.sql": {Data: []byte(`DROP TABLE "Events"`)},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []migrate.Direction{migrate.Up, migrate.Down} {
		lower, err := c.Statement("1", dir)
		if err != nil {
			t.Fatal(err)
		}
		upper, err := c.Statement("2", dir)
		if err != nil {
			t.Fatal(err)
		}
		lowerSQL, err := lower.SQL("doc")
		if err != nil {
			t.Fatal(err)
		}
		upperSQL, err := upper.SQL("doc")
		if err != nil {
			t.Fatal(err)
		}
		if lower.Table != "events" || upper.Table != "Events" || !strings.Contains(lowerSQL, `"doc"."events"`) || !strings.Contains(upperSQL, `"doc"."Events"`) {
			t.Fatalf("quoted case folded: %s | %s", lowerSQL, upperSQL)
		}
	}
	if c.Migrations()[0].Checksum == c.Migrations()[1].Checksum {
		t.Fatal("case-distinct objects shared a checksum")
	}
	st, err := c.Statement("2", migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	for _, schema := range []string{"doc", "Doc", "Billing", "BILLING"} {
		sql, err := st.SQL(schema)
		if err != nil || !strings.HasPrefix(sql, `CREATE TABLE "`+schema+`"."Events"`) {
			t.Fatalf("exact schema case lost: %s %v", sql, err)
		}
	}
	for _, down := range []string{`DROP TABLE events`, `DROP TABLE "events"`, `DROP TABLE EVENTS`} {
		_, err := cratedb.ParseCatalog(fstest.MapFS{"1_events.up.sql": {Data: []byte(`CREATE TABLE "Events" (id INTEGER PRIMARY KEY)`)}, "1_events.down.sql": {Data: []byte(down)}})
		if !errors.Is(err, migrate.ErrInvalidArgument) {
			t.Fatalf("rollback case mismatch admitted: %s %v", down, err)
		}
	}
}

func TestCatalogRejectsUnsupportedCrateSyntaxWithoutPayloadLeak(t *testing.T) {
	for _, sql := range []string{
		"CREATE TABLE events (id INT64 PRIMARY KEY)", "CREATE TABLE events (id UUID PRIMARY KEY)", "CREATE TABLE events (id INTEGER PRIMARY KEY,value BYTEA)",
		"CREATE TABLE events (id INTEGER PRIMARY KEY,value BYTES)", "CREATE TABLE events (id SERIAL PRIMARY KEY)", "CREATE TABLE events (id INTEGER PRIMARY KEY,value NUMERIC)",
		"CREATE TABLE events (id INTEGER PRIMARY KEY,value VARCHAR(8))", "CREATE TABLE events (id INTEGER PRIMARY KEY,value DOUBLE PRECISION)",
		"CREATE TABLE events (id INTEGER PRIMARY KEY,value TIMESTAMP WITH TIME ZONE)", "CREATE TABLE events (id INTEGER PRIMARY KEY,value TIME)",
		"CREATE TABLE events (id INTEGER PRIMARY KEY,value OBJECT)", "CREATE TABLE events (id INTEGER PRIMARY KEY,value ARRAY(INTEGER))", "CREATE TABLE events (id INTEGER PRIMARY KEY,value IP)",
		"CREATE TABLE events (id INTEGER)", "CREATE TABLE events (id INTEGER PRIMARY KEY,other INTEGER PRIMARY KEY)", "CREATE TABLE events (id INTEGER,other TEXT,PRIMARY KEY(id,other))",
		"CREATE TABLE events (id INTEGER DEFAULT 1 PRIMARY KEY)", "CREATE TABLE events (id INTEGER GENERATED ALWAYS AS (1) PRIMARY KEY)",
		"CREATE TABLE events (id INTEGER PRIMARY KEY,value TEXT INDEX OFF)", "CREATE TABLE events (id INTEGER PRIMARY KEY,CHECK(id>0))",
		"CREATE TABLE events (id INTEGER PRIMARY KEY) PARTITIONED BY (id)", "CREATE TABLE events (id INTEGER PRIMARY KEY) CLUSTERED INTO 2 SHARDS", "CREATE TABLE events (id INTEGER PRIMARY KEY) WITH (number_of_replicas=0)",
		"CREATE TABLE IF NOT EXISTS events (id INTEGER PRIMARY KEY)", "CREATE TEMP TABLE events (id INTEGER PRIMARY KEY)", "CREATE TABLE doc.events (id INTEGER PRIMARY KEY)",
		"CREATE TABLE events (id INTEGER PRIMARY KEY); DROP TABLE private_payload", "CREATE TABLE events (id INTEGER PRIMARY KEY);;",
		"-- +migrate Up\nCREATE TABLE events (id INTEGER PRIMARY KEY)", "-- +GoOsE NO TRANSACTION\nCREATE TABLE events (id INTEGER PRIMARY KEY)",
		"CREATE TABLE events (id INTEGER PRIMARY KEY) /* unclosed", "/* outer /* inner */ tail */ CREATE TABLE events (id INTEGER PRIMARY KEY)",
		"CREATE TABLE events (id INTEGER PRIMARY KEY,id TEXT)", "CREATE TABLE select (id INTEGER PRIMARY KEY)", "CREATE TABLE events (SELECT INTEGER PRIMARY KEY)", "CREATE TABLE events (INTEGER INTEGER PRIMARY KEY)",
		"CREATE TABLE gomigrate_control (id INTEGER PRIMARY KEY)", "CREATE TABLE _internal (id INTEGER PRIMARY KEY)", "CREATE TABLE events (_id INTEGER PRIMARY KEY)",
		`CREATE TABLE events ("_version" INTEGER PRIMARY KEY)`, `CREATE TABLE events ("_raw" INTEGER PRIMARY KEY)`,
		`CREATE TABLE "bad.name" (id INTEGER PRIMARY KEY)`, `CREATE TABLE "bad""name" (id INTEGER PRIMARY KEY)`, "CREATE TABLE naïve (id INTEGER PRIMARY KEY)",
		"CREATE TABLE " + strings.Repeat("x", 64) + " (id INTEGER PRIMARY KEY)", "CREATE TABLE events (" + strings.Repeat("x", 64) + " INTEGER PRIMARY KEY)",
		"CREATE TABLE events (id INTEGER PRIMARY KEY)\x00", "CREATE TABLE events (id INTEGER PRIMARY KEY)\xff",
	} {
		if _, err := cratedb.ParseCatalog(fstest.MapFS{"1_events.up.sql": {Data: []byte(sql)}}); !errors.Is(err, migrate.ErrInvalidArgument) || strings.Contains(err.Error(), "private_payload") {
			t.Fatalf("unsupported source accepted/leaked: %q: %v", sql, err)
		}
	}
	for _, sql := range []string{"DROP TABLE IF EXISTS events", "DROP TABLE events CASCADE", "DROP TABLE events RESTRICT", "DROP TABLE doc.events", "DROP TABLE events,other"} {
		_, err := cratedb.ParseCatalog(fstest.MapFS{"1_events.up.sql": {Data: []byte("CREATE TABLE events (id INTEGER PRIMARY KEY)")}, "1_events.down.sql": {Data: []byte(sql)}})
		if !errors.Is(err, migrate.ErrInvalidArgument) {
			t.Fatalf("unsupported Down admitted: %s %v", sql, err)
		}
	}
}

func TestCatalogCratePairingSelectorsAndBounds(t *testing.T) {
	up := []byte("CREATE TABLE events (id INTEGER PRIMARY KEY)")
	for _, tc := range []struct {
		files fstest.MapFS
		want  error
	}{
		{fstest.MapFS{"1_events.up.sql": {Data: up}, "1_events.down.sql": {Data: []byte("DROP TABLE other")}}, migrate.ErrInvalidArgument},
		{fstest.MapFS{"1_events.up.sql": {Data: up}, "2_other.up.sql": {Data: up}}, migrate.ErrInvalidArgument},
		{fstest.MapFS{"1_events.up.sql": {Data: up}, "01_other.up.sql": {Data: up}}, migrate.ErrDuplicateVersion},
		{fstest.MapFS{"1_events.down.sql": {Data: []byte("DROP TABLE events")}}, migrate.ErrMissingUp},
		{fstest.MapFS{"1_events.up.sql": {Data: up}, "2_other.up.cypher": {Data: []byte("private_payload")}}, migrate.ErrInvalidArgument},
		{fstest.MapFS{"1_events.up.sql": {Data: []byte("DROP TABLE events")}}, migrate.ErrInvalidArgument},
		{fstest.MapFS{"1_events.up.sql": {Data: up}, "1_events.down.sql": {Data: up}}, migrate.ErrInvalidArgument},
		{fstest.MapFS{"1_events.sql": {Data: up}}, migrate.ErrBadFileName},
		{fstest.MapFS{strings.Repeat("1", 129) + "_events.up.sql": {Data: up}}, migrate.ErrBadFileName},
		{fstest.MapFS{"1_events.up.sql": {Data: []byte(strings.Repeat(" ", 64<<10) + string(up))}}, migrate.ErrInvalidArgument},
	} {
		if _, err := cratedb.ParseCatalog(tc.files); !errors.Is(err, tc.want) {
			t.Fatalf("pair/format=%v want %v", err, tc.want)
		}
	}
	// Exercise the adapter through the default shared parser at its column bound.
	columns := make([]string, 0, 257)
	for i := range 256 {
		columns = append(columns, fmt.Sprintf("c%d INTEGER", i))
	}
	columns[0] += " PRIMARY KEY"
	catalog(t, "CREATE TABLE events ("+strings.Join(columns, ",")+")")
	columns = append(columns, "excess INTEGER")
	if _, err := cratedb.ParseCatalog(fstest.MapFS{"1_events.up.sql": {Data: []byte("CREATE TABLE events (" + strings.Join(columns, ",") + ")")}}); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatalf("column limit=%v", err)
	}
	c := catalog(t, string(up))
	for _, version := range []string{"", "private_payload", "1..0", strings.Repeat("1", 129)} {
		if _, err := c.Statement(version, migrate.Up); !errors.Is(err, migrate.ErrInvalidVersion) {
			t.Fatal(err)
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
	var absent *cratedb.Catalog
	if absent.Migrations() != nil {
		t.Fatal("nil catalog metadata")
	}
	if _, err := absent.Statement("1", migrate.Up); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatal(err)
	}
	if _, err := cratedb.ParseCatalog(nil); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatal(err)
	}
	empty, err := cratedb.ParseCatalog(fstest.MapFS{})
	if err != nil || len(empty.Migrations()) != 0 {
		t.Fatalf("empty=%+v %v", empty, err)
	}
}
