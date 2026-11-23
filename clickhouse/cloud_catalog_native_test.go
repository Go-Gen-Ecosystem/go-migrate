// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package clickhouse_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	native "github.com/go-gen-ecosystem/go-migrate/clickhouse"
)

func nativeCloudGrammarSchema(t *testing.T, db *sql.DB) []string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var snapshot []string
	for _, query := range []string{
		"SELECT concat('database:',name,':',engine,':',toString(uuid)) FROM system.databases WHERE name NOT IN ('system','information_schema','INFORMATION_SCHEMA') ORDER BY name",
		"SELECT concat('table:',database,'.',name,':',engine,':',toString(uuid)) FROM system.tables WHERE database NOT IN ('system','information_schema','INFORMATION_SCHEMA') ORDER BY database,name",
	} {
		rows, err := db.QueryContext(ctx, query)
		if err != nil {
			t.Fatal("read Cloud grammar compatibility metadata snapshot failed")
		}
		for rows.Next() {
			var row string
			if err := rows.Scan(&row); err != nil {
				_ = rows.Close()
				t.Fatal("decode Cloud grammar compatibility metadata snapshot failed")
			}
			snapshot = append(snapshot, row)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			t.Fatal("finish Cloud grammar compatibility metadata snapshot failed")
		}
	}
	return snapshot
}

// This is upstream SQL grammar compatibility evidence only. The local fixture
// does not implement the managed Cloud Shared catalog or SharedMergeTree engine.
func TestNativeClickHouseCloudCatalogSQLGrammarCompatibilityOnly(t *testing.T) {
	f := nativeDDLClients(t)
	t.Log("Cloud catalog SQL grammar compatibility only: self-managed upstream fixture; no managed Cloud runtime, replication, history, or execution proof; read-only parser calls, no DDL")
	database := "gomigrate_cloud_grammar_" + nativeDDLToken(t)
	table := "events_" + nativeDDLToken(t)
	up := fmt.Sprintf("CREATE TABLE %s.%s (id UInt64) ENGINE = MergeTree ORDER BY id", database, table)
	down := fmt.Sprintf("DROP TABLE %s.%s", database, table)
	files := fstest.MapFS{
		"001_events.up.sql":   {Data: []byte(up)},
		"001_events.down.sql": {Data: []byte(down)},
	}
	if err := native.ValidateCloudCatalog(files, database); err != nil {
		t.Fatalf("Cloud profile rejected ordinary no-ON-CLUSTER grammar: %v", err)
	}
	want := []string{
		fmt.Sprintf("CREATE TABLE %s.%s (`id` UInt64) ENGINE = MergeTree ORDER BY id", database, table),
		down,
	}
	for node, db := range f.nodes {
		before := nativeCloudGrammarSchema(t, db)
		for i, statement := range []string{up, down} {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			var canonical string
			err := db.QueryRowContext(ctx, "SELECT formatQuerySingleLine(?)", statement).Scan(&canonical)
			cancel()
			if err != nil || canonical != want[i] {
				t.Fatalf("upstream Cloud SQL grammar compatibility differs node=%d statement=%d: got=%q want=%q error=%v", node+1, i, canonical, want[i], err)
			}
		}
		if after := nativeCloudGrammarSchema(t, db); !slices.Equal(before, after) {
			t.Fatal("read-only Cloud grammar compatibility calls created or changed catalog/control objects")
		}
	}
	selfManaged := strings.Replace(up, " (id UInt64)", " ON CLUSTER "+f.cluster+" (id UInt64)", 1)
	files["001_events.up.sql"] = &fstest.MapFile{Data: []byte(selfManaged)}
	if err := native.ValidateCloudCatalog(files, database); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatal("Cloud catalog profile accepted self-managed ON CLUSTER DDL")
	}
}
