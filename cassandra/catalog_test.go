// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cassandra

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"
	"unsafe"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/nativecatalog"
)

func catalogFixture(up string) fstest.MapFS {
	return fstest.MapFS{"001_events.up.cql": {Data: []byte(up)}}
}

func catalogStatement(t *testing.T, code string) Statement {
	t.Helper()
	c, err := ParseCatalog(catalogFixture(code))
	if err != nil {
		t.Fatal(err)
	}
	st, err := c.Statement("1", migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func TestCatalogNativeTableCompilerAndCanonicalCQL(t *testing.T) {
	for _, tc := range []struct {
		name, source, want    string
		partition, clustering []string
	}{
		{"inline", "create table EVENTS(id UUID primary key,title VARCHAR);", `CREATE TABLE "events" ("id" uuid, "title" text, PRIMARY KEY ("id"))`, []string{"id"}, nil},
		{"table key", "CREATE TABLE events (id uuid,title text,PRIMARY KEY(id))", `CREATE TABLE "events" ("id" uuid, "title" text, PRIMARY KEY ("id"))`, []string{"id"}, nil},
		{"compound", "CREATE TABLE events(tenant text,bucket int,ts timestamp,id uuid,PRIMARY KEY((tenant,bucket),ts,id))", `CREATE TABLE "events" ("tenant" text, "bucket" int, "ts" timestamp, "id" uuid, PRIMARY KEY (("tenant", "bucket"), "ts", "id"))`, []string{"tenant", "bucket"}, []string{"ts", "id"}},
		{"single partition clustering", "CREATE TABLE events(tenant text,id uuid,PRIMARY KEY(tenant,id))", `CREATE TABLE "events" ("tenant" text, "id" uuid, PRIMARY KEY ("tenant", "id"))`, []string{"tenant"}, []string{"id"}},
		{"quoted case", "CREATE TABLE \"Events\"(\"ID\" uuid PRIMARY KEY,\"select\" text)", `CREATE TABLE "Events" ("ID" uuid, "select" text, PRIMARY KEY ("ID"))`, []string{"ID"}, nil},
		{"quoted numeric", "CREATE TABLE \"12\"(\"_id\" int PRIMARY KEY)", `CREATE TABLE "12" ("_id" int, PRIMARY KEY ("_id"))`, []string{"_id"}, nil},
		{"comments CR", "\ufeff-- começo\rCREATE/*boundary*/TABLE events(id int PRIMARY KEY,// linha\rtitle text); /* fim */", `CREATE TABLE "events" ("id" int, "title" text, PRIMARY KEY ("id"))`, []string{"id"}, nil},
		{"counter table", "CREATE TABLE views(id uuid PRIMARY KEY,total counter,other counter)", `CREATE TABLE "views" ("id" uuid, "total" counter, "other" counter, PRIMARY KEY ("id"))`, []string{"id"}, nil},
		{"duration regular", "CREATE TABLE events(id uuid PRIMARY KEY,elapsed duration)", `CREATE TABLE "events" ("id" uuid, "elapsed" duration, PRIMARY KEY ("id"))`, []string{"id"}, nil},
		{"drop", "dRoP TaBlE \"Events\"; -- done", `DROP TABLE "Events"`, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := catalogStatement(t, tc.source)
			if st.CQL != tc.want || !reflect.DeepEqual(st.PartitionKey, tc.partition) || !reflect.DeepEqual(st.ClusteringKey, tc.clustering) {
				t.Fatalf("typed canonical CQL=%+v want=%s", st, tc.want)
			}
			c, err := ParseCatalog(catalogFixture(st.CQL))
			if err != nil {
				t.Fatal(err)
			}
			again, err := c.Statement("001", migrate.Up)
			if err != nil || !reflect.DeepEqual(again, st) {
				t.Fatalf("canonical form not stable: %+v %v", again, err)
			}
		})
	}
}

func TestCatalogAcceptsNativeScalarTypesAndEnforcesCounterAndDurationRules(t *testing.T) {
	for _, scalar := range strings.Fields("ascii bigint blob boolean date decimal double float inet int smallint text time timestamp timeuuid tinyint uuid varchar varint") {
		t.Run(scalar, func(t *testing.T) {
			st := catalogStatement(t, "CREATE TABLE events(id "+scalar+" PRIMARY KEY,value "+scalar+")")
			want := scalar
			if want == "varchar" {
				want = "text"
			}
			if st.Columns[0].Type != want || st.Columns[1].Type != want {
				t.Fatal("scalar changed semantic type")
			}
		})
	}
	for _, code := range []string{
		"CREATE TABLE events(id counter PRIMARY KEY)", "CREATE TABLE events(id duration PRIMARY KEY)",
		"CREATE TABLE events(id int,elapsed duration,PRIMARY KEY(id,elapsed))",
		"CREATE TABLE events(id int PRIMARY KEY,total counter,title text)",
		"CREATE TABLE events(id int PRIMARY KEY,total counter,elapsed duration)",
	} {
		if _, err := ParseCatalog(catalogFixture(code)); !errors.Is(err, migrate.ErrInvalidArgument) {
			t.Fatalf("invalid type/key combination accepted: %v", err)
		}
	}
}

func TestCatalogRejectsUnsupportedOrAmbiguousCQLWithoutPayload(t *testing.T) {
	const private = "private-payload"
	invalid := []string{
		"", "-- only comment", "CREATE DROP TABLE events", "DROP CREATE TABLE events",
		"CREATE TABLE ks.events(id int PRIMARY KEY)", "DROP TABLE ks.events",
		"CREATE TABLE IF NOT EXISTS events(id int PRIMARY KEY)", "DROP TABLE IF EXISTS events",
		"CREATE KEYSPACE events WITH replication={'secret':'" + private + "'}",
		"INSERT INTO events(id,value) VALUES(1,'" + private + "')",
		"UPDATE events SET value='" + private + "' WHERE id=1", "TRUNCATE TABLE events",
		"CREATE TABLE events(id int PRIMARY KEY,value text STATIC)",
		"CREATE TABLE events(id int PRIMARY KEY) WITH comment='" + private + "'",
		"CREATE TABLE events(id int PRIMARY KEY,value list<text>)",
		"CREATE TABLE events(id int PRIMARY KEY,value frozen<map<text,text>>)",
		"CREATE TABLE events(id int PRIMARY KEY,value tuple<int,text>)",
		"CREATE TABLE events(id int PRIMARY KEY,value vector<float,3>)",
		"CREATE TABLE events(id int PRIMARY KEY,value custom_type)",
		"CREATE TABLE events(id int PRIMARY KEY,value 'org.private.Type')",
		"CREATE TABLE events(id int PRIMARY KEY); DROP TABLE secret",
		"DROP TABLE events;;", "DROP TABLE events -- line\rDROP TABLE secret",
		"CREATE TABLE events(id int PRIMARY KEY) /* unclosed", "CRE/* split */ATE TABLE events(id int PRIMARY KEY)",
		"CREATE TABLE events(id int)", "CREATE TABLE events()", "CREATE TABLE events(PRIMARY KEY(id))",
		"CREATE TABLE events(id int PRIMARY KEY,other int PRIMARY KEY)",
		"CREATE TABLE events(id int PRIMARY KEY,PRIMARY KEY(id))",
		"CREATE TABLE events(id int,id text,PRIMARY KEY(id))",
		"CREATE TABLE events(id int,\"id\" text,PRIMARY KEY(id))",
		"CREATE TABLE events(id int,PRIMARY KEY(missing))",
		"CREATE TABLE events(id int,PRIMARY KEY(id,id))",
		"CREATE TABLE events(id int,PRIMARY KEY((id),id))",
		"CREATE TABLE events(id int,PRIMARY KEY(()))",
		"CREATE TABLE events(id int,PRIMARY KEY(((id))))",
		"CREATE TABLE events(id int,PRIMARY KEY(id),other text)",
		"CREATE TABLE events(\"ID\" int,PRIMARY KEY(id))",
		"CREATE TABLE events(id \"int\" PRIMARY KEY)",
		"CREATE TABLE select(id int PRIMARY KEY)", "CREATE TABLE events(select int PRIMARY KEY)",
		"CREATE TABLE true(id int PRIMARY KEY)", "CREATE TABLE events(id int PRIMARY KEY,value int DEFAULT 1)",
		"CREATE TABLE _events(id int PRIMARY KEY)", "CREATE TABLE 12(id int PRIMARY KEY)",
		"CREATE TABLE \"has space\"(id int PRIMARY KEY)", "CREATE TABLE \"has\"\"quote\"(id int PRIMARY KEY)",
		"CREATE TABLE Keys(id int PRIMARY KEY)", "CREATE TABLE events(ſelect int PRIMARY KEY)",
		"CREATE TABLE events(\"κ\" int PRIMARY KEY)", "CREATE TABLE events(id int PRIMARY KEY)\x00",
		"CREATE TABLE gomigrate_history(id int PRIMARY KEY)", "DROP TABLE \"GoMigrate_History\"",
		"CREATE TABLE GoMigrateControl(id int PRIMARY KEY)",
		"CREATE TABLE " + strings.Repeat("a", 49) + "(id int PRIMARY KEY)",
		"CREATE TABLE events(" + strings.Repeat("a", 129) + " int PRIMARY KEY)",
	}
	for _, code := range invalid {
		catalog, err := ParseCatalog(catalogFixture(code))
		if catalog != nil || !errors.Is(err, migrate.ErrInvalidArgument) || strings.Contains(err.Error(), private) {
			t.Fatalf("unsupported CQL accepted or leaked payload: %v", err)
		}
	}
	if _, err := ParseCatalog(catalogFixture(string([]byte{0xff}))); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatal("invalid UTF-8 accepted")
	}
}

func TestCatalogVersionsPairsChecksumsAndIndependentSnapshots(t *testing.T) {
	files := fstest.MapFS{
		"0_zero.up.cql":                 {Data: []byte("CREATE TABLE zero(id int PRIMARY KEY)")},
		"nested/001.02_events.up.cql":   {Data: []byte("CREATE TABLE Events(id uuid PRIMARY KEY,title varchar)")},
		"nested/001.02_events.down.cql": {Data: []byte("DROP TABLE Events")},
		"10_last.up.cql":                {Data: []byte("DROP TABLE last")},
		".hidden/invalid.sql":           {Data: []byte("private")},
		"README.md":                     {Data: []byte("ignored")},
	}
	c, err := ParseCatalog(files)
	if err != nil {
		t.Fatal(err)
	}
	metadata := c.Migrations()
	if len(metadata) != 3 || metadata[0].Version != "0" || metadata[1].Version != "1.2" || metadata[2].Version != "10" || !metadata[1].Reversible || metadata[1].Description != "events" {
		t.Fatalf("metadata=%+v", metadata)
	}
	st, err := c.Statement("0001.002", migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	hash := sha256.Sum256([]byte(st.CQL))
	if metadata[1].Checksum != hex.EncodeToString(hash[:]) {
		t.Fatal("checksum omits canonical CQL")
	}
	metadata[1].Version = "mutated"
	st.Columns[0].Name = "mutated"
	st.PartitionKey[0] = "mutated"
	files["nested/001.02_events.up.cql"].Data[0] = 'X'
	read, err := c.Statement("1.2", migrate.Up)
	if err != nil || read.Columns[0].Name != "id" || read.PartitionKey[0] != "id" || c.Migrations()[1].Version != "1.2" {
		t.Fatal("catalog aliases caller-owned values")
	}
	if _, err := c.Statement("0", migrate.Down); !errors.Is(err, migrate.ErrIrreversible) {
		t.Fatal(err)
	}
	if _, err := c.Statement("9", migrate.Up); !errors.Is(err, migrate.ErrVersionNotFound) {
		t.Fatal(err)
	}
	if _, err := c.Statement("bad", migrate.Up); !errors.Is(err, migrate.ErrInvalidVersion) {
		t.Fatal(err)
	}
	if _, err := c.Statement("0", migrate.Direction(9)); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatal(err)
	}
	var nilCatalog *Catalog
	if nilCatalog.Migrations() != nil {
		t.Fatal("nil metadata")
	}
	if _, err := nilCatalog.Statement("0", migrate.Up); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatal(err)
	}
}

func TestCatalogCanonicalChecksumAndLimits(t *testing.T) {
	checksum := func(code string) string {
		t.Helper()
		c, err := ParseCatalog(catalogFixture(code))
		if err != nil {
			t.Fatal(err)
		}
		return c.Migrations()[0].Checksum
	}
	want := checksum("CREATE TABLE events(id int PRIMARY KEY,title text)")
	for _, code := range []string{"create table EVENTS(ID INT,title VARCHAR,PRIMARY KEY(ID));", "/*comment*/CREATE TABLE \"events\"(\"id\" int PRIMARY KEY,\"title\" text)"} {
		if checksum(code) != want {
			t.Fatal("format/case/alias changed canonical semantic checksum")
		}
	}
	for _, code := range []string{"CREATE TABLE \"Events\"(id int PRIMARY KEY,title text)", "CREATE TABLE events(id bigint PRIMARY KEY,title text)", "CREATE TABLE events(title text,id int PRIMARY KEY)", "CREATE TABLE events(id int,title text,PRIMARY KEY(id,title))"} {
		if checksum(code) == want {
			t.Fatal("typed case/type/order/key change omitted from checksum")
		}
	}
	for _, limit := range []struct{ columns, keys int }{{257, 1}, {33, 33}} {
		var cols, keys []string
		for i := 0; i < limit.columns; i++ {
			name := strings.Repeat("a", i/26+1) + string(rune('a'+i%26))
			cols = append(cols, name+" int")
			if i < limit.keys {
				keys = append(keys, name)
			}
		}
		code := "CREATE TABLE events(" + strings.Join(cols, ",") + ",PRIMARY KEY(" + strings.Join(keys, ",") + "))"
		if _, err := ParseCatalog(catalogFixture(code)); !errors.Is(err, migrate.ErrInvalidArgument) {
			t.Fatal("typed column/key bound not enforced")
		}
	}
	if _, err := ParseCatalog(catalogFixture(strings.Repeat(" ", nativecatalog.MaxFileBytes+1))); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatal("input byte bound not enforced")
	}
}

func TestCatalogRejectsFileAmbiguityAndForeignFormats(t *testing.T) {
	for _, tc := range []struct {
		files fstest.MapFS
		want  error
	}{
		{fstest.MapFS{"events.cql": {Data: []byte("DROP TABLE events")}}, migrate.ErrBadFileName},
		{fstest.MapFS{"1_events.down.cql": {Data: []byte("DROP TABLE events")}}, migrate.ErrMissingUp},
		{fstest.MapFS{"1_events.up.cql": {Data: []byte("DROP TABLE events")}, "01_events.up.cql": {Data: []byte("DROP TABLE events")}}, migrate.ErrDuplicateVersion},
		{fstest.MapFS{"1_events.up.cql": {Data: []byte("DROP TABLE events")}, "1_other.down.cql": {Data: []byte("DROP TABLE events")}}, migrate.ErrDuplicateVersion},
		{fstest.MapFS{"1_events.up.cql": {Data: []byte("DROP TABLE events"), Mode: fs.ModeSymlink}}, migrate.ErrInvalidArgument},
		{fstest.MapFS{"1_events.up.sql": {Data: []byte("private")}}, migrate.ErrInvalidArgument},
		{fstest.MapFS{"1_events.up.json": {Data: []byte("private")}}, migrate.ErrInvalidArgument},
		{fstest.MapFS{"1_events.up.cypher": {Data: []byte("private")}}, migrate.ErrInvalidArgument},
	} {
		if catalog, err := ParseCatalog(tc.files); catalog != nil || !errors.Is(err, tc.want) {
			t.Fatalf("invalid files accepted: %v", err)
		}
	}
	if err := ValidateCatalog(fstest.MapFS{}); err != nil {
		t.Fatal("empty catalog invalid")
	}
	if err := ValidateCatalog(nil); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatal("nil filesystem accepted")
	}
}

func TestCatalogRetainedIdentifiersAndTypesDoNotPinSource(t *testing.T) {
	// Exercise the exact production retention boundary over a large source
	// allocation, including nativeType's lowercase no-conversion fast path.
	backing := strings.Repeat(" ", 32<<10) + "events text"
	p := tableParser{scan: scanner{input: backing}}
	p.advance()
	name, ok := p.identifier(48)
	if !ok {
		t.Fatal("identifier fixture invalid")
	}
	typeName, ok := nativeType(p.current)
	if !ok {
		t.Fatal("type fixture invalid")
	}
	start := uintptr(unsafe.Pointer(unsafe.StringData(backing)))
	end := start + uintptr(len(backing))
	for _, value := range []string{name, typeName} {
		address := uintptr(unsafe.Pointer(unsafe.StringData(value)))
		if address >= start && address < end {
			t.Fatal("retained catalog value pins full source allocation")
		}
	}
}
