// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cratedb

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/fieldhash"
	"github.com/go-gen-ecosystem/go-migrate/internal/pgwirename"
	"github.com/go-gen-ecosystem/go-migrate/internal/script"
	"github.com/go-gen-ecosystem/go-migrate/internal/tableddl"
	"github.com/jackc/pgx/v5"
)

// ObservationState distinguishes verified absence from an unverified outcome.
type ObservationState uint8

const (
	// Unknown is the zero value and accompanies every failed observation.
	Unknown ObservationState = iota
	// Absent means the named relation was absent with full negative visibility.
	Absent
	// Present means the supported definition and storage incarnation were observed.
	Present
)

// ClusterID is sys.cluster.id, never a cluster name or namespace.
type ClusterID string

// StoragePartitionID is sys.shards.partition_uuid, never pg_class.oid.
type StoragePartitionID string

// NodeID identifies the sole observed sys.nodes member.
type NodeID string

// TableEvidence is one bounded observation of a supported ordinary table.
// Definition describes columns and the single primary key. Its fingerprint
// excludes the primary-key constraint name; Fingerprint additionally binds the
// target, storage incarnation, constraint identities and full SHOW CREATE SQL.
// It excludes data contents and row/shard statistics.
type TableEvidence struct {
	State                 ObservationState
	ClusterID             ClusterID
	NodeID                NodeID
	Schema, Table         string
	StorageID             StoragePartitionID
	Definition            Statement
	PrimaryKeyConstraint  string
	DefinitionFingerprint string
	Fingerprint           string
}

// ErrEvidence means metadata could not prove the supported observation.
var ErrEvidence = errors.New("CrateDB table evidence is unverified")

// ErrVisibility means privileges could not prove a negative observation.
var ErrVisibility = errors.New("CrateDB metadata visibility is insufficient")

// ErrDatabase classifies a database failure without exposing driver diagnostics.
var ErrDatabase = errors.New("CrateDB database request failed")

const observerSQL = `SELECT id,master_node,version(),current_database(),current_user FROM sys.cluster LIMIT 2`
const observerNodesSQL = `SELECT id FROM sys.nodes LIMIT 2`
const observerRoleSQL = `SELECT superuser FROM sys.users WHERE name=current_user LIMIT 2`
const evidenceTableSQL = `SELECT table_schema,table_name,table_type,closed,column_policy,number_of_shards,clustered_by,coalesce(array_length(partitioned_by,1),0),number_of_replicas,settings['translog']['durability'] FROM information_schema.tables WHERE table_schema=$1 AND table_name=$2 LIMIT 2`
const evidenceColumnsSQL = `SELECT CASE WHEN octet_length(column_name)<=63 THEN column_name END,
CASE WHEN octet_length(data_type)<=64 THEN data_type END,is_nullable,ordinal_position,
column_default IS NULL,generation_expression IS NULL,is_generated,is_identity,character_maximum_length
FROM information_schema.columns WHERE table_schema=$1 AND table_name=$2 ORDER BY ordinal_position LIMIT 257`
const evidenceConstraintsSQL = `SELECT CASE WHEN octet_length(constraint_name)<=256 THEN constraint_name END,constraint_type FROM information_schema.table_constraints WHERE table_schema=$1 AND table_name=$2 ORDER BY constraint_name LIMIT 258`
const evidenceKeysSQL = `SELECT CASE WHEN octet_length(constraint_name)<=256 THEN constraint_name END,
CASE WHEN octet_length(column_name)<=63 THEN column_name END,ordinal_position
FROM information_schema.key_column_usage WHERE table_schema=$1 AND table_name=$2 ORDER BY ordinal_position LIMIT 2`
const evidenceShardsSQL = `SELECT id,partition_ident,partition_uuid,state,node['id'],orphan_partition FROM sys.shards WHERE schema_name=$1 AND table_name=$2 AND primary ORDER BY id LIMIT 33`

type observer struct {
	cluster, node, user string
	super               bool
}
type tableMetadata struct {
	schema, name, kind, policy, routing, replicas string
	closed                                        bool
	shards, partitions                            int
	durability                                    sql.NullString
}
type constraintMetadata struct{ name, kind string }
type keyMetadata struct {
	constraint, column string
	position           int
}
type shardMetadata struct {
	id                           int
	partition, uuid, state, node string
	orphan                       bool
}

// InspectTable reads on one borrowed connection and never submits application
// SQL or changes session settings. Its initial scope is one visible CrateDB node
// with a master, an open nonpartitioned STRICT table, at most 32 started primary
// shards and the compiler's scalar-column profile. A missing schema is treated
// as absence of the named table, not evidence that the schema already exists.
//
// Positive catalog rows must agree with SHOW CREATE, key and storage evidence.
// Negative observations additionally require an explicitly observed superuser:
// information_schema filters out tables hidden from ordinary roles. Two complete
// observations and surrounding observer checks must agree. They provide no DDL
// lock, atomic catalog snapshot, fencing or guarantee about other/missing nodes.
// Callers must use a trusted pool and exclude independent schema writers before
// using this point-in-time evidence to authorize a later operation.
func InspectTable(ctx context.Context, db *sql.DB, schema, name string) (TableEvidence, error) {
	if ctx == nil || db == nil || !validSchema(schema) || !relationIdentifier(name) {
		return TableEvidence{}, migrate.ErrInvalidArgument
	}
	if err := ctx.Err(); err != nil {
		return TableEvidence{}, errors.Join(ErrEvidence, err)
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return TableEvidence{}, errors.Join(ErrEvidence, databaseError(ctx, err))
	}
	defer func() { _ = conn.Close() }()
	return inspectTableSession(ctx, conn, schema, name)
}

func inspectTableSession(ctx context.Context, conn *sql.Conn, schema, name string) (TableEvidence, error) {
	before, err := readObserver(ctx, conn)
	if err != nil {
		return TableEvidence{}, err
	}
	first, err := readTableEvidence(ctx, conn, before, schema, name)
	if err != nil {
		return TableEvidence{}, err
	}
	middle, err := readObserver(ctx, conn)
	if err != nil {
		return TableEvidence{}, err
	}
	if before != middle {
		return TableEvidence{}, ErrEvidence
	}
	second, err := readTableEvidence(ctx, conn, middle, schema, name)
	if err != nil {
		return TableEvidence{}, err
	}
	after, err := readObserver(ctx, conn)
	if err != nil {
		return TableEvidence{}, err
	}
	if before != after || first.State != second.State || first.Fingerprint != second.Fingerprint {
		return TableEvidence{}, ErrEvidence
	}
	if err := ctx.Err(); err != nil {
		return TableEvidence{}, errors.Join(ErrEvidence, err)
	}
	return second, nil
}

func databaseError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	for _, cause := range []error{context.Canceled, context.DeadlineExceeded} {
		if errors.Is(err, cause) {
			return errors.Join(ErrDatabase, cause)
		}
	}
	var state interface{ SQLState() string }
	if errors.As(err, &state) && state.SQLState() == "42501" {
		return errors.Join(ErrDatabase, ErrVisibility, ctx.Err())
	}
	return errors.Join(ErrDatabase, ctx.Err())
}

func readRows[T any](ctx context.Context, conn *sql.Conn, query string, args []any, limit int, scan func(*sql.Rows) (T, error)) (out []T, result error) {
	rows, err := conn.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, errors.Join(ErrEvidence, databaseError(ctx, err))
	}
	defer func() {
		if err := rows.Close(); err != nil {
			result = errors.Join(result, ErrEvidence, databaseError(ctx, err))
		}
	}()
	for rows.Next() {
		if len(out) >= limit {
			return nil, ErrEvidence
		}
		value, err := scan(rows)
		if err != nil {
			return nil, errors.Join(ErrEvidence, databaseError(ctx, err))
		}
		out = append(out, value)
	}
	if err := rows.Err(); err != nil {
		return nil, errors.Join(ErrEvidence, databaseError(ctx, err))
	}
	return out, nil
}

func readObserver(ctx context.Context, conn *sql.Conn) (observer, error) {
	type target struct{ cluster, master, version, database, user string }
	targets, err := readRows(ctx, conn, observerSQL, nil, 1, func(rows *sql.Rows) (t target, err error) {
		err = rows.Scan(&t.cluster, &t.master, &t.version, &t.database, &t.user)
		return
	})
	if err != nil {
		return observer{}, err
	}
	if len(targets) != 1 {
		return observer{}, ErrEvidence
	}
	t := targets[0]
	if !opaqueID(t.cluster) || !opaqueID(t.master) || !strings.HasPrefix(t.version, "CrateDB ") || t.database != "crate" || !boundedText(t.user, 256) {
		return observer{}, ErrEvidence
	}
	nodes, err := readRows(ctx, conn, observerNodesSQL, nil, 1, func(rows *sql.Rows) (s string, err error) { err = rows.Scan(&s); return })
	if err != nil {
		return observer{}, err
	}
	if len(nodes) != 1 || nodes[0] != t.master {
		return observer{}, ErrEvidence
	}
	roles, err := readRows(ctx, conn, observerRoleSQL, nil, 1, func(rows *sql.Rows) (b bool, err error) { err = rows.Scan(&b); return })
	if err != nil {
		return observer{}, err
	}
	if len(roles) != 1 {
		return observer{}, errors.Join(ErrEvidence, ErrVisibility)
	}
	return observer{cluster: t.cluster, node: nodes[0], user: t.user, super: roles[0]}, nil
}

func readTableEvidence(ctx context.Context, conn *sql.Conn, o observer, schema, name string) (TableEvidence, error) {
	args := []any{schema, name}
	tables, err := readRows(ctx, conn, evidenceTableSQL, args, 1, func(rows *sql.Rows) (t tableMetadata, err error) {
		err = rows.Scan(&t.schema, &t.name, &t.kind, &t.closed, &t.policy, &t.shards, &t.routing, &t.partitions, &t.replicas, &t.durability)
		return
	})
	if err != nil {
		return TableEvidence{}, err
	}
	if len(tables) == 0 && !o.super {
		return TableEvidence{}, errors.Join(ErrEvidence, ErrVisibility)
	}
	columns, err := readColumns(ctx, conn, args)
	if err != nil {
		return TableEvidence{}, err
	}
	constraints, err := readRows(ctx, conn, evidenceConstraintsSQL, args, 257, func(rows *sql.Rows) (c constraintMetadata, err error) { err = rows.Scan(&c.name, &c.kind); return })
	if err != nil {
		return TableEvidence{}, err
	}
	keys, err := readRows(ctx, conn, evidenceKeysSQL, args, 1, func(rows *sql.Rows) (k keyMetadata, err error) {
		err = rows.Scan(&k.constraint, &k.column, &k.position)
		return
	})
	if err != nil {
		return TableEvidence{}, err
	}
	shards, err := readRows(ctx, conn, evidenceShardsSQL, args, 32, func(rows *sql.Rows) (s shardMetadata, err error) {
		err = rows.Scan(&s.id, &s.partition, &s.uuid, &s.state, &s.node, &s.orphan)
		return
	})
	if err != nil {
		return TableEvidence{}, err
	}
	e := TableEvidence{ClusterID: ClusterID(o.cluster), NodeID: NodeID(o.node), Schema: schema, Table: name}
	if len(tables) == 0 {
		if len(columns) != 0 || len(constraints) != 0 || len(keys) != 0 || len(shards) != 0 {
			return TableEvidence{}, ErrEvidence
		}
		e.State = Absent
		return e, nil
	}
	t := tables[0]
	if name == controlName && (t.shards != 1 || t.durability.String != "REQUEST") {
		return TableEvidence{}, ErrControlState
	}
	if t.schema != schema || t.name != name || t.kind != "BASE TABLE" || t.closed || t.policy != "strict" || t.partitions != 0 || t.shards < 1 || t.shards > 32 || !boundedText(t.replicas, 32) || len(keys) != 1 || keys[0].position != 1 {
		return TableEvidence{}, ErrEvidence
	}
	key := keys[0]
	e.Definition = Statement{Table: name, Columns: columns, PrimaryKey: key.column, isCreate: true}
	if !observedDefinitionValid(e.Definition) || t.routing != key.column || !boundedText(key.constraint, 256) {
		return TableEvidence{}, ErrEvidence
	}
	primary, checks, notNull := 0, 0, 0
	for _, c := range columns {
		if c.NotNull {
			notNull++
		}
	}
	for _, c := range constraints {
		if !boundedText(c.name, 256) {
			return TableEvidence{}, ErrEvidence
		}
		switch c.kind {
		case "PRIMARY KEY":
			if c.name != key.constraint {
				return TableEvidence{}, ErrEvidence
			}
			primary++
		case "CHECK":
			checks++
		default:
			return TableEvidence{}, ErrEvidence
		}
	}
	if primary != 1 || checks > notNull || len(shards) != t.shards {
		return TableEvidence{}, ErrEvidence
	}
	for i, s := range shards {
		if s.id != i || s.partition != "" || !opaqueID(s.uuid) || s.state != "STARTED" || s.node != o.node || s.orphan || i > 0 && s.uuid != shards[0].uuid {
			return TableEvidence{}, ErrEvidence
		}
	}
	showQuery := `SHOW CREATE TABLE "` + schema + `"."` + name + `"`
	showArgs, err := showCreateArgs(conn)
	if err != nil {
		return TableEvidence{}, errors.Join(ErrEvidence, databaseError(ctx, err))
	}
	show, err := readRows(ctx, conn, showQuery, showArgs, 1, func(rows *sql.Rows) (s string, err error) { err = rows.Scan(&s); return })
	if err != nil {
		return TableEvidence{}, err
	}
	if len(show) != 1 || !showMatches(show[0], schema, e.Definition, key.constraint, t.shards) {
		return TableEvidence{}, ErrEvidence
	}
	e.State, e.StorageID, e.PrimaryKeyConstraint = Present, StoragePartitionID(shards[0].uuid), key.constraint
	sum := sha256.Sum256([]byte(e.Definition.canonicalSQL()))
	e.DefinitionFingerprint = hex.EncodeToString(sum[:])
	fields := []string{"go-migrate/cratedb/evidence/v1/single-node", o.cluster, o.node, schema, name, string(e.StorageID), key.constraint, e.DefinitionFingerprint, show[0], t.replicas}
	for _, c := range constraints {
		fields = append(fields, c.name, c.kind)
	}
	e.Fingerprint = fieldhash.Sum(fields...)
	return e, nil
}

func showCreateArgs(conn *sql.Conn) ([]any, error) {
	var pgxConnection bool
	err := conn.Raw(func(raw any) error {
		_, pgxConnection = raw.(interface{ Conn() *pgx.Conn })
		return nil
	})
	if err != nil {
		return nil, err
	}
	if pgxConnection {
		// CrateDB can retain a prepared SHOW's old table definition after DDL,
		// including settings changes that preserve the storage UUID. The pgx
		// stdlib passes this per-query option through without changing the
		// caller's pool configuration or caching of other statements.
		return []any{pgx.QueryExecModeExec}, nil
	}
	return nil, nil
}

func readColumns(ctx context.Context, conn *sql.Conn, args []any) ([]Column, error) {
	ordinal := 0
	return readRows(ctx, conn, evidenceColumnsSQL, args, tableddl.MaxColumns, func(rows *sql.Rows) (c Column, err error) {
		var typ, nullable, generated string
		var position int
		var noDefault, noGeneration, identity bool
		var maxChars sql.NullInt64
		if err = rows.Scan(&c.Name, &typ, &nullable, &position, &noDefault, &noGeneration, &generated, &identity, &maxChars); err != nil {
			return c, err
		}
		c.Type = physicalType(typ)
		c.NotNull = nullable == "NO"
		ordinal++
		if !pgwirename.ValidIdentifier(c.Name) || statementProtected(c.Name) || c.Type == "" || nullable != "YES" && nullable != "NO" || position != ordinal || !noDefault || !noGeneration || generated != "NEVER" || identity || maxChars.Valid {
			return Column{}, ErrEvidence
		}
		return c, nil
	})
}

func physicalType(name string) string {
	switch name {
	case "double precision":
		return "DOUBLE"
	case "timestamp without time zone":
		return "TIMESTAMP"
	case "timestamp with time zone":
		return "TIMESTAMPTZ"
	default:
		upper := strings.ToUpper(name)
		if statementType(upper) && name == strings.ToLower(upper) {
			return upper
		}
		return ""
	}
}

func physicalTypeSQL(name string) string {
	switch name {
	case "DOUBLE":
		return "DOUBLE PRECISION"
	case "TIMESTAMP":
		return "TIMESTAMP WITHOUT TIME ZONE"
	case "TIMESTAMPTZ":
		return "TIMESTAMP WITH TIME ZONE"
	default:
		return name
	}
}

func showMatches(raw, schema string, s Statement, constraint string, shards int) bool {
	actual, ok := evidenceTokens(raw)
	if !ok || len(actual) < 3 || actual[0] != "CREATE" || actual[1] != "TABLE" {
		return false
	}
	if len(actual) > 5 && slices.Equal(actual[2:5], []string{"IF", "NOT", "EXISTS"}) {
		actual = slices.Delete(actual, 2, 5)
	}
	var tail []string
	for _, marker := range []string{constraint, ""} {
		want, _ := evidenceTokens(s.definition().RenderWithConstraint(`"`+schema+`".`, physicalTypeSQL, marker))
		if len(actual) >= len(want) && sameShowTokens(actual[:len(want)], want) {
			tail = actual[len(want):]
			break
		}
	}
	if tail == nil {
		return false
	}
	if len(tail) > 0 && tail[0] == "CLUSTERED" {
		tail = tail[1:]
		if len(tail) >= 4 && slices.Equal(tail[:4], []string{"BY", "(", `"` + s.PrimaryKey + `"`, ")"}) {
			tail = tail[4:]
		}
		if len(tail) < 3 || !slices.Equal(tail[:3], []string{"INTO", strconv.Itoa(shards), "SHARDS"}) {
			return false
		}
		tail = tail[3:]
	}
	if len(tail) > 0 && tail[0] == "WITH" {
		if len(tail) < 3 || tail[1] != "(" {
			return false
		}
		depth, end := 0, -1
		for i, token := range tail[1:] {
			if token == ";" {
				return false
			}
			if token == "(" {
				depth++
			}
			if token == ")" {
				depth--
				if depth == 0 {
					end = i + 2
					break
				}
			}
		}
		if end < 0 {
			return false
		}
		tail = tail[end:]
	}
	return len(tail) == 0 || slices.Equal(tail, []string{";"})
}

func sameShowTokens(actual, want []string) bool {
	for i, token := range want {
		if actual[i] == token {
			continue
		}
		if len(token) < 2 || token[0] != '"' || token[len(token)-1] != '"' || !pgwirename.ValidIdentifier(actual[i]) || strings.ToLower(actual[i]) != token[1:len(token)-1] {
			return false
		}
	}
	return true
}

func evidenceTokens(raw string) ([]string, bool) {
	if len(raw) > 128<<10 || !utf8.ValidString(raw) || strings.ContainsRune(raw, 0) {
		return nil, false
	}
	out := make([]string, 0)
	for raw = strings.TrimSpace(raw); raw != ""; raw = strings.TrimSpace(raw) {
		if len(out) >= 8192 {
			return nil, false
		}
		var token string
		token, raw = script.PostgresToken(raw)
		if token == "" {
			return nil, false
		}
		out = append(out, token)
	}
	return out, true
}

func boundedText(s string, max int) bool {
	return s != "" && len(s) <= max && utf8.ValidString(s) && !strings.ContainsAny(s, "\x00\r\n")
}
func opaqueID(s string) bool {
	if len(s) == 0 || len(s) > 128 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if c != '_' && c != '-' && (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') {
			return false
		}
	}
	return true
}
