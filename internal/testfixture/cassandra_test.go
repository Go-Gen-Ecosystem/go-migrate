// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package testfixture

import (
	"context"
	"errors"
	"net"
	"slices"
	"strings"
	"testing"

	gocql "github.com/apache/cassandra-gocql-driver/v2"
)

func TestCassandraSharedFixtureAdmission(t *testing.T) {
	addresses, err := CassandraAddresses(" 127.0.0.1:09042 , [::1]:9042 ", "1")
	if err != nil || len(addresses) != 2 || addresses[0] != "127.0.0.1:9042" || addresses[1] != "[::1]:9042" {
		t.Fatalf("loopback normalization: %v %v", addresses, err)
	}
	if _, err := CassandraAddresses("127.0.0.1:09042,127.0.0.1:9042", "1"); err == nil {
		t.Fatal("alternate port spelling bypassed distinct-node guard")
	}
	owner := strings.Repeat("a", 32)
	if !safeCassandraNamespace("gm_cli_cql_"+owner, owner) {
		t.Fatal("owned namespace rejected")
	}
	for _, name := range []string{owner, "gm_cql_" + strings.Repeat("b", 32), `gm_";DROP` + owner, strings.Repeat("x", 17) + owner} {
		if safeCassandraNamespace(name, owner) {
			t.Fatal("unowned or unsafe namespace admitted")
		}
	}
}

type fixtureRecordingDialer struct{ calls []string }

func (d *fixtureRecordingDialer) DialContext(_ context.Context, _ string, address string) (net.Conn, error) {
	d.calls = append(d.calls, address)
	return nil, errors.New("fixture delegate deliberately does not open sockets")
}

func TestCQLClusterConfinesDiscoveryAndPreservesFaultDialer(t *testing.T) {
	dialer := &fixtureRecordingDialer{}
	cfg, err := cqlClusterConfig([]string{"127.0.0.1:09042", "127.0.0.2:9042"}, "owned", dialer)
	if err != nil || cfg.Port != 9042 || !slices.Equal(cfg.Hosts, []string{"127.0.0.1", "127.0.0.2"}) || cfg.Keyspace != "owned" || cfg.ProtoVersion != 4 || cfg.Consistency != gocql.Quorum || cfg.Metadata.CacheMode != gocql.Disabled || cfg.DisableInitialHostLookup || cfg.Events.DisableTopologyEvents || cfg.Events.DisableNodeStatusEvents || cfg.Events.DisableSchemaEvents {
		t.Fatal("cluster-aware fixture discovery or existing runner policy changed")
	}
	for _, address := range []string{"127.0.0.1:9042", "127.0.0.2:9042"} {
		if _, err := cfg.Dialer.DialContext(t.Context(), "tcp", address); err == nil {
			t.Fatal("fault dialer error was discarded")
		}
	}
	if !slices.Equal(dialer.calls, []string{"127.0.0.1:9042", "127.0.0.2:9042"}) {
		t.Fatal("provided fault dialer was not preserved")
	}
	for _, address := range []string{"127.0.0.3:9042", "127.0.0.1:9043", "example.invalid:9042"} {
		if _, err := cfg.Dialer.DialContext(t.Context(), "tcp", address); err == nil {
			t.Fatal("discovered foreign fixture endpoint admitted")
		}
	}
	if len(dialer.calls) != 2 {
		t.Fatal("foreign discovery reached underlying fault dialer")
	}
	for _, addresses := range [][]string{nil, {"127.0.0.1:9042"}, {"127.0.0.1:9042", "127.0.0.2:9043"}, {"127.0.0.1:9042", "192.0.2.1:9042"}} {
		if _, err := cqlClusterConfig(addresses, "", nil); err == nil {
			t.Fatal("unsafe cluster endpoints admitted before networking")
		}
	}
}

func TestScyllaFixtureVersionAdmission(t *testing.T) {
	if !scyllaFixtureVersion("6.2.3-0.20250119.bff9ddde1283") {
		t.Fatal("pinned official fixture product rejected")
	}
	for _, version := range []string{"", "3.0.8", "5.0.9", "6.2.3", "6.2.3-", "6.2.30-0", "6.2.4-0", " 6.2.3-0"} {
		if scyllaFixtureVersion(version) {
			t.Fatal("wrong or absent fixture product admitted")
		}
	}
	if err := requireScyllaFixture(t.Context(), []*gocql.Session{nil, nil}); err == nil {
		t.Fatal("missing Scylla observers admitted")
	}
}

func TestCQLKeyspaceStatementsPreserveCassandraAndSelectScyllaTablets(t *testing.T) {
	const existing = `CREATE KEYSPACE "owned" WITH replication={'class':'NetworkTopologyStrategy','datacenter1':2} AND durable_writes=true`
	if got := cqlKeyspaceStatement("owned", 2, nil); got != existing {
		t.Fatal("existing Cassandra outgoing CREATE syntax changed")
	}
	for _, enabled := range []bool{false, true} {
		want := existing + ` AND tablets={'enabled':false}`
		if enabled {
			want = existing + ` AND tablets={'enabled':true}`
		}
		if got := cqlKeyspaceStatement("owned", 2, &enabled); got != want {
			t.Fatal("Scylla fixture omitted or changed explicit tablet policy")
		}
	}
}

func TestWaitCassandraUsesBoundedContextAndPreservesCancellation(t *testing.T) {
	called := false
	if err := WaitCassandra(t.Context(), func(ctx context.Context) error {
		called = true
		if _, ok := ctx.Deadline(); !ok {
			t.Fatal("fixture observation has no deadline")
		}
		return nil
	}); err != nil || !called {
		t.Fatalf("bounded observation: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := WaitCassandra(ctx, func(context.Context) error { t.Fatal("canceled waiter performed IO"); return nil }); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
