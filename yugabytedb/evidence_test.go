// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package yugabytedb

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
)

const evidenceMarker = "gm_own_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func supportedTargetMetadata() targetMetadata {
	m := targetMetadata{Version: "PostgreSQL 15.12-YB-2026.1.3.0-b0", Database: "application", DatabaseOID: 16384, Schema: "app", SchemaOID: 2200, DDL: "off", Advisory: "on", Atomicity: "on", SearchPath: "pg_catalog", ReplicationRole: "origin", ReadOnly: "off", Followers: "off"}
	m.Servers = append(m.Servers, struct{ Kind, Universe, UUID string }{"primary", "26754202-610b-4791-bd8d-385a1a75a7a7", "server1"})
	return m
}

func supportedTableMetadata() tableMetadata {
	return tableMetadata{
		OID: 16400, File: 16400, Namespace: 2200, Name: "events", Kind: "r", Persistence: "p", AM: 2, Replica: "c", Natts: 2,
		Columns: []columnMetadata{
			{Name: "id", Number: 1, Type: "int4", TypeOID: 23, TypeSchema: "pg_catalog", TypeKind: "b", Typmod: -1, Local: true},
			{Name: "title", Number: 2, Type: "text", TypeOID: 25, TypeSchema: "pg_catalog", TypeKind: "b", Typmod: -1, Local: true, Nullable: true, Collation: 100, DefaultCollation: 100},
		},
		Indexes:     []indexMetadata{{OID: 16403, Name: evidenceMarker, Primary: true, Unique: true, Valid: true, Ready: true, Live: true, Immediate: true, Nkeys: 1, Natts: 1, Keys: "1", Options: "4", Collations: "0", AM: "lsm", OpDefault: true, OpType: 23, OpSchema: "pg_catalog"}},
		Constraints: []constraintMetadata{{OID: 16404, Index: 16403, Name: evidenceMarker, Kind: "p", Validated: true, Local: true, NoInherit: true, Keys: "{1}"}},
	}
}

func evidenceStatement() Statement {
	return Statement{Table: "events", Columns: []Column{{Name: "id", Type: "INTEGER", NotNull: true}, {Name: "title", Type: "TEXT"}}, PrimaryKey: "id", isCreate: true}
}

type evidenceReply struct {
	value  string
	err    error
	absent bool
}
type evidenceConnector struct{ replies map[string]evidenceReply }

func (c evidenceConnector) Connect(context.Context) (driver.Conn, error) {
	return evidenceConnection{c}, nil
}
func (c evidenceConnector) Driver() driver.Driver { return evidenceDriver{} }

type evidenceDriver struct{}

func (evidenceDriver) Open(string) (driver.Conn, error) { return nil, errors.New("use connector") }

type evidenceConnection struct{ evidenceConnector }

func (evidenceConnection) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("unexpected prepare")
}
func (evidenceConnection) Close() error { return nil }
func (evidenceConnection) Begin() (driver.Tx, error) {
	return nil, errors.New("unexpected transaction")
}
func (c evidenceConnection) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	r, ok := c.replies[query]
	if !ok {
		return nil, errors.New("unexpected metadata query")
	}
	if r.err != nil {
		return nil, r.err
	}
	return &evidenceRows{reply: r}, nil
}

type evidenceRows struct{ reply evidenceReply }

func (*evidenceRows) Columns() []string { return []string{"metadata"} }
func (*evidenceRows) Close() error      { return nil }
func (r *evidenceRows) Next(out []driver.Value) error {
	if r.reply.absent {
		return io.EOF
	}
	out[0], r.reply.absent = r.reply.value, true
	return nil
}

func evidenceConnectionForTest(t *testing.T, target targetMetadata, table tableMetadata) (*sql.Conn, map[string]evidenceReply) {
	t.Helper()
	encode := func(v any) string {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	replies := map[string]evidenceReply{targetSQL: {value: encode(target)}, tableSQL: {value: encode(table)}}
	db := sql.OpenDB(evidenceConnector{replies})
	t.Cleanup(func() { _ = db.Close() })
	conn, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn, replies
}

func TestEvidenceProductionReadAndMarkedRendering(t *testing.T) {
	conn, _ := evidenceConnectionForTest(t, supportedTargetMetadata(), supportedTableMetadata())
	target, err := inspectTarget(t.Context(), conn, "app")
	if err != nil || target.Identity == "" || target.DatabaseOID != 16384 || target.SchemaOID != 2200 {
		t.Fatalf("target=%+v %v", target, err)
	}
	table, err := inspectTable(t.Context(), conn, target, "events")
	st := evidenceStatement()
	if err != nil || !table.matches(st, evidenceMarker) || table.OID != 16400 || table.RelFileNode != 16400 || table.Fingerprint == "" {
		t.Fatalf("table=%+v %v", table, err)
	}
	plain := st.canonicalSQL()
	marked, err := st.ownedSQL("app", evidenceMarker)
	if err != nil || !strings.Contains(marked, `CONSTRAINT "`+evidenceMarker+`" PRIMARY KEY ("id")`) || !strings.Contains(marked, `pg_catalog."int4"`) || st.canonicalSQL() != plain {
		t.Fatalf("marked SQL=%s %v", marked, err)
	}
	for _, marker := range []string{"", "events_pkey", evidenceMarker + "x", strings.Replace(evidenceMarker, "a", "A", 1), `gm_own_";DROP TABLE secret`} {
		if sql, err := st.ownedSQL("app", marker); err == nil || sql != "" {
			t.Fatal("unsafe ownership marker admitted")
		}
	}
	// Protected control names use the same physical collector, with the backend
	// supplying its private exact definition rather than the application parser.
	m := supportedTableMetadata()
	m.Name, m.Indexes[0].Name, m.Constraints[0].Name = "gomigrate_control", "gomigrate_control_pkey", "gomigrate_control_pkey"
	control, err := tableFromMetadata(target, m.Name, m)
	st.Table = m.Name
	if err != nil || st.valid() || !control.matches(st, "gomigrate_control_pkey") {
		t.Fatal("control metadata failed to reuse the strict physical collector")
	}
}

func TestTargetEvidenceFailsClosedAndBindsIncarnation(t *testing.T) {
	for _, mutate := range []func(*targetMetadata){
		func(m *targetMetadata) { m.Version = "PostgreSQL 15.12" },
		func(m *targetMetadata) { m.DatabaseOID = 0 },
		func(m *targetMetadata) { m.SchemaOID = 0 },
		func(m *targetMetadata) { m.Schema = "other" },
		func(m *targetMetadata) { m.Colocated = true },
		func(m *targetMetadata) { m.DDL = "on" },
		func(m *targetMetadata) { m.Advisory = "off" },
		func(m *targetMetadata) { m.Atomicity = "off" },
		func(m *targetMetadata) { m.SearchPath = "app, pg_catalog" },
		func(m *targetMetadata) { m.ReplicationRole = "replica" },
		func(m *targetMetadata) { m.ReadOnly = "on" },
		func(m *targetMetadata) { m.Followers = "on" },
		func(m *targetMetadata) { m.Servers = nil },
		func(m *targetMetadata) { m.Servers[0].Kind = "read_replica" },
		func(m *targetMetadata) { m.Servers[0].Universe = "" },
		func(m *targetMetadata) { m.Servers = append(m.Servers, m.Servers[0]) },
		func(m *targetMetadata) {
			s := m.Servers[0]
			s.UUID = "server2"
			s.Universe = "16754202-610b-4791-bd8d-385a1a75a7a7"
			m.Servers = append(m.Servers, s)
		},
	} {
		m := supportedTargetMetadata()
		mutate(&m)
		conn, _ := evidenceConnectionForTest(t, m, supportedTableMetadata())
		if _, err := inspectTarget(t.Context(), conn, "app"); !errors.Is(err, ErrEvidence) {
			t.Fatal("unsupported target or session was admitted")
		}
	}
	a, _ := targetFromMetadata(supportedTargetMetadata(), "app")
	for _, mutate := range []func(*targetMetadata){func(m *targetMetadata) { m.DatabaseOID++ }, func(m *targetMetadata) { m.SchemaOID++ }, func(m *targetMetadata) { m.Servers[0].Universe = "16754202-610b-4791-bd8d-385a1a75a7a7" }} {
		m := supportedTargetMetadata()
		mutate(&m)
		b, err := targetFromMetadata(m, "app")
		if err != nil || a.Identity == b.Identity {
			t.Fatal("physical target incarnation collapsed")
		}
	}
}

func TestTableEvidenceRejectsUnsupportedPhysicalSemantics(t *testing.T) {
	target, _ := targetFromMetadata(supportedTargetMetadata(), "app")
	for _, mutate := range []func(*tableMetadata){
		func(m *tableMetadata) { m.Kind = "v" }, func(m *tableMetadata) { m.File = 0 },
		func(m *tableMetadata) { m.Namespace++ }, func(m *tableMetadata) { m.Persistence = "u" },
		func(m *tableMetadata) { m.Options = []string{"colocation=true"} },
		func(m *tableMetadata) { m.Checks++ }, func(m *tableMetadata) { m.Triggers = true },
		func(m *tableMetadata) { m.Rules = true }, func(m *tableMetadata) { m.RLS = true },
		func(m *tableMetadata) { m.Inherits++ }, func(m *tableMetadata) { m.Tablespace++ },
		func(m *tableMetadata) { m.Columns[0].Dropped = true }, func(m *tableMetadata) { m.Columns[0].Default = true },
		func(m *tableMetadata) { m.Columns[0].Identity = "a" }, func(m *tableMetadata) { m.Columns[0].Generated = "s" },
		func(m *tableMetadata) { m.Columns[0].Typmod = 8 }, func(m *tableMetadata) { m.Columns[0].TypeKind = "d" },
		func(m *tableMetadata) { m.Columns[0].TypeSchema = "app" }, func(m *tableMetadata) { m.Columns[0].Nullable = true },
		func(m *tableMetadata) { m.Columns[1].Collation = 950 },
		func(m *tableMetadata) { m.Indexes = append(m.Indexes, m.Indexes[0]) },
		func(m *tableMetadata) { m.Indexes[0].Options = "0" }, func(m *tableMetadata) { m.Indexes[0].Predicate = true },
		func(m *tableMetadata) { m.Indexes[0].Valid = false }, func(m *tableMetadata) { m.Indexes[0].OpDefault = false },
		func(m *tableMetadata) { m.Indexes[0].OpType = 25 }, func(m *tableMetadata) { m.Indexes[0].Nkeys = 2 },
		func(m *tableMetadata) { m.Constraints = append(m.Constraints, m.Constraints[0]) },
		func(m *tableMetadata) { m.Constraints[0].Deferrable = true }, func(m *tableMetadata) { m.Constraints[0].Keys = "{2}" },
	} {
		m := supportedTableMetadata()
		mutate(&m)
		conn, _ := evidenceConnectionForTest(t, supportedTargetMetadata(), m)
		if _, err := inspectTable(t.Context(), conn, target, "events"); !errors.Is(err, ErrEvidence) {
			t.Fatal("unsupported physical table semantics were admitted")
		}
	}
	initial, _ := tableFromMetadata(target, "events", supportedTableMetadata())
	for _, mutate := range []func(*tableMetadata){
		func(m *tableMetadata) { m.OID++; m.File++ }, func(m *tableMetadata) { m.File++ },
		func(m *tableMetadata) { m.Indexes[0].Name = "other"; m.Constraints[0].Name = "other" },
		func(m *tableMetadata) { m.Columns[1].Nullable = false },
	} {
		m := supportedTableMetadata()
		mutate(&m)
		changed, err := tableFromMetadata(target, "events", m)
		if err != nil || changed.Fingerprint == initial.Fingerprint {
			t.Fatal("supported physical drift or replacement was not fingerprinted")
		}
	}
}

func TestTableAbsenceRequiresSuccessfulBoundCatalogRead(t *testing.T) {
	target, _ := targetFromMetadata(supportedTargetMetadata(), "app")
	conn, replies := evidenceConnectionForTest(t, supportedTargetMetadata(), supportedTableMetadata())
	replies[tableSQL] = evidenceReply{absent: true}
	if e, err := inspectTable(t.Context(), conn, target, "events"); err != nil || e.Exists || e.OID != 0 || e.Fingerprint != "" {
		t.Fatal("successful pg_class absence did not remain distinct")
	}
	for _, reply := range []evidenceReply{{value: "{}"}, {value: "not JSON"}, {err: errors.New("private network password=secret")}, {err: context.Canceled}} {
		replies[tableSQL] = reply
		_, err := inspectTable(t.Context(), conn, target, "events")
		if !errors.Is(err, ErrEvidence) || strings.Contains(err.Error(), "secret") {
			t.Fatal("unknown metadata became absence or exposed driver details")
		}
		if errors.Is(reply.err, context.Canceled) && !errors.Is(err, context.Canceled) {
			t.Fatal("metadata read lost cancellation identity")
		}
	}
	m := supportedTargetMetadata()
	m.DatabaseOID++
	raw, _ := json.Marshal(m)
	replies[targetSQL], replies[tableSQL] = evidenceReply{value: string(raw)}, evidenceReply{absent: true}
	if _, err := inspectTable(t.Context(), conn, target, "events"); !errors.Is(err, ErrEvidence) {
		t.Fatal("wrong physical target was mistaken for table absence")
	}
}
