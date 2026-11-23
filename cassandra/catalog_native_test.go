// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cassandra_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"reflect"
	"testing"
	"testing/fstest"
	"time"

	gocql "github.com/apache/cassandra-gocql-driver/v2"
	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/cassandra"
	"github.com/go-gen-ecosystem/go-migrate/internal/testfixture"
)

func TestCassandraNativeFixtureGuard(t *testing.T) {
	for _, raw := range []string{"db.example:9042,127.0.0.1:9042", "192.0.2.1:9042,127.0.0.1:9042", "127.0.0.1:9042", "127.0.0.1:9042,127.0.0.1:9042", "127.0.0.1:0,127.0.0.2:9042"} {
		if _, err := testfixture.CassandraAddresses(raw, "1"); err == nil {
			t.Fatal("unsafe fixture accepted")
		}
	}
	if _, err := testfixture.CassandraAddresses("127.0.0.1:9042,127.0.0.2:9042", ""); err == nil {
		t.Fatal("non-disposable fixture accepted")
	}
	if addresses, err := testfixture.CassandraAddresses("", ""); err != nil || addresses != nil {
		t.Fatal("default suite opted into native protocol")
	}
}

type nativeCQLColumn struct {
	Kind        string
	Position    int
	Type, Order string
}

func nativeCQLIdentity(ctx context.Context, session *gocql.Session) (gocql.UUID, gocql.UUID, error) {
	var host, schema gocql.UUID
	err := session.Query("SELECT host_id, schema_version FROM system.local WHERE key = 'local'").ScanContext(ctx, &host, &schema)
	return host, schema, err
}

func nativeCQLTable(ctx context.Context, session *gocql.Session, keyspace, table string) (gocql.UUID, map[string]nativeCQLColumn, error) {
	var id gocql.UUID
	if err := session.Query("SELECT id FROM system_schema.tables WHERE keyspace_name = ? AND table_name = ?", keyspace, table).ScanContext(ctx, &id); err != nil {
		return id, nil, err
	}
	iter := session.Query("SELECT column_name, kind, position, type, clustering_order FROM system_schema.columns WHERE keyspace_name = ? AND table_name = ?", keyspace, table).IterContext(ctx)
	columns := make(map[string]nativeCQLColumn)
	var name string
	var column nativeCQLColumn
	for iter.Scan(&name, &column.Kind, &column.Position, &column.Type, &column.Order) {
		if _, duplicate := columns[name]; duplicate {
			return id, nil, errors.Join(errors.New("duplicate CQL column metadata"), iter.Close())
		}
		columns[name] = column
	}
	return id, columns, iter.Close()
}

func TestCassandraCatalogNativeTwoNodeSchema(t *testing.T) {
	addresses, err := testfixture.CassandraAddresses(os.Getenv("GOMIGRATE_TEST_CASSANDRA_HOSTS"), os.Getenv("GOMIGRATE_TEST_CASSANDRA_DISPOSABLE"))
	if err != nil {
		t.Fatal(err)
	}
	if addresses == nil {
		t.Skip("set GOMIGRATE_TEST_CASSANDRA_HOSTS and GOMIGRATE_TEST_CASSANDRA_DISPOSABLE=1 for the owned local two-node fixture")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	nodes := []*gocql.Session{testfixture.CassandraNode(t, addresses[0], ""), testfixture.CassandraNode(t, addresses[1], "")}
	var hostIDs [2]gocql.UUID
	for i, node := range nodes {
		hostIDs[i], _, err = nativeCQLIdentity(ctx, node)
		if err != nil || hostIDs[i] == (gocql.UUID{}) {
			t.Fatalf("node identity unavailable: %v", err)
		}
	}
	if hostIDs[0] == hostIDs[1] {
		t.Fatal("both pinned clients reached the same physical node")
	}
	var entropy [16]byte
	if _, err := rand.Read(entropy[:]); err != nil {
		t.Fatal(err)
	}
	owner := hex.EncodeToString(entropy[:])
	keyspace := "gm_cql_native_" + owner
	const ownerTable = "fixture_owner"
	const table = "MixedEvents"
	for _, node := range nodes {
		var found string
		if err := node.Query("SELECT keyspace_name FROM system_schema.keyspaces WHERE keyspace_name = ?", keyspace).ScanContext(ctx, &found); !errors.Is(err, gocql.ErrNotFound) {
			t.Fatal("random CQL test namespace already exists or cannot be inspected")
		}
	}
	t.Logf("project=go-migrate owner=catalog-native run=%s resources=keyspace:%s nodes=%v condition=test-completion-or-failure", owner, keyspace, hostIDs)
	created := false
	var ownerID gocql.UUID
	t.Cleanup(func() {
		if created {
			testfixture.CassandraCleanup(t, nodes, hostIDs, keyspace, owner, ownerID, table)
		}
	})
	if err := nodes[0].Query(`CREATE KEYSPACE "` + keyspace + `" WITH replication = {'class':'SimpleStrategy','replication_factor':2} AND durable_writes = true`).ExecContext(ctx); err != nil {
		t.Fatal(err)
	}
	created = true
	if err := nodes[0].Query(`CREATE TABLE "` + keyspace + `"."` + ownerTable + `" (id int PRIMARY KEY) WITH comment = '` + owner + `'`).ExecContext(ctx); err != nil {
		t.Fatal(err)
	}
	if err := testfixture.WaitCassandra(ctx, func(attempt context.Context) error {
		for _, node := range nodes {
			var id gocql.UUID
			var comment string
			if err := node.Query("SELECT id, comment FROM system_schema.tables WHERE keyspace_name = ? AND table_name = ?", keyspace, ownerTable).ScanContext(attempt, &id, &comment); err != nil {
				return err
			}
			if id == (gocql.UUID{}) || comment != owner || ownerID != (gocql.UUID{}) && id != ownerID {
				return errors.New("CQL ownership marker differs across nodes")
			}
			ownerID = id
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	catalog, err := cassandra.ParseCatalog(fstest.MapFS{
		"nested/001_events.up.cql":   {Data: []byte(`CREATE TABLE "MixedEvents" ("Tenant" uuid, "Bucket" int, "EventTime" timestamp, "Sequence" bigint, "Payload" text, PRIMARY KEY (("Tenant", "Bucket"), "EventTime", "Sequence"))`)},
		"nested/001_events.down.cql": {Data: []byte(`DROP TABLE "MixedEvents"`)},
	})
	if err != nil {
		t.Fatal(err)
	}
	up, err := catalog.Statement("1", migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	writer := testfixture.CassandraNode(t, addresses[0], keyspace)
	if err := writer.Query(up.CQL).ExecContext(ctx); err != nil {
		t.Fatal(err)
	}
	want := map[string]nativeCQLColumn{
		"Tenant":    {Kind: "partition_key", Position: 0, Type: "uuid", Order: "none"},
		"Bucket":    {Kind: "partition_key", Position: 1, Type: "int", Order: "none"},
		"EventTime": {Kind: "clustering", Position: 0, Type: "timestamp", Order: "asc"},
		"Sequence":  {Kind: "clustering", Position: 1, Type: "bigint", Order: "asc"},
		"Payload":   {Kind: "regular", Position: -1, Type: "text", Order: "none"},
	}
	var tableID gocql.UUID
	if err := testfixture.WaitCassandra(ctx, func(attempt context.Context) error {
		var schemas [2]gocql.UUID
		for i, node := range nodes {
			host, schema, err := nativeCQLIdentity(attempt, node)
			if err != nil {
				return err
			}
			if host != hostIDs[i] || schema == (gocql.UUID{}) {
				return errors.New("pinned CQL node identity changed")
			}
			schemas[i] = schema
			id, columns, err := nativeCQLTable(attempt, node, keyspace, table)
			if err != nil {
				return err
			}
			if id == (gocql.UUID{}) || tableID != (gocql.UUID{}) && id != tableID || !reflect.DeepEqual(columns, want) {
				return errors.New("actual CQL table identity, mixed-case names or key roles/positions differ")
			}
			tableID = id
		}
		if schemas[0] != schemas[1] {
			return errors.New("CQL nodes have not reached schema agreement")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	t.Logf("canonical CQL table %s UUID=%s observed identically on both distinct nodes", table, tableID)
	down, err := catalog.Statement("1", migrate.Down)
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.Query(down.CQL).ExecContext(ctx); err != nil {
		t.Fatal(err)
	}
	if err := testfixture.WaitCassandra(ctx, func(attempt context.Context) error {
		for i, node := range nodes {
			host, _, err := nativeCQLIdentity(attempt, node)
			if err != nil {
				return err
			}
			if host != hostIDs[i] {
				return errors.New("pinned node changed during Down")
			}
			if _, _, err := nativeCQLTable(attempt, node, keyspace, table); !errors.Is(err, gocql.ErrNotFound) {
				return errors.New("compiled Down did not remove table on both nodes")
			}
			var count int
			if err := node.Query("SELECT count(*) FROM system_schema.columns WHERE keyspace_name = ? AND table_name = ?", keyspace, table).ScanContext(attempt, &count); err != nil || count != 0 {
				return errors.New("compiled Down left column metadata")
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
