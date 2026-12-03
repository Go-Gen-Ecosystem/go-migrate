// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package clickhouse

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/go-gen-ecosystem/go-migrate/internal/source"
)

// ErrJournalState means the protected journal is missing, incompatible or corrupt.
var ErrJournalState = errors.New("ClickHouse journal state is unavailable or incompatible")

// ErrJournalConflict means another append already occupies the requested revision.
var ErrJournalConflict = errors.New("ClickHouse journal revision conflict")

// ErrJournalWriteUnknown means the append could not be conclusively observed.
// Callers must not dispatch or release a claim after this error.
var ErrJournalWriteUnknown = errors.New("ClickHouse journal write outcome is unknown")

const (
	journalTable       = "gomigrate_history"
	journalMaxRecords  = 100000
	journalMaxPayload  = 2048
	journalMaxBytes    = 16 << 20
	journalRowOverhead = 64 // revision, string lengths and a conservative share of block metadata
	journalSettings    = ` SETTINGS max_result_rows = 100002, max_result_bytes = 16777216,
` + completeReadSettings + `,
skip_unavailable_shards = 0, fallback_to_stale_replicas_for_distributed_queries = 0,
max_parallel_replicas = 1`
)

var (
	journalToken   = regexp.MustCompile(`^[0-9a-f]{32}$`)
	journalHash    = regexp.MustCompile(`^[0-9a-f]{64}$`)
	journalVersion = regexp.MustCompile(`^[0-9]+(\.[0-9]+)*$`)
)

// Journal coordinates a single database/cluster through one canonical KeeperMap
// namespace. Its DB must use clickhouse-go/v2 and reach a configured cluster.
// KeeperMap paths are relative to the server's keeper_map_path_prefix; bootstrap
// and every authoritative read verify shared genesis visibility on all endpoints.
type Journal struct {
	db                      *sql.DB
	database, cluster, path string
	table                   string
}

type journalRecord struct {
	Kind         string `json:"kind"`
	Token        string `json:"token"`
	Version      string `json:"version"`
	Checksum     string `json:"checksum"`
	Direction    string `json:"direction"`
	SQLHash      string `json:"sql_hash"`
	TopologyHash string `json:"topology_hash"`
}

type journalState struct {
	Identity       string
	Revision       uint64
	Records        []journalRecord
	targetHash     string
	membershipHash string
	payloadBytes   int
}

type journalGenesis struct {
	Kind     string `json:"kind"`
	Identity string `json:"identity"`
	Database string `json:"database"`
	Cluster  string `json:"cluster"`
	Path     string `json:"path"`
}

// NewJournal validates configuration without opening a connection. The explicit
// path must be /gomigrate/<cluster>/<database>/history, so ingress hosts cannot
// select independent namespaces for the same configured migration target.
func NewJournal(db *sql.DB, database, cluster, path string) (*Journal, error) {
	if db == nil || !clusterName.MatchString(database) || !clusterName.MatchString(cluster) ||
		strings.EqualFold(database, "system") || strings.EqualFold(database, "information_schema") ||
		path != "/gomigrate/"+cluster+"/"+database+"/history" {
		return nil, ErrInvalidInput
	}
	return &Journal{db: db, database: database, cluster: cluster, path: path, table: "`" + database + "`.`" + journalTable + "`"}, nil
}

// Initialize is explicit operator bootstrap. It creates the canonical table on
// every configured endpoint and races a strict local genesis insert. It never
// replaces records, copies genesis into separate stores or clears dirty claims.
func (j *Journal) Initialize(ctx context.Context) error {
	if j == nil || ctx == nil {
		return ErrInvalidInput
	}
	ctx = dispatchValues{ctx}
	conn, err := j.db.Conn(ctx)
	if err != nil {
		return readError(ctx, err)
	}
	defer func() { _ = conn.Close() }()
	topology, err := j.snapshotOn(ctx, conn)
	if err != nil {
		return err
	}
	target, err := databaseTarget(ctx, conn, topology, j.database)
	if err != nil {
		return err
	}
	if err := j.validateSchemas(ctx, conn, topology, true); err != nil {
		return err
	}
	create := "CREATE TABLE IF NOT EXISTS " + j.table + " ON CLUSTER `" + j.cluster +
		"` (revision UInt64, payload String) ENGINE = KeeperMap('" + j.path + "') PRIMARY KEY revision"
	bootstrap := chdriver.Context(ctx, chdriver.WithSettings(chdriver.Settings{
		"distributed_ddl_task_timeout": 30, "distributed_ddl_output_mode": "throw",
		"max_execution_time": 30, "timeout_overflow_mode": "throw", "async_insert": 0,
	}))
	if _, err := conn.ExecContext(bootstrap, create); err != nil {
		return readError(ctx, err)
	}
	if err := j.validateSchemas(ctx, conn, topology, false); err != nil {
		return err
	}
	currentTarget, err := databaseTarget(ctx, conn, topology, j.database)
	if err != nil {
		return err
	}
	if currentTarget != target {
		return ErrJournalState
	}
	state, _, err := j.readLocal(ctx, conn, true)
	if err != nil {
		return err
	}
	if state.Identity != "" {
		return j.verifySharedGenesis(ctx, conn, topology, state.Identity)
	}
	var identity [16]byte
	if _, err := rand.Read(identity[:]); err != nil {
		return ErrJournalState
	}
	genesis := journalGenesis{"genesis", hex.EncodeToString(identity[:]), j.database, j.cluster, j.path}
	payload, _ := json.Marshal(genesis)
	_, writeErr := conn.ExecContext(ctx, j.insertQuery(), uint64(0), string(payload))
	// Another initializer may have won, or our response may have been lost. Only
	// an independently validated shared genesis establishes successful bootstrap.
	if writeErr != nil {
		_ = conn.Close()
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if _, err := j.read(cleanup); err != nil {
			return journalWriteError(ctx, ErrJournalWriteUnknown)
		}
		return ctx.Err()
	}
	return j.verifySharedGenesis(ctx, conn, topology, genesis.Identity)
}

func (j *Journal) read(ctx context.Context) (journalState, error) {
	if j == nil || ctx == nil {
		return journalState{}, ErrInvalidInput
	}
	ctx = dispatchValues{ctx}
	conn, err := j.db.Conn(ctx)
	if err != nil {
		return journalState{}, readError(ctx, err)
	}
	defer func() { _ = conn.Close() }()
	return j.readOn(ctx, conn)
}

func (j *Journal) readOn(ctx context.Context, conn *sql.Conn) (journalState, error) {
	topology, err := readTopology(ctx, conn, j.cluster)
	if err != nil {
		return journalState{}, err
	}
	target, err := databaseTarget(ctx, conn, topology, j.database)
	if err != nil {
		return journalState{}, err
	}
	if err := j.validateSchemas(ctx, conn, topology, false); err != nil {
		return journalState{}, err
	}
	state, _, err := j.readLocal(ctx, conn, false)
	if err != nil {
		return journalState{}, err
	}
	if err := j.verifySharedGenesis(ctx, conn, topology, state.Identity); err != nil {
		return journalState{}, err
	}
	actual, err := readTopology(ctx, conn, j.cluster)
	if err != nil {
		return journalState{}, err
	}
	if actual.server != topology.server || !slices.Equal(actual.targets, topology.targets) {
		return journalState{}, ErrJournalState
	}
	currentTarget, err := databaseTarget(ctx, conn, actual, j.database)
	if err != nil {
		return journalState{}, err
	}
	if target != currentTarget {
		return journalState{}, ErrJournalState
	}
	state.targetHash, state.membershipHash = target, topologyFingerprint(topology)
	return state, nil
}

func (j *Journal) append(ctx context.Context, expectedIdentity string, revision uint64, record journalRecord) error {
	if j == nil || ctx == nil || !journalToken.MatchString(expectedIdentity) || !validRecord(record) || revision == 0 || revision > journalMaxRecords {
		return ErrInvalidInput
	}
	ctx = dispatchValues{ctx}
	conn, err := j.db.Conn(ctx)
	if err != nil {
		return readError(ctx, err)
	}
	defer func() { _ = conn.Close() }()
	state, err := j.readOn(ctx, conn)
	if err != nil {
		return err
	}
	if state.Identity != expectedIdentity || state.targetHash != record.TopologyHash {
		return ErrJournalConflict
	}
	if record.Kind == "complete" && revision <= state.Revision && state.Records[revision-1] == record {
		return nil
	}
	if revision != state.Revision+1 {
		return ErrJournalConflict
	}
	if !validNext(state.Records, record) || (record.Kind == "claim" && tokenUsed(state.Records, record.Token)) {
		return ErrJournalState
	}
	payload, _ := json.Marshal(record)
	if !journalAppendFits(state.payloadBytes, revision, record, len(payload)) {
		return ErrJournalState
	}
	if _, err := conn.ExecContext(ctx, j.insertQuery(), revision, string(payload)); err == nil {
		return nil
	}
	_ = conn.Close()
	// Never retry an insert. A failed response is resolved only by observing the
	// exact immutable row, otherwise the caller must leave the claim alone.
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	observed, err := j.read(cleanup)
	if err == nil && observed.Identity == expectedIdentity && observed.targetHash == record.TopologyHash && observed.Revision >= revision {
		if observed.Records[revision-1] == record {
			return nil
		}
		return journalWriteError(ctx, ErrJournalConflict)
	}
	return journalWriteError(ctx, ErrJournalWriteUnknown)
}

func journalAppendFits(used int, revision uint64, record journalRecord, payloadBytes int) bool {
	needed := payloadBytes + journalRowOverhead
	if record.Kind == "claim" {
		complete := record
		complete.Kind = "complete"
		completion, _ := json.Marshal(complete)
		needed += len(completion) + journalRowOverhead
		if revision >= journalMaxRecords {
			return false
		}
	}
	return used+needed <= journalMaxBytes
}

func (j *Journal) insertQuery() string {
	return keeperInsertQuery(j.table)
}

func keeperInsertQuery(table string) string {
	return "INSERT INTO " + table + " (revision, payload) SETTINGS keeper_map_strict_mode = 1, async_insert = 0 VALUES (?, ?)"
}

func journalWriteError(ctx context.Context, outcome error) error {
	return errors.Join(outcome, ctx.Err())
}

func (j *Journal) readLocal(ctx context.Context, conn *sql.Conn, allowEmpty bool) (journalState, string, error) {
	query := "SELECT revision, payload FROM " + j.table + " ORDER BY revision LIMIT 100002" + journalSettings
	rows, err := conn.QueryContext(ctx, query)
	if err != nil {
		return journalState{}, "", readError(ctx, err)
	}
	defer func() { _ = rows.Close() }()
	state := journalState{}
	tokens := make(map[string]bool)
	var genesis string
	var count, size int
	for rows.Next() {
		var revision uint64
		var payload string
		if err := rows.Scan(&revision, &payload); err != nil {
			return journalState{}, "", readError(ctx, err)
		}
		size += len(payload) + journalRowOverhead
		if count > journalMaxRecords || len(payload) > journalMaxPayload || size > journalMaxBytes || revision != uint64(count) {
			return journalState{}, "", ErrJournalState
		}
		if count == 0 {
			var g journalGenesis
			if !canonicalJSON(payload, &g) || g.Kind != "genesis" || !journalToken.MatchString(g.Identity) ||
				g.Database != j.database || g.Cluster != j.cluster || g.Path != j.path {
				return journalState{}, "", ErrJournalState
			}
			state.Identity, genesis = g.Identity, payload
		} else {
			var record journalRecord
			if !canonicalJSON(payload, &record) || !validRecord(record) || !validNext(state.Records, record) ||
				(record.Kind == "claim" && tokens[record.Token]) {
				return journalState{}, "", ErrJournalState
			}
			tokens[record.Token] = true
			state.Records = append(state.Records, record)
			state.Revision = revision
		}
		count++
	}
	if err := finishRows(ctx, rows); err != nil {
		return journalState{}, "", err
	}
	if count == 0 && !allowEmpty {
		return journalState{}, "", ErrJournalState
	}
	state.payloadBytes = size
	return state, genesis, nil
}

func validRecord(record journalRecord) bool {
	return (record.Kind == "claim" || record.Kind == "complete") && journalToken.MatchString(record.Token) &&
		len(record.Version) <= 128 && journalVersion.MatchString(record.Version) && source.Canonical(record.Version) == record.Version &&
		(record.Direction == "up" || record.Direction == "down") && journalHash.MatchString(record.Checksum) &&
		journalHash.MatchString(record.SQLHash) && journalHash.MatchString(record.TopologyHash)
}

func validNext(records []journalRecord, next journalRecord) bool {
	if len(records)%2 == 1 {
		claim := records[len(records)-1]
		claim.Kind = "complete"
		return next == claim
	}
	return next.Kind == "claim"
}

func tokenUsed(records []journalRecord, token string) bool {
	for _, previous := range records {
		if previous.Token == token {
			return true
		}
	}
	return false
}

func canonicalJSON(payload string, value any) bool {
	if json.Unmarshal([]byte(payload), value) != nil {
		return false
	}
	canonical, err := json.Marshal(value)
	return err == nil && string(canonical) == payload
}

func (j *Journal) validateSchemas(ctx context.Context, conn *sql.Conn, topology Topology, allowMissing bool) error {
	local := "SELECT toUInt64(0), engine, engine_full, primary_key FROM system.tables WHERE database = ? AND name = ? LIMIT 2" + journalSettings
	if err := j.validateTableRows(ctx, conn, local, []any{j.database, journalTable}, 1, false, allowMissing); err != nil {
		return err
	}
	remote := "SELECT toUInt64(_shard_num), engine, engine_full, primary_key FROM clusterAllReplicas(?, system.tables) WHERE database = ? AND name = ? LIMIT 4097" + journalSettings
	return j.validateTableRows(ctx, conn, remote, []any{j.cluster, j.database, journalTable}, len(topology.targets), true, allowMissing)
}

func (j *Journal) validateTableRows(ctx context.Context, conn *sql.Conn, query string, args []any, count int, remote, allowMissing bool) error {
	rows, err := conn.QueryContext(ctx, query, args...)
	if err != nil {
		return readError(ctx, err)
	}
	defer func() { _ = rows.Close() }()
	present := make(map[uint64]bool, count)
	for rows.Next() {
		var shard uint64
		var engine, full, primary string
		if err := rows.Scan(&shard, &engine, &full, &primary); err != nil {
			return readError(ctx, err)
		}
		if !validSource(shard, count, remote) || present[shard] || engine != "KeeperMap" ||
			!j.validEngineFull(full) || (primary != "revision" && primary != "`revision`") {
			return ErrJournalState
		}
		present[shard] = true
	}
	if err := finishRows(ctx, rows); err != nil {
		return err
	}
	if !allowMissing && len(present) != count {
		return ErrJournalState
	}
	from, columnsArgs := "system.columns", []any{j.database, journalTable}
	if remote {
		from, columnsArgs = "clusterAllReplicas(?, system.columns)", []any{j.cluster, j.database, journalTable}
	}
	sourceColumn := "toUInt64(0)"
	if remote {
		sourceColumn = "toUInt64(_shard_num)"
	}
	columns := "SELECT " + sourceColumn + ", name, type, default_kind, default_expression, toUInt64(position) FROM " + from +
		" WHERE database = ? AND table = ? ORDER BY " + sourceColumn + ", position LIMIT 8193" + journalSettings
	return j.validateColumns(ctx, conn, columns, columnsArgs, present, allowMissing)
}

func (j *Journal) validEngineFull(full string) bool {
	engine := "KeeperMap('" + j.path + "')"
	// system.tables includes the PRIMARY KEY clause in KeeperMap's engine_full.
	// Preserve every byte of the literal path, accepting only the two exact
	// identifier renderings also allowed by the separate primary_key check.
	return full == engine+" PRIMARY KEY revision" || full == engine+" PRIMARY KEY `revision`"
}

func (j *Journal) validateColumns(ctx context.Context, conn *sql.Conn, query string, args []any, present map[uint64]bool, allowMissing bool) error {
	rows, err := conn.QueryContext(ctx, query, args...)
	if err != nil {
		return readError(ctx, err)
	}
	defer func() { _ = rows.Close() }()
	counts := make(map[uint64]int, len(present))
	for rows.Next() {
		var shard, position uint64
		var name, typ, kind, expression string
		if err := rows.Scan(&shard, &name, &typ, &kind, &expression, &position); err != nil {
			return readError(ctx, err)
		}
		// A concurrent initializer may have created an endpoint's table since
		// the preliminary table listing. The mandatory post-create validation
		// checks its complete schema before any genesis insert.
		if allowMissing && !present[shard] {
			continue
		}
		counts[shard]++
		if !present[shard] || counts[shard] > 2 || position != uint64(counts[shard]) || kind != "" || expression != "" ||
			(position == 1 && (name != "revision" || typ != "UInt64")) || (position == 2 && (name != "payload" || typ != "String")) {
			return ErrJournalState
		}
	}
	if err := finishRows(ctx, rows); err != nil {
		return err
	}
	for shard := range present {
		if counts[shard] != 2 {
			return ErrJournalState
		}
	}
	return nil
}

func validSource(shard uint64, count int, remote bool) bool {
	return (!remote && shard == 0) || (remote && shard > 0 && shard <= uint64(count))
}

func (j *Journal) verifySharedGenesis(ctx context.Context, conn *sql.Conn, topology Topology, identity string) error {
	query := "SELECT toUInt64(_shard_num), revision, payload FROM clusterAllReplicas(?, " + j.table + ") WHERE revision = 0 ORDER BY _shard_num LIMIT 4097" + journalSettings
	rows, err := conn.QueryContext(ctx, query, j.cluster)
	if err != nil {
		return readError(ctx, err)
	}
	defer func() { _ = rows.Close() }()
	seen := make(map[uint64]bool, len(topology.targets))
	expected, _ := json.Marshal(journalGenesis{"genesis", identity, j.database, j.cluster, j.path})
	for rows.Next() {
		var shard, revision uint64
		var payload string
		if err := rows.Scan(&shard, &revision, &payload); err != nil {
			return readError(ctx, err)
		}
		if !validSource(shard, len(topology.targets), true) || seen[shard] || revision != 0 || payload != string(expected) {
			return ErrJournalState
		}
		seen[shard] = true
	}
	if err := finishRows(ctx, rows); err != nil {
		return err
	}
	if len(seen) != len(topology.targets) {
		return ErrJournalState
	}
	return nil
}
