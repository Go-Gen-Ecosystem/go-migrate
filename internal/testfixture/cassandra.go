// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package testfixture

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	gocql "github.com/apache/cassandra-gocql-driver/v2"
)

// CassandraAddresses admits exactly two explicitly disposable loopback endpoints.
func CassandraAddresses(raw, disposable string) ([]string, error) {
	if raw == "" {
		return nil, nil
	}
	if disposable != "1" {
		return nil, errors.New("native CQL tests require an explicitly disposable fixture")
	}
	parts := strings.Split(raw, ",")
	if len(parts) != 2 {
		return nil, errors.New("native CQL tests require exactly two distinct loopback nodes")
	}
	for i, part := range parts {
		host, port, err := net.SplitHostPort(strings.TrimSpace(part))
		ip := net.ParseIP(host)
		n, numberErr := strconv.Atoi(port)
		if err != nil || ip == nil || !ip.IsLoopback() || numberErr != nil || n < 1 || n > 65535 {
			return nil, errors.New("native CQL fixture must use numeric loopback host:port addresses")
		}
		parts[i] = net.JoinHostPort(ip.String(), strconv.Itoa(n))
	}
	if parts[0] == parts[1] {
		return nil, errors.New("native CQL fixture nodes must be distinct")
	}
	return parts, nil
}

type pinnedCassandraDialer struct{ address string }

func (d pinnedCassandraDialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	if address != d.address {
		return nil, errors.New("the CQL driver attempted to leave its pinned fixture node")
	}
	return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, network, d.address)
}

// CassandraNode opens an independent observer confined to one numeric loopback
// endpoint, with discovery/events/cache/retries disabled. Cleanup closes it.
func CassandraNode(t *testing.T, address, keyspace string) *gocql.Session {
	t.Helper()
	host, portText, err := net.SplitHostPort(address)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil || port < 1 || port > 65535 || net.ParseIP(host) == nil || !net.ParseIP(host).IsLoopback() {
		t.Fatal("Cassandra observer requires a numeric loopback endpoint")
	}
	cfg := gocql.NewCluster(host)
	cfg.Port, cfg.Keyspace, cfg.NumConns, cfg.ProtoVersion = port, keyspace, 1, 4
	cfg.Timeout, cfg.ConnectTimeout, cfg.MaxWaitSchemaAgreement = 15*time.Second, 5*time.Second, 30*time.Second
	cfg.Consistency = gocql.One
	cfg.RetryPolicy = &gocql.SimpleRetryPolicy{NumRetries: 0}
	cfg.DisableInitialHostLookup, cfg.IgnorePeerAddr = true, true
	cfg.Events.DisableNodeStatusEvents, cfg.Events.DisableTopologyEvents, cfg.Events.DisableSchemaEvents = true, true, true
	cfg.Metadata.CacheMode = gocql.Disabled
	cfg.HostFilter = gocql.HostFilterFunc(func(h *gocql.HostInfo) bool { return h.ConnectAddress().Equal(net.ParseIP(host)) && h.Port() == port })
	cfg.Dialer = pinnedCassandraDialer{address: address}
	session, err := cfg.CreateSession()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(session.Close)
	return session
}

// WaitCassandra retries read-only observations for at most thirty seconds.
func WaitCassandra(ctx context.Context, check func(context.Context) error) error {
	if ctx == nil || check == nil {
		return errors.New("the Cassandra fixture waiter requires context and check")
	}
	bounded, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	var last error
	for {
		if err := bounded.Err(); err != nil {
			return errors.Join(err, last)
		}
		if last = check(bounded); last == nil {
			return nil
		}
		select {
		case <-bounded.Done():
			return errors.Join(bounded.Err(), last)
		case <-tick.C:
		}
	}
}

func safeCassandraNamespace(name, owner string) bool {
	if len(owner) != 32 || len(name) > 48 || !strings.HasSuffix(name, owner) {
		return false
	}
	for _, c := range owner {
		if c < '0' || c > '9' {
			if c < 'a' || c > 'f' {
				return false
			}
		}
	}
	for _, c := range name {
		if c != '_' && (c < 'a' || c > 'z') && (c < '0' || c > '9') {
			return false
		}
	}
	return len(name) > len(owner)
}

// CassandraKeyspace provisions one owned NTS/RF1-or-RF2 namespace in the
// registered two-node datacenter1 fixture. The marker UUID/comment and cleanup
// are registered before the first CREATE; unexpected objects retain the namespace.
func CassandraKeyspace(t *testing.T, nodes []*gocql.Session, hostIDs [2]gocql.UUID, prefix string, replicas int, allowedTables ...string) string {
	t.Helper()
	var entropy [16]byte
	if _, err := rand.Read(entropy[:]); err != nil {
		t.Fatal(err)
	}
	owner := hex.EncodeToString(entropy[:])
	keyspace := prefix + owner
	if len(nodes) != 2 || hostIDs[0] == (gocql.UUID{}) || hostIDs[1] == (gocql.UUID{}) || hostIDs[0] == hostIDs[1] || !safeCassandraNamespace(keyspace, owner) || replicas < 1 || replicas > 2 {
		t.Fatal("Cassandra fixture provisioning requires two owned nodes and a private RF1/RF2 namespace")
	}
	ownerID, err := gocql.RandomUUID()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	for i, node := range nodes {
		host, _, err := cassandraIdentity(ctx, node)
		if err != nil || host != hostIDs[i] {
			t.Fatal("Cassandra fixture node identity changed before provisioning")
		}
		var name, dc string
		if err := node.Query("SELECT data_center FROM system.local WHERE key='local'").ScanContext(ctx, &dc); err != nil || dc != "datacenter1" {
			t.Fatal("Cassandra fixture requires datacenter1 on both members")
		}
		if err := node.Query("SELECT keyspace_name FROM system_schema.keyspaces WHERE keyspace_name = ?", keyspace).ScanContext(ctx, &name); !errors.Is(err, gocql.ErrNotFound) {
			t.Fatal("random Cassandra fixture namespace is not proven absent")
		}
	}
	t.Logf("project=go-migrate owner=%s run=%s resources=keyspace:%s RF%d/NTS markerUUID=%s nodes=%v; cleanup=verified exact owned namespace after clients close", t.Name(), owner, keyspace, replicas, ownerID, hostIDs)
	created := false
	t.Cleanup(func() {
		if created {
			CassandraCleanup(t, nodes, hostIDs, keyspace, owner, ownerID, allowedTables...)
		}
	})
	if err := nodes[0].Query(`CREATE KEYSPACE "` + keyspace + `" WITH replication={'class':'NetworkTopologyStrategy','datacenter1':` + strconv.Itoa(replicas) + `} AND durable_writes=true`).ExecContext(ctx); err != nil {
		t.Fatal(err)
	}
	created = true
	if err := nodes[0].Query(`CREATE TABLE "` + keyspace + `"."fixture_owner" (id int PRIMARY KEY) WITH ID = ` + ownerID.String() + ` AND comment='` + owner + `'`).ExecContext(ctx); err != nil {
		t.Fatal(err)
	}
	if err := WaitCassandra(ctx, func(attempt context.Context) error {
		for _, node := range nodes {
			var id gocql.UUID
			var comment string
			if err := node.Query("SELECT id,comment FROM system_schema.tables WHERE keyspace_name=? AND table_name='fixture_owner'", keyspace).ScanContext(attempt, &id, &comment); err != nil {
				return err
			}
			if id != ownerID || comment != owner {
				return errors.New("the Cassandra fixture ownership differs across nodes")
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return keyspace
}

func cassandraIdentity(ctx context.Context, session *gocql.Session) (gocql.UUID, gocql.UUID, error) {
	var host, schema gocql.UUID
	err := session.Query("SELECT host_id, schema_version FROM system.local WHERE key = 'local'").ScanContext(ctx, &host, &schema)
	return host, schema, err
}

// CassandraCleanup drops only the registered namespace after verifying every physical node, marker and object inventory.
func CassandraCleanup(t *testing.T, nodes []*gocql.Session, hostIDs [2]gocql.UUID, keyspace, owner string, ownerID gocql.UUID, allowedTables ...string) {
	t.Helper()
	if len(nodes) != 2 || hostIDs[0] == (gocql.UUID{}) || hostIDs[1] == (gocql.UUID{}) || hostIDs[0] == hostIDs[1] || ownerID == (gocql.UUID{}) || !safeCassandraNamespace(keyspace, owner) {
		t.Errorf("retained Cassandra keyspace: invalid fixture ownership")
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	for i, node := range nodes {
		host, _, err := cassandraIdentity(ctx, node)
		if err != nil || host != hostIDs[i] {
			t.Errorf("retained owned CQL keyspace %s: fixture identity unavailable/changed", keyspace)
			return
		}
		var id gocql.UUID
		var comment string
		err = node.Query("SELECT id, comment FROM system_schema.tables WHERE keyspace_name = ? AND table_name = ?", keyspace, "fixture_owner").ScanContext(ctx, &id, &comment)
		if err != nil || ownerID == (gocql.UUID{}) || id != ownerID || comment != owner {
			t.Errorf("retained CQL keyspace %s: ownership marker cannot be verified", keyspace)
			return
		}
		iter := node.Query("SELECT table_name FROM system_schema.tables WHERE keyspace_name = ?", keyspace).IterContext(ctx)
		var name string
		unexpected := false
		for iter.Scan(&name) {
			if name != "fixture_owner" && !slices.Contains(allowedTables, name) {
				unexpected = true
			}
		}
		if err := iter.Close(); err != nil || unexpected {
			t.Errorf("retained CQL keyspace %s: unexpected table or unreadable metadata", keyspace)
			return
		}
		for _, shape := range []struct{ table, field string }{{"views", "view_name"}, {"types", "type_name"}, {"functions", "function_name"}, {"aggregates", "aggregate_name"}, {"indexes", "index_name"}, {"triggers", "trigger_name"}} {
			query := fmt.Sprintf("SELECT %s FROM system_schema.%s WHERE keyspace_name = ? LIMIT 1", shape.field, shape.table)
			err := node.Query(query, keyspace).ScanContext(ctx, &name)
			if !errors.Is(err, gocql.ErrNotFound) {
				t.Errorf("retained CQL keyspace %s: unexpected %s or unreadable metadata", keyspace, shape.table)
				return
			}
		}
	}
	t.Logf("closing exclusively owned CQL keyspace %s after fixture/marker identity checks", keyspace)
	cleanupStarted := time.Now()
	if err := nodes[0].Query(`DROP KEYSPACE "` + keyspace + `"`).ExecContext(ctx); err != nil {
		t.Errorf("CQL keyspace cleanup failed for %s: %v", keyspace, err)
		return
	}
	if err := WaitCassandra(ctx, func(attempt context.Context) error {
		for i, node := range nodes {
			var found string
			err := node.Query("SELECT keyspace_name FROM system_schema.keyspaces WHERE keyspace_name = ?", keyspace).ScanContext(attempt, &found)
			if err == nil {
				return fmt.Errorf("owned CQL keyspace still visible on node %d", i+1)
			}
			if !errors.Is(err, gocql.ErrNotFound) {
				return fmt.Errorf("owned CQL keyspace inspection failed on node %d: %w", i+1, err)
			}
		}
		return nil
	}); err != nil {
		t.Errorf("CQL cleanup verification failed for %s after %s: %v", keyspace, time.Since(cleanupStarted), err)
		return
	}
	t.Logf("owned CQL keyspace %s confirmed absent on both nodes", keyspace)
}
