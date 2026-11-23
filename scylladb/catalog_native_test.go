// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package scylladb_test

import (
	"context"
	"errors"
	"maps"
	"os"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	gocql "github.com/apache/cassandra-gocql-driver/v2"
	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/testfixture"
	"github.com/go-gen-ecosystem/go-migrate/scylladb"
)

// Run both the author's CQL and the compiler's output on different
// coordinators. Comparing the two catalogs alone would miss a compiler that
// silently quotes an invalid identifier and changes what the author wrote.
func TestScyllaCatalogNativeGrammar(t *testing.T) {
	addresses, err := testfixture.CassandraAddresses(os.Getenv("GOMIGRATE_TEST_SCYLLA_HOSTS"), os.Getenv("GOMIGRATE_TEST_SCYLLA_DISPOSABLE"))
	if err != nil {
		t.Fatal(err)
	}
	if addresses == nil {
		t.Skip("requires two explicitly disposable loopback ScyllaDB 6.2 nodes")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	var hostIDs [2]gocql.UUID
	observers := make([]*gocql.Session, 0, len(addresses))
	for i, address := range addresses {
		node := testfixture.CassandraNode(t, address, "")
		observers = append(observers, node)
		if err := node.Query("SELECT host_id FROM system.local WHERE key='local'").ScanContext(ctx, &hostIDs[i]); err != nil {
			t.Fatal(err)
		}
		var version string
		if err := node.Query("SELECT version FROM system.versions WHERE key='local'").ScanContext(ctx, &version); err != nil || !strings.HasPrefix(version, "6.2.") {
			t.Fatalf("fixture node %d requires ScyllaDB 6.2, observed %q: %v", i+1, version, err)
		}
	}
	const table = "CatalogProbe"
	keyspace := testfixture.CassandraKeyspace(t, observers, hostIDs, "gm_scy_cql_", 2, table)
	const up = `CREATE TABLE "CatalogProbe" (describe uuid, execute int, "replace" varchar, PRIMARY KEY (describe, execute))`
	const down = `DROP TABLE "CatalogProbe"`
	files := fstest.MapFS{
		"1_probe.up.cql":   {Data: []byte(up)},
		"1_probe.down.cql": {Data: []byte(down)},
	}
	catalog, err := scylladb.ParseCatalog(files)
	if err != nil {
		t.Fatal(err)
	}
	create, err := catalog.Statement("1", migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	drop, err := catalog.Statement("1", migrate.Down)
	if err != nil {
		t.Fatal(err)
	}

	type column struct {
		kind     string
		position int
		typ      string
	}
	want := map[string]column{
		"describe": {"partition_key", 0, "uuid"},
		"execute":  {"clustering", 0, "int"},
		"replace":  {"regular", -1, "text"},
	}
	for i, commands := range [][2]string{{up, down}, {create.CQL, drop.CQL}} {
		node := testfixture.CassandraNode(t, addresses[i], keyspace)
		if err := node.Query(commands[0]).ExecContext(ctx); err != nil {
			t.Fatalf("native CREATE on coordinator %d: %v", i+1, err)
		}
		err := testfixture.WaitCassandra(ctx, func(attempt context.Context) error {
			for _, observer := range observers {
				iter := observer.Query("SELECT column_name,kind,position,type FROM system_schema.columns WHERE keyspace_name=? AND table_name=?", keyspace, table).IterContext(attempt)
				got := make(map[string]column)
				var name string
				var c column
				for iter.Scan(&name, &c.kind, &c.position, &c.typ) {
					got[name] = c
				}
				if err := iter.Close(); err != nil {
					return err
				}
				if !maps.Equal(got, want) {
					return errors.New("observed columns, types or primary key differ")
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := node.Query(commands[1]).ExecContext(ctx); err != nil {
			t.Fatalf("native DROP on coordinator %d: %v", i+1, err)
		}
		if err := testfixture.WaitCassandra(ctx, func(attempt context.Context) error {
			for _, observer := range observers {
				var id gocql.UUID
				err := observer.Query("SELECT id FROM system_schema.tables WHERE keyspace_name=? AND table_name=?", keyspace, table).ScanContext(attempt, &id)
				if err == nil {
					return errors.New("table is still visible")
				}
				if !errors.Is(err, gocql.ErrNotFound) {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		for _, word := range []string{"cast", "replace", "unset", "default"} {
			body := `CREATE TABLE "CatalogProbe" (` + word + " int PRIMARY KEY)"
			_, err := scylladb.ParseCatalog(fstest.MapFS{"1_probe.up.cql": {Data: []byte(body)}})
			if !errors.Is(err, migrate.ErrInvalidArgument) {
				t.Fatalf("offline parser admitted unquoted %s: %v", word, err)
			}
			var request gocql.RequestError
			err = node.Query(body).ExecContext(ctx)
			if !errors.As(err, &request) || request.Code() != gocql.ErrCodeSyntax {
				t.Fatalf("native parser returned %v for unquoted %s", err, word)
			}
		}
	}
}
