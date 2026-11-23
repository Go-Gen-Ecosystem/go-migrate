// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cassandra

import "testing"

// Captured through two independent pinned clients from the owned Cassandra
// 5.0.9 fixture. Mixed-case names in the result metadata are CQL-quoted too.
const capturedRuntimeKeyspace = "gm_desc_14205ec107ab422cb3b97882cd64d785"
const capturedRuntimeTable = `CREATE TABLE gm_desc_14205ec107ab422cb3b97882cd64d785."ProbeTable" (
    "Tenant" uuid,
    "Bucket" int,
    "EventTime" timestamp,
    "Sequence" bigint,
    "Payload" text,
    PRIMARY KEY (("Tenant", "Bucket"), "EventTime", "Sequence")
) WITH ID = 504eec40-7a00-47e4-9bb3-d69d9f265b64
    AND CLUSTERING ORDER BY ("EventTime" ASC, "Sequence" ASC)
    AND additional_write_policy = '99p'
    AND allow_auto_snapshot = true
    AND bloom_filter_fp_chance = 0.01
    AND caching = {'keys': 'ALL', 'rows_per_partition': 'NONE'}
    AND cdc = false
    AND comment = ''
    AND compaction = {'class': 'org.apache.cassandra.db.compaction.SizeTieredCompactionStrategy', 'max_threshold': '32', 'min_threshold': '4'}
    AND compression = {'chunk_length_in_kb': '16', 'class': 'org.apache.cassandra.io.compress.LZ4Compressor'}
    AND memtable = 'default'
    AND crc_check_chance = 1.0
    AND default_time_to_live = 0
    AND extensions = {}
    AND gc_grace_seconds = 864000
    AND incremental_backups = true
    AND max_index_interval = 2048
    AND memtable_flush_period_in_ms = 0
    AND min_index_interval = 128
    AND read_repair = 'BLOCKING'
    AND speculative_retry = '99p';`

func TestCapturedCassandraRuntimeDescriptors(t *testing.T) {
	keyspace := "CREATE KEYSPACE gm_desc_14205ec107ab422cb3b97882cd64d785 WITH replication = {'class': 'NetworkTopologyStrategy', 'datacenter1': '2'}  AND durable_writes = true;"
	if !runtimeKeyspaceMatches(keyspace, capturedRuntimeKeyspace, map[string]string{"class": "org.apache.cassandra.locator.NetworkTopologyStrategy", "datacenter1": "2"}) {
		t.Fatal("captured live keyspace descriptor rejected")
	}
	table := tableEvidence{ID: "504eec40-7a00-47e4-9bb3-d69d9f265b64", Name: "ProbeTable", Columns: []columnEvidence{
		{Name: "Tenant", Type: "uuid", Kind: "partition_key", Position: 0, Order: "none"},
		{Name: "Bucket", Type: "int", Kind: "partition_key", Position: 1, Order: "none"},
		{Name: "EventTime", Type: "timestamp", Kind: "clustering", Position: 0, Order: "asc"},
		{Name: "Sequence", Type: "bigint", Kind: "clustering", Position: 1, Order: "asc"},
		{Name: "Payload", Type: "text", Kind: "regular", Position: -1, Order: "none"},
	}}
	sortColumns(table.Columns)
	rows := []map[string]any{{"keyspace_name": capturedRuntimeKeyspace, "type": "table", "name": `"ProbeTable"`, "create_statement": capturedRuntimeTable}}
	text, ok := descriptorRow(rows, capturedRuntimeKeyspace, "table", table.Name)
	if !ok || !runtimeTableMatches(text, capturedRuntimeKeyspace, table) {
		t.Fatal("captured live table descriptor rejected")
	}
	table.ID = metadataTable
	if runtimeTableMatches(text, capturedRuntimeKeyspace, table) {
		t.Fatal("captured live physical UUID did not bind the persisted evidence")
	}
}
