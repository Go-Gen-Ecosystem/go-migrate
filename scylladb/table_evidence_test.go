// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package scylladb

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	gocql "github.com/apache/cassandra-gocql-driver/v2"
	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/cqlschema"
)

const evidenceID = "11111111-2222-8333-8444-555555555555"
const tombstoneSample = "AgAAAAQAAABtb2RlBwAAAHRpbWVvdXQcAAAAcHJvcGFnYXRpb25fZGVsYXlfaW5fc2Vjb25kcwQAAAAzNjAw"

type tableFixture struct {
	*topologyFixture
	target    Topology
	statement Statement
	absent    map[string]bool
}

func (f *tableFixture) rows(ctx context.Context, host, query string, args ...any) ([]map[string]any, error) {
	if query == tableDescribeQuery(fixtureKeyspace, f.statement.Name) && f.absent[host] {
		return nil, errTableAbsent
	}
	switch query {
	case tableHeaderQuery, tableColumnQuery, tableExtraQuery, tableIndexesQuery, tableTriggersQuery:
		if len(args) != 2 || args[0] != fixtureKeyspace || args[1] != f.statement.Name {
			return nil, errors.New("incorrect table binding")
		}
	case tableViewsQuery:
		if len(args) != 1 || args[0] != fixtureKeyspace {
			return nil, errors.New("incorrect keyspace binding")
		}
	}
	return f.topologyFixture.rows(ctx, host, query, args...)
}
func tableTestFixture(t *testing.T) *tableFixture {
	t.Helper()
	base := topologyTestFixture()
	target, err := inspectKeyspace(t.Context(), base, fixtureKeyspace)
	if err != nil {
		t.Fatal(err)
	}
	st, err := cqlschema.Compile([]byte(`CREATE TABLE "Events" ("Tenant" uuid, "Bucket" int, "EventTime" timeuuid, "Sequence" bigint, payload text, PRIMARY KEY (("Tenant", "Bucket"), "EventTime", "Sequence"))`), reserved)
	if err != nil {
		t.Fatal(err)
	}
	f := &tableFixture{topologyFixture: base, target: target, statement: st, absent: make(map[string]bool)}
	for _, rows := range f.data {
		blob, err := base64.StdEncoding.DecodeString(tombstoneSample)
		if err != nil {
			t.Fatal(err)
		}
		rows[tableHeaderQuery] = []map[string]any{{"table_name": st.Name, "id": mustUUID(evidenceID), "flags": []string{"compound"}, "default_time_to_live": 0, "extensions": map[string][]byte{"tombstone_gc": blob}, "comment": "", "gc_grace_seconds": 864000, "bloom_filter_fp_chance": float64(.01), "caching": map[string]string{"keys": "ALL", "rows_per_partition": "ALL"}, "compaction": map[string]string{"class": "SizeTieredCompactionStrategy"}, "compression": map[string]string{"sstable_compression": "org.apache.cassandra.io.compress.LZ4Compressor"}, "crc_check_chance": float64(1), "read_repair_chance": float64(0), "dclocal_read_repair_chance": float64(0), "max_index_interval": 2048, "memtable_flush_period_in_ms": 0, "min_index_interval": 128, "speculative_retry": "99.0PERCENTILE"}}
		rows[tableExtraQuery] = []map[string]any{{"table_name": st.Name, "cdc": nil, "committed_by_group0": true, "partitioner": "", "version": mustUUID("5bc9c6b0-e756-11f1-8b18-a605c4447f2a")}}
		for _, column := range st.Columns {
			kind, pos, order := "regular", -1, "NONE"
			if i := slices.Index(st.PartitionKey, column.Name); i >= 0 {
				kind, pos = "partition_key", i
			}
			if i := slices.Index(st.ClusteringKey, column.Name); i >= 0 {
				kind, pos, order = "clustering", i, "ASC"
			}
			rows[tableColumnQuery] = append(rows[tableColumnQuery], map[string]any{"column_name": column.Name, "type": column.Type, "kind": kind, "position": pos, "clustering_order": order})
		}
		rows[tableIndexesQuery] = nil
		rows[tableTriggersQuery] = nil
		rows[tableViewsQuery] = nil
		rows[tableDescribeQuery(fixtureKeyspace, st.Name)] = []map[string]any{{"keyspace_name": fixtureKeyspace, "name": `"Events"`, "type": "table", "create_statement": runtimeFixture(st)}}
	}
	return f
}
func runtimeFixture(st Statement) string {
	statement := "CREATE TABLE " + cqlschema.Quote(fixtureKeyspace) + "." + cqlschema.Quote(st.Name) + strings.TrimPrefix(st.CQL, "CREATE TABLE "+cqlschema.Quote(st.Name)) + " WITH ID = " + evidenceID
	if len(st.ClusteringKey) > 0 {
		names := make([]string, len(st.ClusteringKey))
		for i, name := range st.ClusteringKey {
			names[i] = cqlschema.Quote(name) + " ASC"
		}
		statement += " AND CLUSTERING ORDER BY (" + strings.Join(names, ", ") + ")"
	}
	return statement + ` AND bloom_filter_fp_chance = 0.01 AND caching = {'keys': 'ALL', 'rows_per_partition': 'ALL'} AND comment = '' AND compaction = {'class': 'SizeTieredCompactionStrategy'} AND compression = {'sstable_compression': 'org.apache.cassandra.io.compress.LZ4Compressor'} AND crc_check_chance = 1 AND default_time_to_live = 0 AND gc_grace_seconds = 864000 AND max_index_interval = 2048 AND memtable_flush_period_in_ms = 0 AND min_index_interval = 128 AND speculative_retry = '99.0PERCENTILE' AND tombstone_gc = {'mode': 'timeout', 'propagation_delay_in_seconds': '3600'};`
}

func TestTableEvidenceMatchesAllMembersAndRuntime(t *testing.T) {
	f := tableTestFixture(t)
	e, err := inspectTableFrom(t.Context(), f, f.target, f.statement.Name, false)
	if err != nil {
		t.Fatal(err)
	}
	if e.ID != evidenceID || len(e.Fingerprint) != 64 || !e.matches(f.statement) {
		t.Fatalf("unexpected evidence: %+v", e)
	}
	for _, member := range f.target.members {
		for _, query := range []string{tableHeaderQuery, tableColumnQuery, tableExtraQuery, tableIndexesQuery, tableTriggersQuery, tableViewsQuery, tableDescribeQuery(fixtureKeyspace, f.statement.Name)} {
			if f.calls[member.ID+query] != 1 {
				t.Fatalf("missing independent read: %s", query)
			}
		}
	}
	// Columns are normalized by name; physical primary-key positions retain order.
	f2 := tableTestFixture(t)
	for _, rows := range f2.data {
		slices.Reverse(rows[tableColumnQuery])
	}
	again, err := inspectTableFrom(t.Context(), f2, f2.target, f2.statement.Name, false)
	if err != nil || e.Fingerprint != again.Fingerprint {
		t.Fatal("metadata order changes fingerprint", err)
	}
	clone := f.statement
	clone.PartitionKey = slices.Clone(clone.PartitionKey)
	slices.Reverse(clone.PartitionKey)
	if e.matches(clone) {
		t.Fatal("composite partition order lost")
	}
}

func TestTableEvidenceRejectsMaterialDriftAndDependencies(t *testing.T) {
	cases := []struct {
		query, field string
		value        any
	}{
		{tableHeaderQuery, "id", mustUUID("22222222-2222-8333-8444-555555555555")},
		{tableHeaderQuery, "default_time_to_live", 1}, {tableHeaderQuery, "gc_grace_seconds", 0}, {tableHeaderQuery, "comment", "private-value"},
		{tableHeaderQuery, "flags", []string{"compound", "dense"}}, {tableHeaderQuery, "extensions", map[string][]byte{}},
		{tableHeaderQuery, "bloom_filter_fp_chance", float64(.1)}, {tableHeaderQuery, "crc_check_chance", float64(0)},
		{tableHeaderQuery, "read_repair_chance", float64(1)}, {tableHeaderQuery, "dclocal_read_repair_chance", float64(1)},
		{tableHeaderQuery, "max_index_interval", 4096}, {tableHeaderQuery, "min_index_interval", 1}, {tableHeaderQuery, "memtable_flush_period_in_ms", 1},
		{tableHeaderQuery, "speculative_retry", "NONE"}, {tableHeaderQuery, "caching", map[string]string{"keys": "NONE", "rows_per_partition": "ALL"}},
		{tableHeaderQuery, "compression", map[string]string{}}, {tableHeaderQuery, "compaction", map[string]string{"class": "LeveledCompactionStrategy"}},
		{tableExtraQuery, "cdc", map[string]string{"enabled": "true"}}, {tableExtraQuery, "committed_by_group0", false}, {tableExtraQuery, "partitioner", "foreign"},
		{tableExtraQuery, "version", mustUUID("aaaaaaaa-1111-4111-8111-111111111111")},
		{tableColumnQuery, "type", "list<text>"}, {tableColumnQuery, "type", "text"}, {tableColumnQuery, "kind", "static"}, {tableColumnQuery, "position", 2}, {tableColumnQuery, "clustering_order", "DESC"},
	}
	for i, tc := range cases {
		t.Run(fmt.Sprintf("%d/%s", i, tc.field), func(t *testing.T) {
			f := tableTestFixture(t)
			f.data[f.target.members[0].ID][tc.query][0][tc.field] = tc.value
			if _, err := inspectTableFrom(t.Context(), f, f.target, f.statement.Name, false); !errors.Is(err, ErrEvidence) {
				t.Fatalf("drift certified: %v", err)
			}
		})
	}
	for _, query := range []string{tableHeaderQuery, tableExtraQuery, tableColumnQuery} {
		t.Run("duplicate/"+query, func(t *testing.T) {
			f := tableTestFixture(t)
			rows := f.data[f.target.members[0].ID][query]
			f.data[f.target.members[0].ID][query] = append(rows, rows[0])
			if _, err := inspectTableFrom(t.Context(), f, f.target, f.statement.Name, false); !errors.Is(err, ErrEvidence) {
				t.Fatal(err)
			}
		})
	}
	for _, query := range []string{tableIndexesQuery, tableTriggersQuery, tableViewsQuery} {
		f := tableTestFixture(t)
		f.data[f.target.members[0].ID][query] = []map[string]any{{"base_table_name": f.statement.Name, "view_name": "dependent"}}
		if _, err := inspectTableFrom(t.Context(), f, f.target, f.statement.Name, false); !errors.Is(err, ErrEvidence) {
			t.Fatal(err)
		}
	}
}

func TestTableEvidenceRequiresBothPhysicalAndTypedRuntimeAbsence(t *testing.T) {
	f := tableTestFixture(t)
	for host, rows := range f.data {
		rows[tableHeaderQuery] = nil
		rows[tableColumnQuery] = nil
		rows[tableExtraQuery] = nil
		f.absent[host] = true
	}
	e, err := inspectTableFrom(t.Context(), f, f.target, f.statement.Name, false)
	if err != nil || e.ID != "" || len(e.Fingerprint) != 64 {
		t.Fatal("clean missing table", err)
	}
	delete(f.absent, f.target.members[0].ID)
	if _, err := inspectTableFrom(t.Context(), f, f.target, f.statement.Name, false); !errors.Is(err, ErrEvidence) {
		t.Fatal("runtime present/raw absent accepted", err)
	}
	f = tableTestFixture(t)
	f.absent[f.target.members[0].ID] = true
	if _, err := inspectTableFrom(t.Context(), f, f.target, f.statement.Name, false); !errors.Is(err, ErrEvidence) {
		t.Fatal("runtime absent/raw present accepted", err)
	}
	query := tableDescribeQuery(fixtureKeyspace, f.statement.Name)
	if missingRuntimeTable(query, errors.New("Table 'Events' not found in keyspace '"+fixtureKeyspace+"'")) {
		t.Fatal("plain text masquerades as typed absence")
	}
}

func TestTableEvidenceRuntimeDescriptorRejectsFalseProof(t *testing.T) {
	cases := []func(string) string{
		func(s string) string {
			return strings.ReplaceAll(s, evidenceID, "22222222-2222-8333-8444-555555555555")
		},
		func(s string) string { return strings.Replace(s, `"Tenant" uuid`, `"Tenant" text`, 1) },
		func(s string) string { return strings.Replace(s, "'mode': 'timeout'", "'mode': 'repair'", 1) },
		func(s string) string {
			return strings.Replace(s, "default_time_to_live = 0", "default_time_to_live = 1", 1)
		},
		func(s string) string {
			return strings.Replace(s, "AND comment = ''", "AND comment = 'WITH ID = "+evidenceID+"'", 1)
		},
		func(s string) string { return strings.TrimSuffix(s, ";") + " AND cdc = {'enabled': 'true'};" },
		func(s string) string { return strings.TrimSuffix(s, ";") + " AND unknown_future_option = false;" },
		func(s string) string { return s + " DROP TABLE other;" },
		func(s string) string { return strings.Replace(s, " AND crc_check_chance = 1", "", 1) },
	}
	for i, change := range cases {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			f := tableTestFixture(t)
			row := f.data[f.target.members[0].ID][tableDescribeQuery(fixtureKeyspace, f.statement.Name)][0]
			row["create_statement"] = change(row["create_statement"].(string))
			if _, err := inspectTableFrom(t.Context(), f, f.target, f.statement.Name, false); !errors.Is(err, ErrEvidence) {
				t.Fatal(err)
			}
		})
	}
}

func TestTableEvidenceContextTargetAndProtectedShape(t *testing.T) {
	f := tableTestFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := inspectTableFrom(ctx, f, f.target, f.statement.Name, false); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	f.change = func(f *topologyFixture, _ string, q string, n int) {
		if q == localQuery && n == 3 {
			for _, rows := range f.data {
				for _, q := range []string{localQuery, peersQuery} {
					for _, row := range rows[q] {
						row["schema_version"] = mustUUID("bbbbbbbb-1111-4111-8111-111111111111")
					}
				}
			}
		}
	}
	if _, err := inspectTableFrom(t.Context(), f, f.target, f.statement.Name, false); !errors.Is(err, migrate.ErrPlanChanged) {
		t.Fatal("schema changed around table read", err)
	}
	for _, name := range []string{"gomigrate_history", "other.name", "private; DROP TABLE x"} {
		if _, err := inspectTableFrom(t.Context(), f, f.target, name, false); !errors.Is(err, migrate.ErrInvalidArgument) {
			t.Fatal(err)
		}
	}
	if _, err := inspectTable(t.Context(), nil, f.target, f.statement.Name); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatal(err)
	}
	f = tableTestFixture(t)
	f.failure = errors.New("private-password")
	if _, err := inspectTableFrom(t.Context(), f, f.target, f.statement.Name, false); !errors.Is(err, ErrEvidence) || strings.Contains(err.Error(), "private-password") {
		t.Fatal(err)
	}
}

func TestTableEvidenceDecodesCapturedTombstoneExtension(t *testing.T) {
	data, err := base64.StdEncoding.DecodeString(tombstoneSample)
	if err != nil {
		t.Fatal(err)
	}
	if !defaultTombstoneExtension(data) {
		t.Fatal("real6.2.3 extension rejected")
	}
	for _, bad := range [][]byte{nil, data[:len(data)-1], append(slices.Clone(data), 0), []byte("mode=timeout"), slices.Replace(slices.Clone(data), 4, 5, 99)} {
		if defaultTombstoneExtension(bad) {
			t.Fatal("invalid extension certified")
		}
	}
}

type tableRequestError struct {
	code    int
	message string
}

func (e tableRequestError) Code() int       { return e.code }
func (e tableRequestError) Message() string { return e.message }
func (e tableRequestError) Error() string   { return e.message }
func TestTableEvidenceExactTypedMissingClassification(t *testing.T) {
	query := tableDescribeQuery(fixtureKeyspace, "Events")
	message := "Table 'Events' not found in keyspace '" + fixtureKeyspace + "'"
	if !missingRuntimeTable(query, tableRequestError{gocql.ErrCodeInvalid, message}) {
		t.Fatal("exact typed absence rejected")
	}
	for _, err := range []error{tableRequestError{gocql.ErrCodeSyntax, message}, tableRequestError{gocql.ErrCodeUnauthorized, message}, tableRequestError{gocql.ErrCodeInvalid, "'" + fixtureKeyspace + "' not found in keyspaces"}, tableRequestError{gocql.ErrCodeInvalid, message + " extra"}, context.DeadlineExceeded} {
		if missingRuntimeTable(query, err) {
			t.Fatal("unproven absence", err)
		}
	}
	if missingRuntimeTable("SELECT * FROM other", tableRequestError{gocql.ErrCodeInvalid, message}) {
		t.Fatal("foreign query absence")
	}
}

func TestJournalTableUsesExactSharedPhysicalProof(t *testing.T) {
	f := tableTestFixture(t)
	st, err := cqlschema.Compile([]byte("CREATE TABLE journal_shape (slot text PRIMARY KEY, identity text, revision bigint, payload text)"), reserved)
	if err != nil {
		t.Fatal(err)
	}
	oldName := f.statement.Name
	st.Name = "gomigrate_history"
	st.CQL = strings.Replace(st.CQL, `"journal_shape"`, `"gomigrate_history"`, 1)
	f.statement = st
	for _, rows := range f.data {
		rows[tableHeaderQuery][0]["table_name"] = st.Name
		rows[tableExtraQuery][0]["table_name"] = st.Name
		rows[tableColumnQuery] = nil
		for _, c := range st.Columns {
			kind, pos := "regular", -1
			if c.Name == "slot" {
				kind, pos = "partition_key", 0
			}
			rows[tableColumnQuery] = append(rows[tableColumnQuery], map[string]any{"column_name": c.Name, "type": c.Type, "kind": kind, "position": pos, "clustering_order": "NONE"})
		}
		delete(rows, tableDescribeQuery(fixtureKeyspace, oldName))
		rows[tableDescribeQuery(fixtureKeyspace, st.Name)] = []map[string]any{{"keyspace_name": fixtureKeyspace, "name": st.Name, "type": "table", "create_statement": runtimeFixture(st)}}
	}
	id, exists, err := inspectJournalTableFrom(t.Context(), f, fixtureKeyspace)
	if err != nil || !exists || id != evidenceID {
		t.Fatal("exact journal shape rejected", err)
	}
	for _, rows := range f.data {
		for _, column := range rows[tableColumnQuery] {
			if column["column_name"] == "payload" {
				column["type"] = "blob"
			}
		}
		rows[tableDescribeQuery(fixtureKeyspace, st.Name)][0]["create_statement"] = strings.Replace(runtimeFixture(st), `"payload" text`, `"payload" blob`, 1)
	}
	if _, _, err := inspectJournalTableFrom(t.Context(), f, fixtureKeyspace); !errors.Is(err, ErrEvidence) {
		t.Fatal("foreign journal shape admitted", err)
	}
}

func TestTableEvidenceRefusesViewOccupyingAbsentTableName(t *testing.T) {
	f := tableTestFixture(t)
	for host, rows := range f.data {
		rows[tableHeaderQuery] = nil
		rows[tableColumnQuery] = nil
		rows[tableExtraQuery] = nil
		f.absent[host] = true
	}
	f.data[f.target.members[0].ID][tableViewsQuery] = []map[string]any{{"base_table_name": "other_base", "view_name": f.statement.Name}}
	if _, err := inspectTableFrom(t.Context(), f, f.target, f.statement.Name, false); !errors.Is(err, ErrEvidence) {
		t.Fatal("occupied view namespace certified as absent", err)
	}
}
