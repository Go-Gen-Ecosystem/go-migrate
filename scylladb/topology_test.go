// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package scylladb

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	gocql "github.com/apache/cassandra-gocql-driver/v2"
	migrate "github.com/go-gen-ecosystem/go-migrate"
)

const (
	fixtureKeyspace = "gomigrate_target"
	fixtureGroup    = "8d579640-e755-11f1-8b18-a605c4447f2a"
	fixtureSchema   = "a88be01e-e756-11f1-0746-bd0df470acda"
)

type topologyFixture struct {
	endpoints    []route
	data         map[string]map[string][]map[string]any
	calls        map[string]int
	change       func(*topologyFixture, string, string, int)
	failure      error
	routeReads   int
	changeRoutes bool
}

func (f *topologyFixture) routes() ([]route, error) {
	f.routeReads++
	if f.changeRoutes && f.routeReads > 1 {
		return f.endpoints[:1], nil
	}
	return slices.Clone(f.endpoints), nil
}
func (f *topologyFixture) rows(ctx context.Context, host, query string, args ...any) ([]map[string]any, error) {
	if _, ok := ctx.Deadline(); !ok {
		return nil, errors.New("unbounded read")
	}
	if (query == keyspaceQuery || query == tabletsQuery) && (len(args) != 1 || args[0] != fixtureKeyspace) {
		return nil, errors.New("unexpected namespace binding")
	}
	key := host + query
	f.calls[key]++
	if f.change != nil {
		f.change(f, host, query, f.calls[key])
	}
	if f.failure != nil {
		return nil, f.failure
	}
	rows, ok := f.data[host][query]
	if !ok {
		return nil, fmt.Errorf("unexpected metadata query")
	}
	return rows, nil
}
func topologyTestFixture() *topologyFixture {
	f := &topologyFixture{
		endpoints: []route{
			{ID: "12da1a97-78d3-4296-9a65-6f2a215c0f3e", Address: "127.0.0.72", Port: 19042},
			{ID: "2847643d-4b08-41e4-8a41-4b9f1df06ffc", Address: "127.0.0.71", Port: 19042},
		},
		data: make(map[string]map[string][]map[string]any), calls: make(map[string]int),
	}
	for i, r := range f.endpoints {
		local := func(j int) map[string]any {
			other := f.endpoints[j]
			return map[string]any{"host_id": mustUUID(other.ID), "cluster_name": "gomigrate_scylla_20261123", "data_center": "datacenter1", "rack": "rack1", "release_version": "3.0.8", "schema_version": mustUUID(fixtureSchema), "rpc_address": net.ParseIP(other.Address), "tokens": []string{strconv.Itoa(j)}}
		}
		rows := map[string][]map[string]any{
			localQuery: {local(i)}, peersQuery: {local(1 - i)},
			versionQuery:  {{"version": "6.2.3-0.20250119.bff9ddde1283", "build_id": "1d62472ad27cbcd54a8de19cc9171ebf3cde0af7", "build_mode": "release"}},
			portQuery:     {{"name": "native_transport_port", "value": "19042"}},
			groupQuery:    {{"key": "raft_group0_id", "value": fixtureGroup}},
			keyspaceQuery: {{"keyspace_name": fixtureKeyspace, "durable_writes": true, "replication": map[string]string{"class": "org.apache.cassandra.locator.NetworkTopologyStrategy", "datacenter1": "2"}}},
			tabletsQuery:  {},
			"DESCRIBE ONLY KEYSPACE " + quoteKeyspace(fixtureKeyspace): {{"keyspace_name": fixtureKeyspace, "type": "keyspace", "name": fixtureKeyspace, "create_statement": fixtureDescriptor(2)}},
		}
		for j, node := range f.endpoints {
			rows[raftQuery] = append(rows[raftQuery], map[string]any{"group_id": mustUUID(fixtureGroup), "disposition": "CURRENT", "server_id": mustUUID(node.ID), "can_vote": true})
			rows[topologyQuery] = append(rows[topologyQuery], map[string]any{"key": "topology", "host_id": mustUUID(node.ID), "datacenter": "datacenter1", "rack": "rack1", "release_version": "3.0.8", "node_state": "normal", "num_tokens": 1, "tokens": []string{strconv.Itoa(j)}, "transition_state": "", "topology_request": "", "global_topology_request": ""})
		}
		f.data[r.ID] = rows
	}
	return f
}
func mustUUID(s string) gocql.UUID {
	v, err := gocql.ParseUUID(s)
	if err != nil {
		panic(err)
	}
	return v
}
func fixtureDescriptor(rf int) string {
	return fmt.Sprintf("CREATE KEYSPACE %s WITH replication = {'class': 'org.apache.cassandra.locator.NetworkTopologyStrategy', 'datacenter1': '%d'} AND durable_writes = true AND tablets = {'enabled': false};", fixtureKeyspace, rf)
}

func TestInspectKeyspaceCompleteAndImmutable(t *testing.T) {
	f := topologyTestFixture()
	got, err := inspectKeyspace(t.Context(), f, fixtureKeyspace)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Identity()) != 64 || got.Keyspace() != fixtureKeyspace || got.ReplicationFactor() != 2 || len(got.Members()) != 2 {
		t.Fatalf("unexpected topology: %+v", got)
	}
	members := got.Members()
	members[0].Address = "changed"
	if got.Members()[0].Address == "changed" {
		t.Fatal("member alias")
	}
	for _, r := range f.endpoints {
		for query := range f.data[r.ID] {
			if f.calls[r.ID+query] != 2 {
				t.Fatalf("query was not bracketed: %s", query)
			}
		}
	}
	if f.routeReads != 2 {
		t.Fatal("routes not bracketed")
	}
	// Numeric host order and row enumeration never become approval authority.
	reversed := topologyTestFixture()
	slices.Reverse(reversed.endpoints)
	for _, rows := range reversed.data {
		slices.Reverse(rows[peersQuery])
		slices.Reverse(rows[raftQuery])
		slices.Reverse(rows[topologyQuery])
	}
	reordered, err := inspectKeyspace(t.Context(), reversed, fixtureKeyspace)
	if err != nil || reordered.Identity() != got.Identity() {
		t.Fatal("ordering changes target", err)
	}
	// Successful ordinary DDL changes schema UUIDs, not physical target identity.
	ddl := topologyTestFixture()
	for _, rows := range ddl.data {
		for _, query := range []string{localQuery, peersQuery} {
			for _, row := range rows[query] {
				row["schema_version"] = mustUUID("bbbbbbbb-1111-4111-8111-111111111111")
			}
		}
	}
	after, err := inspectKeyspace(t.Context(), ddl, fixtureKeyspace)
	if err != nil || after.Identity() != got.Identity() {
		t.Fatal("DDL changed physical identity", err)
	}
	rf1 := topologyTestFixture()
	for _, rows := range rf1.data {
		rows[keyspaceQuery][0]["replication"].(map[string]string)["datacenter1"] = "1"
		rows["DESCRIBE ONLY KEYSPACE "+quoteKeyspace(fixtureKeyspace)][0]["create_statement"] = fixtureDescriptor(1)
	}
	one, err := inspectKeyspace(t.Context(), rf1, fixtureKeyspace)
	if err != nil || one.ReplicationFactor() != 1 || one.Identity() == got.Identity() {
		t.Fatal("RF1 identity", err)
	}
}

func TestInspectKeyspaceRejectsIncompleteOrForeignEvidence(t *testing.T) {
	tests := []struct {
		name, query, field string
		value              any
	}{
		{"wrong-host", localQuery, "host_id", mustUUID("aaaaaaaa-1111-4111-8111-111111111111")},
		{"wildcard-address", localQuery, "rpc_address", net.IPv4zero},
		{"foreign-schema", localQuery, "schema_version", mustUUID("aaaaaaaa-1111-4111-8111-111111111111")},
		{"missing-schema", localQuery, "schema_version", nil},
		{"no-tokens", localQuery, "tokens", []string{}},
		{"invalid-token", localQuery, "tokens", []string{"01"}},
		{"duplicate-token", localQuery, "tokens", []string{"1", "1"}},
		{"wrong-address", peersQuery, "rpc_address", net.ParseIP("127.0.0.99")},
		{"wrong-port", portQuery, "value", "9042"},
		{"wrong-product", versionQuery, "version", "5.0.9"},
		{"unsupported-product", versionQuery, "version", "6.3.0"},
		{"nonrelease", versionQuery, "build_mode", "debug"},
		{"missing-build", versionQuery, "build_id", nil},
		{"different-group", groupQuery, "value", "aaaaaaaa-1111-4111-8111-111111111111"},
		{"previous-voter", raftQuery, "disposition", "PREVIOUS"},
		{"nonvoter", raftQuery, "can_vote", false},
		{"missing-voter-flag", raftQuery, "can_vote", nil},
		{"wrong-voter-group", raftQuery, "group_id", mustUUID("aaaaaaaa-1111-4111-8111-111111111111")},
		{"not-normal", topologyQuery, "node_state", "leaving"},
		{"zero-token-node", topologyQuery, "num_tokens", 0},
		{"token-count", topologyQuery, "num_tokens", 2},
		{"wrong-authoritative-token", topologyQuery, "tokens", []string{"9"}},
		{"missing-authoritative-token", topologyQuery, "tokens", nil},
		{"transition", topologyQuery, "transition_state", "join_group0"},
		{"topology-request", topologyQuery, "topology_request", "remove"},
		{"global-request", topologyQuery, "global_topology_request", "new_cdc_generation"},
		{"null-transition", topologyQuery, "transition_state", nil},
		{"second-dc", topologyQuery, "datacenter", "anotherdc"},
		{"nondurable", keyspaceQuery, "durable_writes", false},
		{"transient-rf", keyspaceQuery, "replication", map[string]string{"class": "NetworkTopologyStrategy", "datacenter1": "2/1"}},
		{"zero-rf", keyspaceQuery, "replication", map[string]string{"class": "NetworkTopologyStrategy", "datacenter1": "0"}},
		{"excess-rf", keyspaceQuery, "replication", map[string]string{"class": "NetworkTopologyStrategy", "datacenter1": "3"}},
		{"simple-strategy", keyspaceQuery, "replication", map[string]string{"class": "SimpleStrategy", "replication_factor": "2"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := topologyTestFixture()
			f.data[f.endpoints[0].ID][tc.query][0][tc.field] = tc.value
			if _, err := inspectKeyspace(t.Context(), f, fixtureKeyspace); !errors.Is(err, ErrTopology) {
				t.Fatalf("accepted incomplete evidence: %v", err)
			}
		})
	}
	for _, query := range []string{localQuery, versionQuery, portQuery, groupQuery, raftQuery, topologyQuery, keyspaceQuery, peersQuery} {
		t.Run("missing/"+query, func(t *testing.T) {
			f := topologyTestFixture()
			f.data[f.endpoints[0].ID][query] = nil
			if _, err := inspectKeyspace(t.Context(), f, fixtureKeyspace); !errors.Is(err, ErrTopology) {
				t.Fatal(err)
			}
		})
		t.Run("duplicate/"+query, func(t *testing.T) {
			f := topologyTestFixture()
			rows := f.data[f.endpoints[0].ID][query]
			f.data[f.endpoints[0].ID][query] = append(rows, rows[0])
			if _, err := inspectKeyspace(t.Context(), f, fixtureKeyspace); !errors.Is(err, ErrTopology) {
				t.Fatal(err)
			}
		})
	}
	t.Run("filtered-discovery", func(t *testing.T) {
		f := topologyTestFixture()
		f.endpoints = f.endpoints[:1]
		if _, err := inspectKeyspace(t.Context(), f, fixtureKeyspace); !errors.Is(err, ErrTopology) {
			t.Fatal(err)
		}
	})
	t.Run("tablets-zero", func(t *testing.T) {
		f := topologyTestFixture()
		f.data[f.endpoints[0].ID][tabletsQuery] = []map[string]any{{"keyspace_name": fixtureKeyspace, "initial_tablets": 0}}
		if _, err := inspectKeyspace(t.Context(), f, fixtureKeyspace); !errors.Is(err, ErrTopology) {
			t.Fatal(err)
		}
	})
}

func TestInspectKeyspaceBracketsChangesAndSanitizesFailures(t *testing.T) {
	for _, query := range []string{localQuery, versionQuery, portQuery, groupQuery, raftQuery, topologyQuery, keyspaceQuery, tabletsQuery, "DESCRIBE ONLY KEYSPACE " + quoteKeyspace(fixtureKeyspace)} {
		t.Run(query, func(t *testing.T) {
			f := topologyTestFixture()
			f.change = func(f *topologyFixture, host, q string, n int) {
				if q == query && n == 2 {
					f.data[host][q] = nil
					if q == tabletsQuery {
						f.data[host][q] = []map[string]any{{"initial_tablets": 0}}
					}
				}
			}
			if _, err := inspectKeyspace(t.Context(), f, fixtureKeyspace); !errors.Is(err, ErrTopology) {
				t.Fatal(err)
			}
		})
	}
	f := topologyTestFixture()
	f.changeRoutes = true
	if _, err := inspectKeyspace(t.Context(), f, fixtureKeyspace); !errors.Is(err, ErrTopology) {
		t.Fatal(err)
	}
	for _, cause := range []error{errors.New("private-password-server-payload"), context.Canceled, context.DeadlineExceeded} {
		f := topologyTestFixture()
		f.failure = cause
		_, err := inspectKeyspace(t.Context(), f, fixtureKeyspace)
		if !errors.Is(err, ErrTopology) || strings.Contains(err.Error(), "private-password") || cause == context.Canceled && !errors.Is(err, context.Canceled) || cause == context.DeadlineExceeded && !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	f = topologyTestFixture()
	if _, err := inspectKeyspace(ctx, f, fixtureKeyspace); !errors.Is(err, context.Canceled) || len(f.calls) != 0 {
		t.Fatal(err)
	}
	ctx, done := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer done()
	if _, err := inspectKeyspace(ctx, topologyTestFixture(), fixtureKeyspace); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	if _, err := InspectKeyspace(t.Context(), nil, fixtureKeyspace); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatal(err)
	}
	var nilContext context.Context
	if _, err := inspectKeyspace(nilContext, topologyTestFixture(), fixtureKeyspace); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatal(err)
	}
	for _, name := range []string{"", "system", "SYSTEM_schema", "other.name", "private; DROP TABLE x"} {
		if _, err := inspectKeyspace(t.Context(), topologyTestFixture(), name); !errors.Is(err, migrate.ErrInvalidArgument) {
			t.Fatal(err)
		}
	}
}

func TestRuntimeKeyspaceRequiresExplicitVnodesAndMatchingShape(t *testing.T) {
	descriptor := "DESCRIBE ONLY KEYSPACE " + quoteKeyspace(fixtureKeyspace)
	for _, change := range []func(map[string]any){
		func(r map[string]any) { r["type"] = "table" }, func(r map[string]any) { r["name"] = "foreign" },
		func(r map[string]any) {
			r["create_statement"] = strings.ReplaceAll(fixtureDescriptor(2), " AND tablets = {'enabled': false}", "")
		},
		func(r map[string]any) {
			r["create_statement"] = strings.ReplaceAll(fixtureDescriptor(2), "'enabled': false", "'enabled': true")
		},
		func(r map[string]any) { r["create_statement"] = fixtureDescriptor(1) },
		func(r map[string]any) { r["create_statement"] = fixtureDescriptor(2) + " DROP KEYSPACE x;" },
		func(r map[string]any) {
			r["create_statement"] = strings.ReplaceAll(fixtureDescriptor(2), "'class'", "'datacenter1'")
		},
		func(r map[string]any) { r["create_statement"] = strings.Repeat(" ", 4097) + fixtureDescriptor(2) },
	} {
		f := topologyTestFixture()
		change(f.data[f.endpoints[0].ID][descriptor][0])
		if _, err := inspectKeyspace(t.Context(), f, fixtureKeyspace); !errors.Is(err, ErrTopology) {
			t.Fatal(err)
		}
	}
}

func TestInspectKeyspaceTransportAndStableIdentityDetails(t *testing.T) {
	base, err := inspectKeyspace(t.Context(), topologyTestFixture(), fixtureKeyspace)
	if err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*topologyFixture){
		func(f *topologyFixture) {
			for _, rows := range f.data {
				rows[versionQuery][0]["build_id"] = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
			}
		},
		func(f *topologyFixture) {
			for _, rows := range f.data {
				rows[versionQuery][0]["version"] = "6.2.4-0.20250120.aaaaaaaaaaaa"
			}
		},
		func(f *topologyFixture) {
			for _, rows := range f.data {
				rows[groupQuery][0]["value"] = "aaaaaaaa-1111-4111-8111-111111111111"
				for _, row := range rows[raftQuery] {
					row["group_id"] = mustUUID("aaaaaaaa-1111-4111-8111-111111111111")
				}
			}
		},
	} {
		f := topologyTestFixture()
		change(f)
		got, err := inspectKeyspace(t.Context(), f, fixtureKeyspace)
		if err != nil || got.Identity() == base.Identity() {
			t.Fatal("physical identity not bound", err)
		}
	}
	for _, row := range []map[string]any{
		{"name": "native_transport_port_ssl", "value": "9142"},
		{"name": "native_transport_port_ssl", "value": "0"},
	} {
		f := topologyTestFixture()
		for _, rows := range f.data {
			rows[portQuery] = append(rows[portQuery], row)
		}
		got, err := inspectKeyspace(t.Context(), f, fixtureKeyspace)
		if err != nil || got.Identity() != base.Identity() {
			t.Fatal("unused transport port altered route identity", err)
		}
	}
	if !matchesPort([]map[string]any{{"name": "native_transport_port", "value": "9042"}, {"name": "native_transport_port_ssl", "value": "9142"}}, 9142) {
		t.Fatal("secure native route rejected")
	}
	for _, rows := range [][]map[string]any{
		{{"name": "native_transport_port", "value": "09042"}},
		{{"name": "native_transport_port", "value": "-1"}},
		{{"name": "native_transport_port_ssl", "value": "0"}},
		{{"name": "native_transport_port", "value": "9042"}, {"name": "native_transport_port", "value": "9142"}},
		{{"name": "foreign-port", "value": "9042"}},
	} {
		if matchesPort(rows, 9042) {
			t.Fatal("invalid port metadata accepted")
		}
	}
	// No translated or ambiguous numeric route may be approved.
	for _, routes := range [][]route{
		nil, {topologyTestFixture().endpoints[0], topologyTestFixture().endpoints[0]},
		{{ID: fixtureGroup, Address: "0.0.0.0", Port: 9042}},
		{{ID: fixtureGroup, Address: "host.invalid", Port: 9042}},
		{{ID: fixtureGroup, Address: "127.0.0.1", Port: 0}},
	} {
		if _, err := normalizeRoutes(routes); !errors.Is(err, ErrTopology) {
			t.Fatal(err)
		}
	}
}

func TestInspectKeyspaceRetiredRowsAndTokenOwnership(t *testing.T) {
	f := topologyTestFixture()
	for _, rows := range f.data {
		rows[topologyQuery] = append(rows[topologyQuery], map[string]any{"key": "topology", "host_id": mustUUID("aaaaaaaa-1111-4111-8111-111111111111"), "datacenter": "datacenter1", "rack": "oldrack", "release_version": "3.0.8", "node_state": "left", "num_tokens": nil, "transition_state": "", "topology_request": "", "global_topology_request": ""})
	}
	if _, err := inspectKeyspace(t.Context(), f, fixtureKeyspace); err != nil {
		t.Fatal("retired nonvoter should not enlarge active roster", err)
	}
	f = topologyTestFixture()
	for _, rows := range f.data {
		rows[topologyQuery][0]["node_state"] = "left"
	}
	if _, err := inspectKeyspace(t.Context(), f, fixtureKeyspace); !errors.Is(err, ErrTopology) {
		t.Fatal("retired voter certified", err)
	}
	f = topologyTestFixture()
	for _, rows := range f.data {
		for _, query := range []string{localQuery, peersQuery} {
			for _, row := range rows[query] {
				row["tokens"] = []string{"1"}
			}
		}
	}
	if _, err := inspectKeyspace(t.Context(), f, fixtureKeyspace); !errors.Is(err, ErrTopology) {
		t.Fatal("overlapping token ownership", err)
	}
}

func TestRuntimeDescriptorCaseAndHyphenatedDC(t *testing.T) {
	name := "MixedCase"
	row := map[string]any{"keyspace_name": quoteKeyspace(name), "name": quoteKeyspace(name), "type": "keyspace", "create_statement": strings.ReplaceAll(strings.ReplaceAll(fixtureDescriptor(2), fixtureKeyspace, quoteKeyspace(name)), "datacenter1", "us-east-1")}
	if !runtimeKeyspace([]map[string]any{row}, name, "us-east-1", 2) {
		t.Fatal("quoted namespace/hyphen DC rejected")
	}
	row["create_statement"] = strings.ReplaceAll(row["create_statement"].(string), quoteKeyspace(name), name)
	if runtimeKeyspace([]map[string]any{row}, name, "us-east-1", 2) {
		t.Fatal("unquoted mixed-case name falsely preserved case")
	}
}

func TestInspectKeyspaceBoundsRetiredRosterSeparately(t *testing.T) {
	f := topologyTestFixture()
	for _, rows := range f.data {
		for i := 2; i < maxTopologyRows; i++ {
			rows[topologyQuery] = append(rows[topologyQuery], map[string]any{"key": "topology", "host_id": mustUUID(fmt.Sprintf("%08x-1111-4111-8111-111111111111", i)), "datacenter": "datacenter1", "rack": "oldrack", "release_version": "3.0.8", "node_state": "left", "transition_state": "", "topology_request": "", "global_topology_request": ""})
		}
	}
	if metadataRowLimit(topologyQuery) <= maxMembers {
		t.Fatal("retired roster shares active route cap")
	}
	if _, err := inspectKeyspace(t.Context(), f, fixtureKeyspace); err != nil {
		t.Fatal("bounded retired history rejected", err)
	}
	f = topologyTestFixture()
	rows := f.data[f.endpoints[0].ID][topologyQuery]
	f.data[f.endpoints[0].ID][topologyQuery] = make([]map[string]any, maxTopologyRows+1)
	f.data[f.endpoints[0].ID][topologyQuery][0] = rows[0]
	if _, err := inspectKeyspace(t.Context(), f, fixtureKeyspace); !errors.Is(err, ErrTopology) {
		t.Fatal("unbounded topology sample", err)
	}
}
