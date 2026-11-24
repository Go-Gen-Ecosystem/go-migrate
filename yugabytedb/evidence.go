// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package yugabytedb

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	migrate "github.com/go-gen-ecosystem/go-migrate"
)

// ErrEvidence means native YSQL metadata could not prove the supported target
// or the exact ordinary table shape. It does not establish object absence.
var ErrEvidence = errors.New("YugabyteDB physical evidence is unverified")

type targetEvidence struct {
	Identity, Universe, Database, Schema string
	DatabaseOID, SchemaOID               uint32
}

type evidenceQuerier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

var universePattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
var ownershipPattern = regexp.MustCompile(`^gm_own_[0-9a-f]{40}$`)

const targetSQL = `SELECT pg_catalog.json_build_object(
'version',pg_catalog.version(),'database',d.datname,'database_oid',d.oid::bigint,
'schema',n.nspname,'schema_oid',n.oid::bigint,'colocated',pg_catalog.yb_is_database_colocated(),
'ddl',current_setting('yb_ddl_transaction_block_enabled',true),
'advisory',current_setting('yb_enable_advisory_locks',true),
'atomicity',current_setting('yb_enable_ddl_atomicity_infra',true),
'search_path',current_setting('search_path'),
'replication_role',current_setting('session_replication_role'),
'read_only',current_setting('transaction_read_only'),
'followers',current_setting('yb_read_from_followers',true),
'servers',(SELECT pg_catalog.json_agg(pg_catalog.json_build_object(
'kind',s.node_type,'universe',s.universe_uuid,'uuid',s.uuid)) FROM pg_catalog.yb_servers() s))::text
FROM pg_catalog.pg_database d CROSS JOIN pg_catalog.pg_namespace n
WHERE d.datname=current_database() AND d.datallowconn AND NOT d.datistemplate AND n.nspname=$1`

type targetMetadata struct {
	Version, Database, Schema, DDL, Advisory, Atomicity string
	DatabaseOID                                         uint32 `json:"database_oid"`
	SchemaOID                                           uint32 `json:"schema_oid"`
	Colocated                                           bool
	SearchPath                                          string `json:"search_path"`
	ReplicationRole                                     string `json:"replication_role"`
	ReadOnly                                            string `json:"read_only"`
	Followers                                           string
	Servers                                             []struct{ Kind, Universe, UUID string }
}

func inspectTarget(ctx context.Context, conn *sql.Conn, schema string) (targetEvidence, error) {
	if conn == nil {
		return targetEvidence{}, errors.Join(ErrEvidence, migrate.ErrApprovalTarget)
	}
	return readTarget(ctx, conn, schema)
}

func readTarget(ctx context.Context, q evidenceQuerier, schema string) (targetEvidence, error) {
	if !statementIdentifier(schema) || reservedObject(schema) || strings.EqualFold(schema, "information_schema") {
		return targetEvidence{}, errors.Join(ErrEvidence, migrate.ErrApprovalTarget)
	}
	var raw string
	if err := q.QueryRowContext(ctx, targetSQL, schema).Scan(&raw); err != nil {
		return targetEvidence{}, errors.Join(ErrEvidence, migrate.ErrApprovalTarget, ysqlDBError(ctx, err))
	}
	var metadata targetMetadata
	if json.Unmarshal([]byte(raw), &metadata) != nil {
		return targetEvidence{}, errors.Join(ErrEvidence, migrate.ErrApprovalTarget)
	}
	return targetFromMetadata(metadata, schema)
}

func targetFromMetadata(m targetMetadata, schema string) (targetEvidence, error) {
	fail := func() (targetEvidence, error) {
		return targetEvidence{}, errors.Join(ErrEvidence, migrate.ErrApprovalTarget)
	}
	if !strings.HasPrefix(m.Version, "PostgreSQL ") || !strings.Contains(m.Version, "-YB-") ||
		m.Database == "" || m.DatabaseOID == 0 || m.Schema != schema || m.SchemaOID == 0 || m.Colocated ||
		m.DDL != "off" || m.Advisory != "on" || m.Atomicity != "on" || m.SearchPath != "pg_catalog" ||
		m.ReplicationRole != "origin" || m.ReadOnly != "off" || m.Followers != "off" || len(m.Servers) == 0 {
		return fail()
	}
	universe := ""
	seen := make(map[string]bool, len(m.Servers))
	for _, server := range m.Servers {
		if server.Kind != "primary" {
			continue
		}
		if !universePattern.MatchString(server.Universe) || server.Universe == "00000000-0000-0000-0000-000000000000" || server.UUID == "" || seen[server.UUID] || (universe != "" && universe != server.Universe) {
			return fail()
		}
		universe = server.Universe
		seen[server.UUID] = true
	}
	if universe == "" {
		return fail()
	}
	target := targetEvidence{Universe: universe, Database: m.Database, Schema: m.Schema, DatabaseOID: m.DatabaseOID, SchemaOID: m.SchemaOID}
	target.Identity = evidenceHash("target", target)
	return target, nil
}

type tableEvidence struct {
	Exists           bool
	OID, RelFileNode uint32
	Fingerprint      string
	Marker           string
	name, primary    string
	columns          []Column
}

// The complete physical descriptor is read in one catalog statement. OIDs are
// cast explicitly because YSQL's JSON representation of oid is a string.
const tableSQL = `SELECT pg_catalog.json_build_object(
'oid',c.oid::bigint,'file',c.relfilenode::bigint,'name',c.relname,'namespace',c.relnamespace::bigint,
'kind',c.relkind,'persistence',c.relpersistence,'am',c.relam::bigint,'typed',c.reloftype::bigint,
'shared',c.relisshared,'partition',c.relispartition,'rls',c.relrowsecurity,'force_rls',c.relforcerowsecurity,
'replica',c.relreplident,'options',c.reloptions,'checks',c.relchecks,'natts',c.relnatts,
'rules',c.relhasrules,'triggers',c.relhastriggers,'subclasses',c.relhassubclass,
'rewrite',c.relrewrite::bigint,'tablespace',c.reltablespace::bigint,
'inherits',(SELECT count(*) FROM pg_catalog.pg_inherits h WHERE h.inhrelid=c.oid OR h.inhparent=c.oid),
'policies',(SELECT count(*) FROM pg_catalog.pg_policy p WHERE p.polrelid=c.oid),
'columns',(SELECT pg_catalog.json_agg(pg_catalog.json_build_object(
'name',a.attname,'number',a.attnum,'type_oid',a.atttypid::bigint,'type',t.typname,'type_schema',tn.nspname,
'type_kind',t.typtype,'base',t.typbasetype::bigint,'typmod',a.atttypmod,'nullable',NOT a.attnotnull,
'dropped',a.attisdropped,'default',a.atthasdef,'identity',a.attidentity,'generated',a.attgenerated,
'dimensions',a.attndims,'inherited',a.attinhcount,'local',a.attislocal,
'collation',a.attcollation::bigint,'default_collation',t.typcollation::bigint) ORDER BY a.attnum)
FROM pg_catalog.pg_attribute a LEFT JOIN pg_catalog.pg_type t ON t.oid=a.atttypid
LEFT JOIN pg_catalog.pg_namespace tn ON tn.oid=t.typnamespace WHERE a.attrelid=c.oid AND a.attnum>0),
'indexes',(SELECT pg_catalog.json_agg(pg_catalog.json_build_object(
'oid',i.indexrelid::bigint,'name',ic.relname,'primary',i.indisprimary,'unique',i.indisunique,
'valid',i.indisvalid,'ready',i.indisready,'live',i.indislive,'immediate',i.indimmediate,
'exclusion',i.indisexclusion,'clustered',i.indisclustered,'replica',i.indisreplident,
'nulls_equal',i.indnullsnotdistinct,'nkeys',i.indnkeyatts,'natts',i.indnatts,
'keys',i.indkey::text,'options',i.indoption::text,'collations',i.indcollation::text,
'expression',i.indexprs IS NOT NULL,'predicate',i.indpred IS NOT NULL,'am',am.amname,
'reloptions',ic.reloptions,'op_default',op.opcdefault,'op_type',op.opcintype::bigint,'op_schema',opn.nspname))
FROM pg_catalog.pg_index i LEFT JOIN pg_catalog.pg_class ic ON ic.oid=i.indexrelid
LEFT JOIN pg_catalog.pg_am am ON am.oid=ic.relam
LEFT JOIN pg_catalog.pg_opclass op ON op.oid=i.indclass[0]
LEFT JOIN pg_catalog.pg_namespace opn ON opn.oid=op.opcnamespace WHERE i.indrelid=c.oid),
'constraints',(SELECT pg_catalog.json_agg(pg_catalog.json_build_object(
'oid',k.oid::bigint,'name',k.conname,'kind',k.contype,'index',k.conindid::bigint,
'validated',k.convalidated,'deferrable',k.condeferrable,'deferred',k.condeferred,
'local',k.conislocal,'inherited',k.coninhcount,'no_inherit',k.connoinherit,
'keys',k.conkey::text,'parent',k.conparentid::bigint))
FROM pg_catalog.pg_constraint k WHERE k.conrelid=c.oid))::text
FROM pg_catalog.pg_class c WHERE c.relnamespace=$1 AND c.relname=$2`

type tableMetadata struct {
	OID, File, Namespace, AM, Typed, Rewrite, Tablespace uint32
	Name, Kind, Persistence, Replica                     string
	Shared, Partition, RLS                               bool
	ForceRLS                                             bool `json:"force_rls"`
	Rules, Triggers, Subclasses                          bool
	Options                                              []string
	Checks, Natts, Inherits, Policies                    int
	Columns                                              []columnMetadata
	Indexes                                              []indexMetadata
	Constraints                                          []constraintMetadata
}

type columnMetadata struct {
	Name, Type, Identity, Generated string
	TypeSchema                      string `json:"type_schema"`
	TypeKind                        string `json:"type_kind"`
	Number, Typmod, Dimensions      int
	Inherited                       int
	TypeOID                         uint32 `json:"type_oid"`
	Base, Collation                 uint32
	DefaultCollation                uint32 `json:"default_collation"`
	Nullable, Dropped, Default      bool
	Local                           bool
}

type indexMetadata struct {
	OID                                                  uint32
	Name, Keys, Options, Collations, AM                  string
	Primary, Unique, Valid, Ready, Live, Immediate       bool
	Exclusion, Clustered, Replica, Expression, Predicate bool
	NullsEqual                                           bool `json:"nulls_equal"`
	Nkeys, Natts                                         int
	Reloptions                                           []string
	OpDefault                                            bool   `json:"op_default"`
	OpType                                               uint32 `json:"op_type"`
	OpSchema                                             string `json:"op_schema"`
}

type constraintMetadata struct {
	OID, Index, Parent              uint32
	Name, Kind, Keys                string
	Validated, Deferrable, Deferred bool
	Local                           bool
	NoInherit                       bool `json:"no_inherit"`
	Inherited                       int
}

func inspectTable(ctx context.Context, q evidenceQuerier, target targetEvidence, name string) (tableEvidence, error) {
	if q == nil || target.Identity == "" || target.SchemaOID == 0 || !statementIdentifier(name) {
		return tableEvidence{}, ErrEvidence
	}
	var raw string
	readErr := q.QueryRowContext(ctx, tableSQL, target.SchemaOID, name).Scan(&raw)
	if readErr != nil && !errors.Is(readErr, sql.ErrNoRows) {
		return tableEvidence{}, errors.Join(ErrEvidence, ysqlDBError(ctx, readErr))
	}
	current, err := readTarget(ctx, q, target.Schema)
	if err != nil {
		return tableEvidence{}, err
	}
	if current != target {
		return tableEvidence{}, errors.Join(ErrEvidence, migrate.ErrApprovalTarget)
	}
	if errors.Is(readErr, sql.ErrNoRows) {
		return tableEvidence{}, nil
	}
	var metadata tableMetadata
	if json.Unmarshal([]byte(raw), &metadata) != nil {
		return tableEvidence{}, ErrEvidence
	}
	return tableFromMetadata(target, name, metadata)
}

func tableFromMetadata(target targetEvidence, name string, m tableMetadata) (tableEvidence, error) {
	if m.Name != name || m.Namespace != target.SchemaOID || m.OID == 0 || m.File == 0 || m.Kind != "r" || m.Persistence != "p" || m.AM != 2 || m.Typed != 0 || m.Shared || m.Partition || m.RLS || m.ForceRLS || m.Replica != "c" ||
		len(m.Options) != 0 || m.Checks != 0 || m.Rules || m.Triggers || m.Subclasses || m.Rewrite != 0 || m.Tablespace != 0 || m.Inherits != 0 || m.Policies != 0 ||
		m.Natts != len(m.Columns) || len(m.Columns) == 0 || len(m.Columns) > 256 || len(m.Indexes) != 1 || len(m.Constraints) != 1 {
		return tableEvidence{}, ErrEvidence
	}
	out := tableEvidence{Exists: true, OID: m.OID, RelFileNode: m.File, name: name}
	for i, column := range m.Columns {
		canonical, _ := builtinType(strings.ToUpper(column.Type))
		if !statementIdentifier(column.Name) || column.Number != i+1 || column.TypeOID == 0 || canonical == "" || column.TypeSchema != "pg_catalog" || column.TypeKind != "b" || column.Base != 0 || column.Typmod != -1 || column.Dropped || column.Default || column.Identity != "" || column.Generated != "" || column.Dimensions != 0 || column.Inherited != 0 || !column.Local || column.Collation != column.DefaultCollation {
			return tableEvidence{}, ErrEvidence
		}
		out.columns = append(out.columns, Column{Name: column.Name, Type: canonical, NotNull: !column.Nullable})
	}
	index, constraint := m.Indexes[0], m.Constraints[0]
	key, err := strconv.Atoi(index.Keys)
	if err != nil || key < 1 || key > len(m.Columns) {
		return tableEvidence{}, ErrEvidence
	}
	column := m.Columns[key-1]
	if !index.Primary || !index.Unique || !index.Valid || !index.Ready || !index.Live || !index.Immediate || index.Exclusion || index.Clustered || index.Replica || index.NullsEqual || index.Nkeys != 1 || index.Natts != 1 || index.Options != "4" || index.Collations != strconv.FormatUint(uint64(column.Collation), 10) || index.Expression || index.Predicate || index.AM != "lsm" || len(index.Reloptions) != 0 || !index.OpDefault || index.OpType != column.TypeOID || index.OpSchema != "pg_catalog" || index.OID == 0 ||
		constraint.OID == 0 || constraint.Kind != "p" || !constraint.Validated || constraint.Deferrable || constraint.Deferred || !constraint.Local || constraint.Inherited != 0 || !constraint.NoInherit || constraint.Parent != 0 || constraint.Index != index.OID || constraint.Keys != fmt.Sprintf("{%d}", key) || constraint.Name != index.Name || !statementIdentifier(constraint.Name) || column.Nullable {
		return tableEvidence{}, ErrEvidence
	}
	out.primary, out.Marker = column.Name, constraint.Name
	out.Fingerprint = evidenceHash("table", struct {
		Target string
		Table  tableMetadata
	}{target.Identity, m})
	return out, nil
}

func (e tableEvidence) matches(s Statement, marker string) bool {
	if !e.Exists || !s.isCreate || e.name != s.Table || e.Marker != marker || e.primary != s.PrimaryKey || len(e.columns) != len(s.Columns) {
		return false
	}
	for i, column := range e.columns {
		if column != s.Columns[i] {
			return false
		}
	}
	return true
}

func evidenceHash(kind string, value any) string {
	encoded, _ := json.Marshal(value)
	digest := sha256.Sum256(append([]byte("gomigrate/yugabytedb/"+kind+"/v1\x00"), encoded...))
	return hex.EncodeToString(digest[:])
}

func (s Statement) ownedSQL(schema, marker string) (string, error) {
	if !s.isCreate || !ownershipPattern.MatchString(marker) || !validSchema(schema) || !s.valid() {
		return "", errStatementSyntax
	}
	return s.definition().RenderWithConstraint(`"`+schema+`".`, typeSQL, marker), nil
}
