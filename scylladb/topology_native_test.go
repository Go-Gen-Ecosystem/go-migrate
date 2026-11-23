// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package scylladb_test

import (
	"context"
	"errors"
	"net"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	gocql "github.com/apache/cassandra-gocql-driver/v2"
	"github.com/go-gen-ecosystem/go-migrate/internal/testfixture"
	"github.com/go-gen-ecosystem/go-migrate/scylladb"
)

func TestScyllaNativeInspectKeyspace(t *testing.T) {
	addresses, observers, ids := scyllaNativeNodes(t)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()

	const extraTable = "shape_probe"
	keyspace := testfixture.ScyllaKeyspace(t, observers, ids, "gm_scy_target_", 2, false, extraTable)
	other := testfixture.ScyllaKeyspace(t, observers, ids, "gm_scy_rf1_", 1, false)
	tablets := testfixture.ScyllaKeyspace(t, observers, ids, "gm_scy_tab_", 2, true)
	cluster := testfixture.CQLCluster(t, addresses, "", nil)
	target := inspectAgreedKeyspace(t, ctx, cluster, keyspace)
	if len(target.Identity()) != 64 || target.Keyspace() != keyspace || target.ReplicationFactor() != 2 {
		t.Fatal("native target did not report its identity, keyspace and RF2 replication")
	}
	members := target.Members()
	if len(members) != len(ids) {
		t.Fatalf("got %d members for two physical nodes", len(members))
	}
	for i, id := range ids {
		found := slices.IndexFunc(members, func(m scylladb.Member) bool { return m.ID == id.String() })
		if found < 0 {
			t.Fatalf("node %d missing from observed target", i+1)
		}
		member := members[found]
		if net.JoinHostPort(member.Address, strconv.Itoa(member.Port)) != addresses[i] || !strings.HasPrefix(member.Version, "6.2.") || member.DC != "datacenter1" {
			t.Fatalf("node %d reported a different native endpoint, datacenter or software version", i+1)
		}
	}
	members[0].ID = "caller mutation"
	if target.Members()[0].ID == members[0].ID {
		t.Fatal("caller's slice modified the frozen native topology")
	}
	rf1 := inspectAgreedKeyspace(t, ctx, cluster, other)
	if rf1.Identity() == target.Identity() || rf1.ReplicationFactor() != 1 || len(rf1.Members()) != 2 {
		t.Fatal("RF1 must retain both physical members and a distinct target identity")
	}
	alter := `ALTER KEYSPACE "` + other + `" WITH replication={'class':'NetworkTopologyStrategy','datacenter1':2} AND tablets={'enabled':false}`
	if err := observers[1].Query(alter).ExecContext(ctx); err != nil {
		t.Fatal(err)
	}
	changed := inspectAgreedKeyspace(t, ctx, cluster, other)
	if changed.ReplicationFactor() != 2 || changed.Identity() == rf1.Identity() {
		t.Fatal("changing only the replication factor left the target identity unchanged")
	}
	if changed.Identity() == target.Identity() {
		t.Fatal("two keyspaces with identical replication and membership shared a target identity")
	}

	// On this release the server reports zero initial tablets for automatic
	// tablet allocation. That value must never admit the LWT journal.
	for _, observer := range observers {
		var initial int
		if err := observer.Query("SELECT initial_tablets FROM system_schema.scylla_keyspaces WHERE keyspace_name=?", tablets).ScanContext(ctx, &initial); err != nil || initial != 0 {
			t.Fatalf("automatic tablets fixture: initial_tablets=%d err=%v", initial, err)
		}
	}
	if _, err := scylladb.InspectKeyspace(ctx, cluster, tablets); !errors.Is(err, scylladb.ErrTopology) {
		t.Fatalf("automatic tablets target: %v", err)
	}
	if _, err := scylladb.InspectKeyspace(ctx, observers[0], keyspace); !errors.Is(err, scylladb.ErrTopology) {
		t.Fatalf("incomplete routes: %v", err)
	}
	// Ordinary application DDL changes the schema UUID while the physical
	// deployment, membership and replication policy stay the same.
	if err := observers[0].Query(`CREATE TABLE "` + keyspace + `"."shape_probe" (id int PRIMARY KEY)`).ExecContext(ctx); err != nil {
		t.Fatal(err)
	}
	after := inspectAgreedKeyspace(t, ctx, cluster, keyspace)
	if target.Identity() != after.Identity() {
		t.Fatal("ordinary table DDL changed the deployment identity")
	}
	for _, node := range observers {
		iter := node.Query("SELECT table_name FROM system_schema.tables WHERE keyspace_name=?", keyspace).IterContext(ctx)
		var names []string
		var name string
		for iter.Scan(&name) {
			names = append(names, name)
		}
		if err := iter.Close(); err != nil {
			t.Fatal(err)
		}
		slices.Sort(names)
		if !slices.Equal(names, []string{"fixture_owner", extraTable}) {
			t.Fatalf("read-only inspection changed the physical object inventory: %v", names)
		}
	}
}

func inspectAgreedKeyspace(t *testing.T, ctx context.Context, cluster *gocql.Session, keyspace string) scylladb.Topology {
	t.Helper()
	var target scylladb.Topology
	err := testfixture.WaitCassandra(ctx, func(attempt context.Context) error {
		var err error
		target, err = scylladb.InspectKeyspace(attempt, cluster, keyspace)
		return err
	})
	if err != nil {
		t.Fatalf("observe both member views of %s: %v", keyspace, err)
	}
	return target
}
