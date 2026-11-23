// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cassandra

import (
	"context"
	"errors"
	"fmt"
	"net"
	"reflect"
	"slices"
	"strings"
	"testing"

	gocql "github.com/apache/cassandra-gocql-driver/v2"
	migrate "github.com/go-gen-ecosystem/go-migrate"
)

const metadataNodeA = "10000000-0000-4000-8000-000000000001"
const metadataNodeB = "10000000-0000-4000-8000-000000000002"
const metadataSchema = "20000000-0000-4000-8000-000000000001"
const metadataChangedSchema = "20000000-0000-4000-8000-000000000002"
const metadataTable = "30000000-0000-4000-8000-000000000001"

type metadataCall struct{ Host, Query string }
type fixtureMetadata struct {
	nodes       []nodeRoute
	data        map[string]map[string][]map[string]any
	calls       []metadataCall
	err         error
	onRead      func(*fixtureMetadata, string, string)
	routeReads  int
	onRoutes    func(*fixtureMetadata, int)
	queryErrors map[string]map[string]error
}

func (f *fixtureMetadata) routes() ([]nodeRoute, error) {
	f.routeReads++
	if f.onRoutes != nil {
		f.onRoutes(f, f.routeReads)
	}
	return slices.Clone(f.nodes), f.err
}

func (f *fixtureMetadata) rows(ctx context.Context, host, query string, _ ...any) ([]map[string]any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f.calls = append(f.calls, metadataCall{host, query})
	if f.onRead != nil {
		f.onRead(f, host, query)
	}
	if err := f.queryErrors[host][query]; err != nil {
		return nil, err
	}
	if strings.HasPrefix(query, "DESCRIBE TABLE ") {
		if _, present := f.data[host][query]; !present {
			return nil, errRuntimeTableAbsent
		}
	}
	return f.data[host][query], f.err
}

func evidenceUUID(t *testing.T, value string) gocql.UUID {
	t.Helper()
	id, err := gocql.ParseUUID(value)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func topologyFixture(t *testing.T) *fixtureMetadata {
	t.Helper()
	nodes := []nodeRoute{{ID: metadataNodeB, Address: "127.0.0.2", Port: 9042}, {ID: metadataNodeA, Address: "127.0.0.1", Port: 9042}}
	f := &fixtureMetadata{nodes: nodes, data: make(map[string]map[string][]map[string]any)}
	for _, node := range nodes {
		local := map[string]any{"host_id": evidenceUUID(t, node.ID), "schema_version": evidenceUUID(t, metadataSchema), "cluster_name": "fixture", "data_center": "dc1", "rack": "rack1", "release_version": "5.0.9", "rpc_address": net.ParseIP(node.Address), "rpc_port": int32(node.Port)}
		peer := nodes[0]
		if peer.ID == node.ID {
			peer = nodes[1]
		}
		f.data[node.ID] = map[string][]map[string]any{
			localMetadataQuery:    {local},
			peerMetadataQuery:     {{"host_id": evidenceUUID(t, peer.ID), "schema_version": evidenceUUID(t, metadataSchema), "data_center": "dc1", "rack": "rack1", "release_version": "5.0.9", "native_address": net.ParseIP(peer.Address), "native_port": int32(peer.Port)}},
			keyspaceMetadataQuery: {{"keyspace_name": "app", "durable_writes": true, "replication": map[string]string{"class": "org.apache.cassandra.locator.NetworkTopologyStrategy", "dc1": "2"}}},
		}
		f.data[node.ID][keyspaceDescribeQuery("app")] = keyspaceDescriptorFixture("2")
	}
	return f
}

func keyspaceDescriptorFixture(rf string) []map[string]any {
	return []map[string]any{{"keyspace_name": "app", "type": "keyspace", "name": "app", "create_statement": fmt.Sprintf("CREATE KEYSPACE app WITH replication = {'class': 'NetworkTopologyStrategy', 'dc1': '%s'} AND durable_writes = true;", rf)}}
}

func replaceMetadataField(f *fixtureMetadata, query, key string, value any) {
	for _, byQuery := range f.data {
		for _, row := range byQuery[query] {
			row[key] = value
		}
		if query == keyspaceMetadataQuery && key == "replication" {
			if replication, ok := value.(map[string]string); ok {
				byQuery[keyspaceDescribeQuery("app")] = keyspaceDescriptorFixture(replication["dc1"])
			}
		}
	}
}

func TestTargetSnapshotIsCompleteStableAndIndependent(t *testing.T) {
	f := topologyFixture(t)
	initial, err := readTargetFrom(t.Context(), f, "app")
	if err != nil || initial.Identity == "" || initial.ControlScope == "" || initial.SchemaVersion != metadataSchema || len(initial.Nodes) != 2 || initial.Nodes[0].ID != metadataNodeA {
		t.Fatalf("invalid target=%+v error=%v", initial, err)
	}
	for _, id := range []string{metadataNodeA, metadataNodeB} {
		if !slices.Contains(f.calls, metadataCall{id, localMetadataQuery}) || !slices.Contains(f.calls, metadataCall{id, peerMetadataQuery}) {
			t.Fatal("target proof skipped a member")
		}
	}
	// Ordinary DDL changes the global schema UUID, not the stable target ID.
	replaceMetadataField(f, localMetadataQuery, "schema_version", evidenceUUID(t, metadataChangedSchema))
	replaceMetadataField(f, peerMetadataQuery, "schema_version", evidenceUUID(t, metadataChangedSchema))
	updated, err := readTargetFrom(t.Context(), f, "app")
	if err != nil || initial.Identity != updated.Identity || initial.ControlScope != updated.ControlScope || initial.SchemaVersion == updated.SchemaVersion {
		t.Fatalf("own DDL invalidated target=%+v error=%v", updated, err)
	}
	for _, rows := range f.data[metadataNodeA][keyspaceMetadataQuery] {
		rows["replication"].(map[string]string)["dc1"] = "1"
	}
	if initial.Replication["dc1"] != "2" || updated.Replication["dc1"] != "2" {
		t.Fatal("target retained mutable driver metadata alias")
	}
}

func TestTargetChangesRequireNewApprovalButKeepControlScope(t *testing.T) {
	for _, change := range []func(*fixtureMetadata){
		func(f *fixtureMetadata) {
			replaceMetadataField(f, localMetadataQuery, "release_version", "5.0.10")
			replaceMetadataField(f, peerMetadataQuery, "release_version", "5.0.10")
		},
		func(f *fixtureMetadata) {
			for i := range f.nodes {
				f.nodes[i].Port = 9142
			}
			replaceMetadataField(f, localMetadataQuery, "rpc_port", int32(9142))
			replaceMetadataField(f, peerMetadataQuery, "native_port", int32(9142))
		},
	} {
		f := topologyFixture(t)
		before, err := readTargetFrom(t.Context(), f, "app")
		if err != nil {
			t.Fatal(err)
		}
		change(f)
		after, err := readTargetFrom(t.Context(), f, "app")
		if err != nil || before.Identity == after.Identity || before.ControlScope != after.ControlScope {
			t.Fatalf("physical approval/control separation failed: %+v error=%v", after, err)
		}
	}
}

func TestTargetRejectsMissingExtraChangingOrUnsafeMembers(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*fixtureMetadata)
	}{
		{"filtered member", func(f *fixtureMetadata) { f.nodes = f.nodes[:1] }},
		{"missing peer", func(f *fixtureMetadata) { f.data[metadataNodeA][peerMetadataQuery] = nil }},
		{"duplicate peer", func(f *fixtureMetadata) {
			f.data[metadataNodeA][peerMetadataQuery] = append(f.data[metadataNodeA][peerMetadataQuery], f.data[metadataNodeA][peerMetadataQuery][0])
		}},
		{"wrong local host", func(f *fixtureMetadata) {
			f.data[metadataNodeA][localMetadataQuery][0]["host_id"] = evidenceUUID(t, metadataNodeB)
		}},
		{"wrong peer route", func(f *fixtureMetadata) { f.data[metadataNodeA][peerMetadataQuery][0]["native_port"] = int32(9999) }},
		{"wildcard native address", func(f *fixtureMetadata) { f.data[metadataNodeA][localMetadataQuery][0]["rpc_address"] = net.IPv4zero }},
		{"schema disagreement", func(f *fixtureMetadata) {
			f.data[metadataNodeA][localMetadataQuery][0]["schema_version"] = evidenceUUID(t, metadataChangedSchema)
		}},
		{"wrong release", func(f *fixtureMetadata) { replaceMetadataField(f, localMetadataQuery, "release_version", "4.1.7") }},
		{"second DC", func(f *fixtureMetadata) { f.data[metadataNodeB][localMetadataQuery][0]["data_center"] = "dc2" }},
		{"unreachable", func(f *fixtureMetadata) { f.err = errors.New("private-driver-payload") }},
		{"changed discovered membership", func(f *fixtureMetadata) {
			f.onRoutes = func(f *fixtureMetadata, n int) {
				if n == 2 {
					f.nodes = f.nodes[:1]
				}
			}
		}},
		{"changed sampled schema", func(f *fixtureMetadata) {
			n := 0
			f.onRead = func(f *fixtureMetadata, _, query string) {
				if query == localMetadataQuery {
					n++
					if n == 3 {
						replaceMetadataField(f, localMetadataQuery, "schema_version", evidenceUUID(t, metadataChangedSchema))
					}
				}
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := topologyFixture(t)
			tc.change(f)
			_, err := readTargetFrom(t.Context(), f, "app")
			if !errors.Is(err, ErrTopology) || strings.Contains(err.Error(), "private-driver-payload") {
				t.Fatalf("unsafe topology accepted/leaked: %v", err)
			}
		})
	}
}

func TestTargetRequiresDurableNTSReplication(t *testing.T) {
	f := topologyFixture(t)
	full, err := readTargetFrom(t.Context(), f, "app")
	if err != nil {
		t.Fatal(err)
	}
	replaceMetadataField(f, keyspaceMetadataQuery, "replication", map[string]string{"class": "NetworkTopologyStrategy", "dc1": "1"})
	partial, err := readTargetFrom(t.Context(), f, "app")
	if err != nil || len(partial.Nodes) != 2 || partial.Identity == full.Identity || partial.ControlScope != full.ControlScope {
		t.Fatalf("RF1 must retain full membership and require fresh approval: %+v, %v", partial, err)
	}
	for _, tc := range []struct {
		name  string
		value any
		key   string
	}{
		{"zero RF", map[string]string{"class": "NetworkTopologyStrategy", "dc1": "0"}, "replication"},
		{"negative RF", map[string]string{"class": "NetworkTopologyStrategy", "dc1": "-1"}, "replication"},
		{"noncanonical RF", map[string]string{"class": "NetworkTopologyStrategy", "dc1": "01"}, "replication"},
		{"RF too large", map[string]string{"class": "NetworkTopologyStrategy", "dc1": "3"}, "replication"},
		{"transient RF", map[string]string{"class": "NetworkTopologyStrategy", "dc1": "2/1"}, "replication"},
		{"simple strategy", map[string]string{"class": "SimpleStrategy", "replication_factor": "2"}, "replication"},
		{"extra DC", map[string]string{"class": "NetworkTopologyStrategy", "dc1": "2", "dc2": "1"}, "replication"},
		{"non durable", false, "durable_writes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := topologyFixture(t)
			replaceMetadataField(f, keyspaceMetadataQuery, tc.key, tc.value)
			if _, err := readTargetFrom(t.Context(), f, "app"); !errors.Is(err, ErrTopology) {
				t.Fatalf("unsafe keyspace accepted: %v", err)
			}
		})
	}
	for _, name := range []string{"system", "SYSTEM_SCHEMA", "system_auth", "", `unsafe"`, "a.b"} {
		if validKeyspace(name) {
			t.Fatalf("unsafe keyspace accepted: %s", name)
		}
	}
	for _, name := range []string{"systems", "systematic", "SystemData", "gomigrate_fixture", "MixedCase"} {
		if !validKeyspace(name) {
			t.Fatalf("application keyspace rejected: %s", name)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	f = topologyFixture(t)
	if _, err := readTargetFrom(ctx, f, "app"); !errors.Is(err, context.Canceled) || len(f.calls) != 0 {
		t.Fatalf("canceled observation reached metadata: %v", err)
	}
	if _, err := readTarget(t.Context(), nil, "app"); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(f.nodes, topologyFixture(t).nodes) {
		t.Fatal("canceled read mutated producer routes")
	}
}

func TestTargetRejectsPersistedAndRuntimeKeyspaceDisagreement(t *testing.T) {
	for _, scenario := range []string{"runtime absent", "runtime RF differs", "runtime nondurable", "runtime name differs", "extra row", "permission failure"} {
		t.Run(scenario, func(t *testing.T) {
			f := topologyFixture(t)
			query := keyspaceDescribeQuery("app")
			switch scenario {
			case "runtime absent":
				delete(f.data[metadataNodeA], query)
			case "runtime RF differs":
				f.data[metadataNodeA][query] = keyspaceDescriptorFixture("1")
			case "runtime nondurable":
				f.data[metadataNodeA][query][0]["create_statement"] = strings.Replace(f.data[metadataNodeA][query][0]["create_statement"].(string), "true", "false", 1)
			case "runtime name differs":
				f.data[metadataNodeA][query][0]["name"] = "other"
			case "extra row":
				f.data[metadataNodeA][query] = append(f.data[metadataNodeA][query], f.data[metadataNodeA][query][0])
			case "permission failure":
				f.queryErrors = map[string]map[string]error{metadataNodeA: {query: errors.New("private permission details")}}
			}
			if _, err := readTargetFrom(t.Context(), f, "app"); !errors.Is(err, ErrTopology) || strings.Contains(err.Error(), "private") {
				t.Fatalf("matching persisted schema must not override runtime disagreement: %v", err)
			}
		})
	}
}
