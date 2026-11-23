// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package scylladb_test

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/cassandra"
	"github.com/go-gen-ecosystem/go-migrate/scylladb"
)

func catalogFiles(up string) fstest.MapFS {
	return fstest.MapFS{"01_events.up.cql": {Data: []byte(up)}, "01_events.down.cql": {Data: []byte("DROP TABLE events")}}
}

func TestCatalogCanonicalParityAndCopies(t *testing.T) {
	files := catalogFiles("CREATE TABLE events (tenant uuid, bucket int, stamp timeuuid, label varchar, PRIMARY KEY ((tenant,bucket),stamp))")
	sc, err := scylladb.ParseCatalog(files)
	if err != nil {
		t.Fatal(err)
	}
	ac, err := cassandra.ParseCatalog(files)
	if err != nil {
		t.Fatal(err)
	}
	got, err := sc.Statement("1.0", migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	old, err := ac.Statement("1", migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	want := `CREATE TABLE "events" ("tenant" uuid, "bucket" int, "stamp" timeuuid, "label" text, PRIMARY KEY (("tenant", "bucket"), "stamp"))`
	if got.CQL != want || got.CQL != old.CQL {
		t.Fatalf("canonical parity: %q / %q", got.CQL, old.CQL)
	}
	hash := sha256.Sum256([]byte(want))
	metadata := sc.Migrations()
	if metadata[0].Checksum != hex.EncodeToString(hash[:]) || metadata[0].Checksum != ac.Migrations()[0].Checksum || !metadata[0].Reversible {
		t.Fatal("checksum/metadata parity")
	}
	if reflect.TypeOf(cassandra.Column{}).PkgPath() != "github.com/go-gen-ecosystem/go-migrate/cassandra" || reflect.TypeOf(cassandra.Statement{}).PkgPath() != "github.com/go-gen-ecosystem/go-migrate/cassandra" {
		t.Fatal("Apache public type identity changed")
	}
	got.Columns[0].Name = "changed"
	got.PartitionKey[0] = "changed"
	got.ClusteringKey[0] = "changed"
	metadata[0].Checksum = "changed"
	again, err := sc.Statement("01", migrate.Up)
	if err != nil || again.CQL != want || again.Columns[0].Name != "tenant" || again.PartitionKey[0] != "tenant" || again.ClusteringKey[0] != "stamp" || sc.Migrations()[0].Checksum == "changed" {
		t.Fatal("catalog aliases caller memory", err)
	}
}

func TestCatalogScylla623Keywords(t *testing.T) {
	for _, name := range []string{"desc", "describe", "execute"} {
		t.Run(name, func(t *testing.T) {
			fsys := fstest.MapFS{"1_keyword.up.cql": {Data: []byte("CREATE TABLE " + name + " (id int PRIMARY KEY)")}}
			if err := scylladb.ValidateCatalog(fsys); err != nil {
				t.Fatal(err)
			}
			if err := cassandra.ValidateCatalog(fsys); !errors.Is(err, migrate.ErrInvalidArgument) {
				t.Fatalf("Apache reserved-word behavior changed: %v", err)
			}
		})
	}
	for _, name := range []string{"cast", "default", "replace", "unset", "scylla_timeuuid_list_index", "scylla_counter_shard_list", "scylla_clustering_bound", "select"} {
		t.Run(name, func(t *testing.T) {
			fsys := fstest.MapFS{"1_keyword.up.cql": {Data: []byte("CREATE TABLE " + name + " (id int PRIMARY KEY)")}}
			if err := scylladb.ValidateCatalog(fsys); !errors.Is(err, migrate.ErrInvalidArgument) {
				t.Fatalf("reserved word admitted: %v", err)
			}
			fsys["1_keyword.up.cql"].Data = []byte(`CREATE TABLE "` + name + `" (id int PRIMARY KEY)`)
			if err := scylladb.ValidateCatalog(fsys); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestCatalogRejectsUnsupportedCQL(t *testing.T) {
	cases := []string{
		"CREATE TABLE events (id int PRIMARY KEY) WITH default_time_to_live = 1",
		"CREATE TABLE ks.events (id int PRIMARY KEY)", "CREATE TABLE IF NOT EXISTS events (id int PRIMARY KEY)",
		"CREATE TABLE events (id int PRIMARY KEY); DROP TABLE events", "CREATE TABLE events (id int PRIMARY KEY) /*",
		"CREATE TABLE events (id duration PRIMARY KEY)", "CREATE TABLE events (id counter PRIMARY KEY)",
		"CREATE TABLE events (id int PRIMARY KEY, a counter, b text)", "CREATE TABLE gomigrate_control (id int PRIMARY KEY)",
		"CREATE TABLE events (id int PRIMARY KEY, id text)", "CREATE TABLE events (id list<int> PRIMARY KEY)",
		"CREATE TABLE events (id int PRIMARY KEY, x text DEFAULT 'private-value')", "CREATE TABLE events (id int PRIMARY KEY)\xff",
	}
	for _, input := range cases {
		t.Run(input, func(t *testing.T) {
			err := scylladb.ValidateCatalog(catalogFiles(input))
			if !errors.Is(err, migrate.ErrInvalidArgument) || strings.Contains(err.Error(), "private-value") {
				t.Fatalf("unsafe error: %v", err)
			}
		})
	}
	for _, typ := range []string{"ascii", "bigint", "blob", "boolean", "date", "decimal", "double", "duration", "float", "inet", "int", "smallint", "text", "time", "timestamp", "timeuuid", "tinyint", "uuid", "varint", "varchar"} {
		if err := scylladb.ValidateCatalog(catalogFiles("CREATE TABLE events (id uuid PRIMARY KEY, value " + typ + ")")); err != nil {
			t.Fatalf("%s: %v", typ, err)
		}
	}
	if err := scylladb.ValidateCatalog(catalogFiles("CREATE TABLE events (id uuid PRIMARY KEY, a counter, b counter)")); err != nil {
		t.Fatal(err)
	}
}

func TestCatalogSelectorsAndSourceBoundaries(t *testing.T) {
	if _, err := scylladb.ParseCatalog(nil); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatal(err)
	}
	empty, err := scylladb.ParseCatalog(fstest.MapFS{})
	if err != nil || len(empty.Migrations()) != 0 {
		t.Fatal(err)
	}
	files := fstest.MapFS{"nested/10_tenth.up.cql": {Data: []byte("DROP TABLE events")}, "2_second.up.cql": {Data: []byte("CREATE TABLE events (id int PRIMARY KEY)")}, ".hidden/invalid.sql": {Data: []byte("bad")}, "README.md": {Data: []byte("ancillary")}}
	cat, err := scylladb.ParseCatalog(files)
	if err != nil {
		t.Fatal(err)
	}
	if got := cat.Migrations(); got[0].Version != "2" || got[1].Version != "10" || got[1].UpFile != "nested/10_tenth.up.cql" {
		t.Fatal(got)
	}
	for _, tc := range []struct {
		version string
		dir     migrate.Direction
		want    error
	}{{"2", migrate.Down, migrate.ErrIrreversible}, {"3", migrate.Up, migrate.ErrVersionNotFound}, {"bad", migrate.Up, migrate.ErrInvalidVersion}, {"2", migrate.Direction(9), migrate.ErrInvalidArgument}} {
		if _, err := cat.Statement(tc.version, tc.dir); !errors.Is(err, tc.want) {
			t.Fatalf("%s/%d: %v", tc.version, tc.dir, err)
		}
	}
	var absent *scylladb.Catalog
	if _, err := absent.Statement("2", migrate.Up); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatal(err)
	}
	for _, name := range []string{"1_bad.up.sql", "1_bad.up.json", "1_bad.up.cypher"} {
		if err := scylladb.ValidateCatalog(fstest.MapFS{name: {Data: []byte("bad")}}); !errors.Is(err, migrate.ErrInvalidArgument) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if err := scylladb.ValidateCatalog(fstest.MapFS{"1_bad.down.cql": {Data: []byte("DROP TABLE events")}}); !errors.Is(err, migrate.ErrMissingUp) {
		t.Fatal(err)
	}
	if err := scylladb.ValidateCatalog(fstest.MapFS{"1_a.up.cql": {Data: []byte("DROP TABLE events")}, "01_b.up.cql": {Data: []byte("DROP TABLE events")}}); !errors.Is(err, migrate.ErrDuplicateVersion) {
		t.Fatal(err)
	}
}
