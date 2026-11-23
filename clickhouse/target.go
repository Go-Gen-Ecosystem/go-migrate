// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package clickhouse

import (
	"context"
	"database/sql"
	"strings"
)

const databaseTargetQuery = `SELECT toUInt64(_shard_num), engine, toString(uuid)
FROM clusterAllReplicas(?, system.databases) WHERE name = ?
ORDER BY _shard_num LIMIT 4097` + journalSettings

// Each configured endpoint must name an Atomic database with a persistent
// catalog UUID. Recycling a database name at just one endpoint invalidates
// the approval, even if the shared Keeper genesis still exists.
func databaseTarget(ctx context.Context, conn *sql.Conn, topology Topology, database string) (string, error) {
	rows, err := conn.QueryContext(ctx, databaseTargetQuery, topology.cluster, database)
	if err != nil {
		return "", readError(ctx, err)
	}
	defer func() { _ = rows.Close() }()
	ids := make([]string, len(topology.targets))
	for rows.Next() {
		var index uint64
		var engine, id string
		if err := rows.Scan(&index, &engine, &id); err != nil {
			return "", readError(ctx, err)
		}
		if index == 0 || index > uint64(len(ids)) || ids[index-1] != "" || engine != "Atomic" ||
			!serverID.MatchString(id) || id == "00000000-0000-0000-0000-000000000000" {
			return "", ErrJournalState
		}
		ids[index-1] = id
	}
	if err := finishRows(ctx, rows); err != nil {
		return "", err
	}
	for _, id := range ids {
		if id == "" {
			return "", ErrJournalState
		}
	}
	return digest("go-migrate/clickhouse/database/v1", topologyFingerprint(topology), database, strings.Join(ids, ",")), nil
}
