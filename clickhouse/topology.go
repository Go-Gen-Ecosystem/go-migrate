// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

// Package clickhouse runs versioned distributed table migrations on self-managed
// ClickHouse with a Keeper-backed journal. It can also inspect retained DDL
// evidence independently. Callers supply a database/sql DB opened with the
// official clickhouse-go/v2 driver.
package clickhouse

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"regexp"
	"slices"
)

// ErrInvalidInput identifies unsupported identifiers, nil inputs, or a topology
// that was not obtained from SnapshotCluster on the supplied DB.
var ErrInvalidInput = errors.New("invalid ClickHouse evidence input")

// ErrTopology means the cluster has no usable, bounded, unambiguous membership.
var ErrTopology = errors.New("cannot freeze ClickHouse cluster topology")

// ErrRead identifies a metadata read failure without exposing driver diagnostics.
var ErrRead = errors.New("ClickHouse evidence read failed")

const maxTargets = 4096

var (
	clusterName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)
	entryName   = regexp.MustCompile(`^query-[0-9]{10,20}$`)
	hostName    = regexp.MustCompile(`^[A-Za-z0-9_.:\[\]-]{1,255}$`)
	serverID    = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
)

// Retain caller resource limits but require an error, never partial success, if
// one is exceeded. Cached results cannot establish live membership or completion.
const completeReadSettings = `use_query_cache = 0, result_overflow_mode = 'throw', read_overflow_mode = 'throw',
read_overflow_mode_leaf = 'throw', timeout_overflow_mode = 'throw',
timeout_overflow_mode_leaf = 'throw', sort_overflow_mode = 'throw'`

const evidenceSettings = `
SETTINGS max_result_rows = 4097, max_result_bytes = 4194304,
` + completeReadSettings

const topologyQuery = `SELECT toString(serverUUID()), host_name, port, shard_num, replica_num
FROM system.clusters WHERE cluster = ?
ORDER BY shard_num, replica_num, host_name, port LIMIT 4097` + evidenceSettings

// Target is one configured native-protocol endpoint, including its shard and
// replica position. Host spelling is compared exactly with the DDL queue.
type Target struct {
	Host       string `json:"host"`
	NativePort uint16 `json:"native_port"`
	Shard      uint32 `json:"shard"`
	Replica    uint32 `json:"replica"`
}

// Topology is an immutable membership snapshot bound to one DB and the persistent
// UUID of the server answering the snapshot. It cannot be reconstructed from JSON.
type Topology struct {
	db      *sql.DB
	cluster string
	server  string
	targets []Target
}

// Cluster returns the configured cluster name.
func (t Topology) Cluster() string { return t.cluster }

// Targets returns an independent copy in shard, replica, host and port order.
func (t Topology) Targets() []Target { return slices.Clone(t.targets) }

// SnapshotCluster freezes at most 4096 distinct configured native endpoints.
// It reads metadata only, and leaves connection ownership with the caller.
func SnapshotCluster(ctx context.Context, db *sql.DB, cluster string) (Topology, error) {
	if ctx == nil || db == nil || !clusterName.MatchString(cluster) {
		return Topology{}, ErrInvalidInput
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return Topology{}, readError(ctx, err)
	}
	defer func() { _ = conn.Close() }()
	topology, err := readTopology(ctx, conn, cluster)
	if err != nil {
		return Topology{}, err
	}
	topology.db = db
	return topology, nil
}

func readTopology(ctx context.Context, conn *sql.Conn, cluster string) (Topology, error) {
	rows, err := conn.QueryContext(ctx, topologyQuery, cluster)
	if err != nil {
		return Topology{}, readError(ctx, err)
	}
	defer func() { _ = rows.Close() }()
	t := Topology{cluster: cluster}
	endpoints := make(map[endpoint]bool)
	positions := make(map[[2]uint32]bool)
	for rows.Next() {
		var target Target
		var identity string
		if err := rows.Scan(&identity, &target.Host, &target.NativePort, &target.Shard, &target.Replica); err != nil {
			return Topology{}, readError(ctx, err)
		}
		if len(t.targets) == maxTargets || !validTarget(target) || !serverID.MatchString(identity) ||
			identity == "00000000-0000-0000-0000-000000000000" || (t.server != "" && t.server != identity) {
			return Topology{}, ErrTopology
		}
		key, position := endpoint{target.Host, target.NativePort}, [2]uint32{target.Shard, target.Replica}
		if endpoints[key] || positions[position] {
			return Topology{}, ErrTopology
		}
		endpoints[key], positions[position] = true, true
		t.server = identity
		t.targets = append(t.targets, target)
	}
	if err := finishRows(ctx, rows); err != nil {
		return Topology{}, err
	}
	if len(t.targets) == 0 {
		return Topology{}, ErrTopology
	}
	slices.SortFunc(t.targets, compareTargets)
	return t, nil
}

type endpoint struct {
	host string
	port uint16
}

func validTarget(t Target) bool {
	return hostName.MatchString(t.Host) && t.NativePort != 0 && t.Shard != 0 && t.Replica != 0
}

func compareTargets(a, b Target) int {
	if a.Shard != b.Shard {
		return cmp.Compare(a.Shard, b.Shard)
	}
	if a.Replica != b.Replica {
		return cmp.Compare(a.Replica, b.Replica)
	}
	if a.Host != b.Host {
		return cmp.Compare(a.Host, b.Host)
	}
	return cmp.Compare(a.NativePort, b.NativePort)
}

func finishRows(ctx context.Context, rows *sql.Rows) error {
	if err := rows.Err(); err != nil {
		return readError(ctx, err)
	}
	if err := rows.Close(); err != nil {
		return readError(ctx, err)
	}
	return nil
}

func readError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return errors.Join(ErrRead, ctx.Err())
	}
	for _, cause := range []error{context.Canceled, context.DeadlineExceeded} {
		if errors.Is(err, cause) {
			return errors.Join(ErrRead, cause)
		}
	}
	return ErrRead
}
