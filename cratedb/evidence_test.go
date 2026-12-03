// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cratedb

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/jackc/pgx/v5"
)

const fixtureShow = `CREATE TABLE IF NOT EXISTS "App"."Events" (
   "id" TEXT NOT NULL,
   "value" INTEGER,
   CONSTRAINT reviewed_key PRIMARY KEY ("id")
)
CLUSTERED BY ("id") INTO 1 SHARDS
WITH (
   column_policy = 'strict',
   number_of_replicas = '0-1',
   refresh_interval = -1
)`

type evidenceFixture struct {
	schema, table string
	mu            sync.Mutex
	data          map[string][][]driver.Value
	fail          map[string]error
	rowError      map[string]error
	calls         map[string]int
	hook          func(string, int)
	closed        int
}

type visibilityFailure struct{}

func (visibilityFailure) Error() string    { return "private authentication diagnostic secret" }
func (visibilityFailure) SQLState() string { return "42501" }

func newEvidenceFixture() *evidenceFixture {
	return &evidenceFixture{
		schema: "App", table: "Events",
		data: map[string][][]driver.Value{
			observerSQL:                        {{"cluster_A", "node_A", "CrateDB 6.5.0", "crate", "crate"}},
			observerNodesSQL:                   {{"node_A"}},
			observerRoleSQL:                    {{true}},
			evidenceTableSQL:                   {{"App", "Events", "BASE TABLE", false, "strict", int64(1), "id", int64(0), "0-1", "REQUEST"}},
			evidenceColumnsSQL:                 {{"id", "text", "NO", int64(1), true, true, "NEVER", false, nil}, {"value", "integer", "YES", int64(2), true, true, "NEVER", false, nil}},
			evidenceConstraintsSQL:             {{"App_Events_id_not_null", "CHECK"}, {"reviewed_key", "PRIMARY KEY"}},
			evidenceKeysSQL:                    {{"reviewed_key", "id", int64(1)}},
			evidenceShardsSQL:                  {{int64(0), "", "storage_A", "STARTED", "node_A", false}},
			`SHOW CREATE TABLE "App"."Events"`: {{fixtureShow}},
		}, fail: map[string]error{}, rowError: map[string]error{}, calls: map[string]int{},
	}
}

func (f *evidenceFixture) absent() {
	for _, q := range []string{evidenceTableSQL, evidenceColumnsSQL, evidenceConstraintsSQL, evidenceKeysSQL, evidenceShardsSQL} {
		f.data[q] = nil
	}
}

type evidenceConnector struct{ f *evidenceFixture }

func (c evidenceConnector) Connect(context.Context) (driver.Conn, error) {
	return &evidenceConn{f: c.f}, nil
}
func (c evidenceConnector) Driver() driver.Driver { return evidenceDriver(c) }

type evidenceDriver struct{ f *evidenceFixture }

func (d evidenceDriver) Open(string) (driver.Conn, error) { return &evidenceConn{f: d.f}, nil }

type evidenceConn struct{ f *evidenceFixture }

func (c *evidenceConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("unexpected prepared statement or write")
}
func (c *evidenceConn) Close() error              { return nil }
func (c *evidenceConn) Begin() (driver.Tx, error) { return nil, errors.New("unexpected transaction") }
func (c *evidenceConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f := c.f
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls[q]++
	if f.hook != nil {
		f.hook(q, f.calls[q])
	}
	if err := f.fail[q]; err != nil {
		return nil, err
	}
	rows, ok := f.data[q]
	if !ok {
		return nil, errors.New("unexpected query with private diagnostic password=secret")
	}
	if q == evidenceTableSQL || q == evidenceColumnsSQL || q == evidenceConstraintsSQL || q == evidenceKeysSQL || q == evidenceShardsSQL {
		if len(args) != 2 || args[0].Value != f.schema || args[1].Value != f.table {
			return nil, errors.New("target was not passed as exact bound arguments")
		}
	} else if len(args) != 0 {
		return nil, errors.New("unexpected query arguments")
	}
	return &evidenceRows{f: f, values: rows, err: f.rowError[q], width: evidenceWidth(q)}, nil
}

func evidenceWidth(q string) int {
	switch q {
	case observerSQL:
		return 5
	case evidenceTableSQL:
		return 10
	case evidenceColumnsSQL:
		return 9
	case evidenceConstraintsSQL:
		return 2
	case evidenceKeysSQL:
		return 3
	case evidenceShardsSQL:
		return 6
	default:
		return 1
	}
}

type evidenceRows struct {
	f            *evidenceFixture
	values       [][]driver.Value
	index, width int
	err          error
}

func (r *evidenceRows) Columns() []string {
	out := make([]string, r.width)
	for i := range out {
		out[i] = "value"
	}
	return out
}
func (r *evidenceRows) Close() error { r.f.closed++; return nil }
func (r *evidenceRows) Next(dest []driver.Value) error {
	if r.index == len(r.values) {
		if r.err != nil {
			return r.err
		}
		return io.EOF
	}
	copy(dest, r.values[r.index])
	r.index++
	return nil
}

func evidencePool(t *testing.T, f *evidenceFixture) *sql.DB {
	t.Helper()
	db := sql.OpenDB(evidenceConnector{f: f})
	db.SetMaxOpenConns(1)
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	return db
}

type cachedShowConnector struct{ f *evidenceFixture }

func (c cachedShowConnector) Driver() driver.Driver { return evidenceDriver(c) }
func (c cachedShowConnector) Connect(context.Context) (driver.Conn, error) {
	return &cachedShowConn{evidenceConn: &evidenceConn{c.f}}, nil
}

type cachedShowConn struct{ *evidenceConn }

// Match pgx stdlib's documented physical-connection accessor and pass-through
// argument contract without creating a network connection in the default suite.
func (*cachedShowConn) Conn() *pgx.Conn                          { return nil }
func (*cachedShowConn) CheckNamedValue(*driver.NamedValue) error { return nil }
func (c *cachedShowConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	fresh := len(args) == 1 && args[0].Value == pgx.QueryExecModeExec
	if fresh {
		if !strings.HasPrefix(query, "SHOW CREATE TABLE ") {
			return nil, errors.New("query cache option escaped SHOW CREATE")
		}
		args = nil
	}
	rows, err := c.evidenceConn.QueryContext(ctx, query, args)
	if err == nil && strings.HasPrefix(query, "SHOW CREATE TABLE ") && !fresh {
		rows.(*evidenceRows).values = [][]driver.Value{{fixtureShow}}
	}
	return rows, err
}

func TestInspectTableRefreshesPGXShowAfterDDLOnReusedConnection(t *testing.T) {
	f := newEvidenceFixture()
	db := sql.OpenDB(cachedShowConnector{f})
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	before, err := InspectTable(t.Context(), db, "App", "Events")
	if err != nil {
		t.Fatal(err)
	}
	// ALTER settings preserves the UUID and all other catalog metadata. A
	// storage-keyed statement cache would silently certify the old fingerprint.
	f.data[`SHOW CREATE TABLE "App"."Events"`][0][0] = strings.ReplaceAll(fixtureShow, "refresh_interval = -1", "refresh_interval = 1000")
	altered, err := InspectTable(t.Context(), db, "App", "Events")
	if err != nil || altered.StorageID != before.StorageID || altered.DefinitionFingerprint != before.DefinitionFingerprint || altered.Fingerprint == before.Fingerprint {
		t.Fatalf("same-storage ALTER retained stale SHOW evidence: before=%+v after=%+v err=%v", before, altered, err)
	}
	f.data[evidenceShardsSQL][0][2] = "storage_B"
	f.data[evidenceConstraintsSQL][1][0] = "replacement_key"
	f.data[evidenceKeysSQL][0][0] = "replacement_key"
	f.data[`SHOW CREATE TABLE "App"."Events"`][0][0] = strings.ReplaceAll(fixtureShow, "reviewed_key", "replacement_key")
	recreated, err := InspectTable(t.Context(), db, "App", "Events")
	if err != nil || recreated.StorageID != "storage_B" || recreated.PrimaryKeyConstraint != "replacement_key" || recreated.Fingerprint == before.Fingerprint {
		t.Fatalf("recreation retained stale SHOW evidence: %+v err=%v", recreated, err)
	}
}

func TestInspectTablePublicDefinitionAndPhysicalEvidence(t *testing.T) {
	f := newEvidenceFixture()
	db := evidencePool(t, f)
	e, err := InspectTable(t.Context(), db, "App", "Events")
	if err != nil || e.State != Present || e.ClusterID != ClusterID("cluster_A") || e.NodeID != NodeID("node_A") || e.StorageID != StoragePartitionID("storage_A") || e.Schema != "App" || e.Table != "Events" || e.PrimaryKeyConstraint != "reviewed_key" || len(e.DefinitionFingerprint) != 64 || len(e.Fingerprint) != 64 {
		t.Fatalf("public evidence=%+v error=%v", e, err)
	}
	want := []Column{{Name: "id", Type: "TEXT", NotNull: true}, {Name: "value", Type: "INTEGER"}}
	if !reflect.DeepEqual(e.Definition.Columns, want) || e.Definition.PrimaryKey != "id" {
		t.Fatalf("definition=%+v", e.Definition)
	}
	if sql, err := e.Definition.SQL("App"); err != nil || sql != `CREATE TABLE "App"."Events" ("id" TEXT NOT NULL, "value" INTEGER, PRIMARY KEY ("id"))` {
		t.Fatalf("verified definition SQL=%s error=%v", sql, err)
	}
	if f.calls[observerSQL] != 3 || f.calls[evidenceTableSQL] != 2 || db.Stats().InUse != 0 || f.closed == 0 {
		t.Fatalf("connection/snapshot composition: calls=%v stats=%+v", f.calls, db.Stats())
	}
	e.Definition.Columns[0].Name = "caller_changed"
	again, err := InspectTable(t.Context(), db, "App", "Events")
	if err != nil || again.Definition.Columns[0].Name != "id" {
		t.Fatal("caller mutation changed later observations")
	}
	// Reads deliberately contain no row values, counts or mutable shard statistics.
	if again.Fingerprint != e.Fingerprint {
		t.Fatal("repeat of unchanged physical metadata changed fingerprint")
	}
}

func TestInspectTablePublicAbsenceAndVisibility(t *testing.T) {
	f := newEvidenceFixture()
	f.absent()
	db := evidencePool(t, f)
	e, err := InspectTable(t.Context(), db, "App", "Events")
	if err != nil || e.State != Absent || e.ClusterID == "" || e.NodeID == "" || e.Schema != "App" || e.Table != "Events" || e.StorageID != "" || e.DefinitionFingerprint != "" || e.Fingerprint != "" || e.PrimaryKeyConstraint != "" || len(e.Definition.Columns) != 0 {
		t.Fatalf("absence=%+v error=%v", e, err)
	}
	for _, visible := range []bool{false, true} {
		f := newEvidenceFixture()
		f.data[observerRoleSQL][0][0] = false
		if !visible {
			f.absent()
		}
		e, err := InspectTable(t.Context(), evidencePool(t, f), "App", "Events")
		if visible {
			if err != nil || e.State != Present {
				t.Fatalf("complete positive metadata rejected for ordinary reader: %+v %v", e, err)
			}
		} else if !errors.Is(err, ErrVisibility) || !errors.Is(err, ErrEvidence) || e.State != Unknown || e.StorageID != "" {
			t.Fatalf("hidden table certified absent: %+v %v", e, err)
		}
	}
	f = newEvidenceFixture()
	f.absent()
	f.data[evidenceShardsSQL] = [][]driver.Value{{int64(0), "", "stale_storage", "STARTED", "node_A", false}}
	assertUnknownEvidence(t, f)
}

func TestInspectTablePublicFingerprintsBindIncarnationAndDefinition(t *testing.T) {
	f := newEvidenceFixture()
	before, err := InspectTable(t.Context(), evidencePool(t, f), "App", "Events")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name           string
		mutate         func(*evidenceFixture)
		sameDefinition bool
	}{
		{"recreated", func(f *evidenceFixture) { f.data[evidenceShardsSQL][0][2] = "storage_B" }, true},
		{"cluster", func(f *evidenceFixture) { f.data[observerSQL][0][0] = "cluster_B" }, true},
		{"named key", func(f *evidenceFixture) {
			f.data[evidenceConstraintsSQL][1][0] = "another_key"
			f.data[evidenceKeysSQL][0][0] = "another_key"
			f.data[`SHOW CREATE TABLE "App"."Events"`][0][0] = strings.ReplaceAll(fixtureShow, "reviewed_key", "another_key")
		}, true},
		{"table settings", func(f *evidenceFixture) {
			f.data[`SHOW CREATE TABLE "App"."Events"`][0][0] = strings.ReplaceAll(fixtureShow, "refresh_interval = -1", "refresh_interval = 1000")
		}, true},
		{"column type", func(f *evidenceFixture) {
			f.data[evidenceColumnsSQL][1][1] = "bigint"
			f.data[`SHOW CREATE TABLE "App"."Events"`][0][0] = strings.ReplaceAll(fixtureShow, `"value" INTEGER`, `"value" BIGINT`)
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newEvidenceFixture()
			tc.mutate(f)
			after, err := InspectTable(t.Context(), evidencePool(t, f), "App", "Events")
			if err != nil || after.State != Present || after.Fingerprint == before.Fingerprint || (after.DefinitionFingerprint == before.DefinitionFingerprint) != tc.sameDefinition {
				t.Fatalf("fingerprint before=%+v after=%+v error=%v", before, after, err)
			}
		})
	}
}

func assertUnknownEvidence(t *testing.T, f *evidenceFixture) {
	t.Helper()
	e, err := InspectTable(t.Context(), evidencePool(t, f), "App", "Events")
	if !errors.Is(err, ErrEvidence) || e.State != Unknown || e.Fingerprint != "" || e.StorageID != "" || len(e.Definition.Columns) != 0 || strings.Contains(err.Error(), "secret") {
		t.Fatalf("unverified state became physical evidence: %+v error=%v", e, err)
	}
}

func TestInspectTablePublicRejectsIncompleteOrUnsupportedMetadata(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*evidenceFixture)
	}{
		{"no cluster", func(f *evidenceFixture) { f.data[observerSQL] = nil }},
		{"other engine", func(f *evidenceFixture) { f.data[observerSQL][0][2] = "PostgreSQL 17" }},
		{"other catalog", func(f *evidenceFixture) { f.data[observerSQL][0][3] = "postgres" }},
		{"no master", func(f *evidenceFixture) { f.data[observerSQL][0][1] = "" }},
		{"multi node", func(f *evidenceFixture) {
			f.data[observerNodesSQL] = append(f.data[observerNodesSQL], []driver.Value{"node_B"})
		}},
		{"wrong master", func(f *evidenceFixture) { f.data[observerNodesSQL][0][0] = "node_B" }},
		{"unknown role", func(f *evidenceFixture) { f.data[observerRoleSQL] = nil }},
		{"wrong name", func(f *evidenceFixture) { f.data[evidenceTableSQL][0][1] = "events" }},
		{"wrong schema", func(f *evidenceFixture) { f.data[evidenceTableSQL][0][0] = "app" }},
		{"duplicate table", func(f *evidenceFixture) {
			f.data[evidenceTableSQL] = append(f.data[evidenceTableSQL], f.data[evidenceTableSQL][0])
		}},
		{"view", func(f *evidenceFixture) { f.data[evidenceTableSQL][0][2] = "VIEW" }},
		{"closed", func(f *evidenceFixture) { f.data[evidenceTableSQL][0][3] = true }},
		{"dynamic", func(f *evidenceFixture) { f.data[evidenceTableSQL][0][4] = "dynamic" }},
		{"partitioned", func(f *evidenceFixture) { f.data[evidenceTableSQL][0][7] = int64(1) }},
		{"routing changed", func(f *evidenceFixture) { f.data[evidenceTableSQL][0][6] = "value" }},
		{"missing column", func(f *evidenceFixture) { f.data[evidenceColumnsSQL] = f.data[evidenceColumnsSQL][:1] }},
		{"default", func(f *evidenceFixture) { f.data[evidenceColumnsSQL][1][4] = false }},
		{"generated expression", func(f *evidenceFixture) { f.data[evidenceColumnsSQL][1][5] = false }},
		{"generated flag", func(f *evidenceFixture) { f.data[evidenceColumnsSQL][1][6] = "ALWAYS" }},
		{"identity", func(f *evidenceFixture) { f.data[evidenceColumnsSQL][1][7] = true }},
		{"length limit", func(f *evidenceFixture) { f.data[evidenceColumnsSQL][1][8] = int64(20) }},
		{"unsupported type", func(f *evidenceFixture) { f.data[evidenceColumnsSQL][1][1] = "object" }},
		{"ordinal gap", func(f *evidenceFixture) { f.data[evidenceColumnsSQL][1][3] = int64(3) }},
		{"duplicate column", func(f *evidenceFixture) { f.data[evidenceColumnsSQL][1][0] = "id" }},
		{"system column", func(f *evidenceFixture) { f.data[evidenceColumnsSQL][1][0] = "_id" }},
		{"unknown nullable", func(f *evidenceFixture) { f.data[evidenceColumnsSQL][1][2] = "UNKNOWN" }},
		{"no primary key", func(f *evidenceFixture) { f.data[evidenceKeysSQL] = nil }},
		{"compound primary key", func(f *evidenceFixture) {
			f.data[evidenceKeysSQL] = append(f.data[evidenceKeysSQL], []driver.Value{"reviewed_key", "value", int64(2)})
		}},
		{"key marker mismatch", func(f *evidenceFixture) { f.data[evidenceKeysSQL][0][0] = "another_key" }},
		{"key column mismatch", func(f *evidenceFixture) { f.data[evidenceKeysSQL][0][1] = "missing" }},
		{"nullable key", func(f *evidenceFixture) { f.data[evidenceColumnsSQL][0][2] = "YES" }},
		{"foreign key", func(f *evidenceFixture) { f.data[evidenceConstraintsSQL][0][1] = "FOREIGN KEY" }},
		{"extra check", func(f *evidenceFixture) {
			f.data[`SHOW CREATE TABLE "App"."Events"`][0][0] = strings.ReplaceAll(fixtureShow, `"value" INTEGER,`, `"value" INTEGER CHECK (value>0),`)
		}},
		{"index disabled", func(f *evidenceFixture) {
			f.data[`SHOW CREATE TABLE "App"."Events"`][0][0] = strings.ReplaceAll(fixtureShow, `"value" INTEGER,`, `"value" INTEGER INDEX OFF,`)
		}},
		{"no show create", func(f *evidenceFixture) { f.data[`SHOW CREATE TABLE "App"."Events"`] = nil }},
		{"unknown show create", func(f *evidenceFixture) {
			f.data[`SHOW CREATE TABLE "App"."Events"`][0][0] = "CREATE TABLE private_secret"
		}},
		{"no shards", func(f *evidenceFixture) { f.data[evidenceShardsSQL] = nil }},
		{"unstable shards", func(f *evidenceFixture) { f.data[evidenceShardsSQL][0][3] = "INITIALIZING" }},
		{"remote shard", func(f *evidenceFixture) { f.data[evidenceShardsSQL][0][4] = "node_B" }},
		{"orphan shard", func(f *evidenceFixture) { f.data[evidenceShardsSQL][0][5] = true }},
		{"partition shard", func(f *evidenceFixture) { f.data[evidenceShardsSQL][0][1] = "partition_1" }},
		{"missing shard", func(f *evidenceFixture) { f.data[evidenceTableSQL][0][5] = int64(2) }},
		{"wrong shard id", func(f *evidenceFixture) { f.data[evidenceShardsSQL][0][0] = int64(1) }},
		{"no storage identity", func(f *evidenceFixture) { f.data[evidenceShardsSQL][0][2] = "" }},
	} {
		t.Run(tc.name, func(t *testing.T) { f := newEvidenceFixture(); tc.mutate(f); assertUnknownEvidence(t, f) })
	}
}

func TestInspectTablePublicRejectsChangingSnapshots(t *testing.T) {
	for _, kind := range []string{"storage", "cluster", "role", "show"} {
		t.Run(kind, func(t *testing.T) {
			f := newEvidenceFixture()
			f.hook = func(q string, n int) {
				switch {
				case kind == "storage" && q == evidenceShardsSQL && n == 2:
					f.data[q][0][2] = "storage_B"
				case kind == "cluster" && q == observerSQL && n == 2:
					f.data[q][0][0] = "cluster_B"
				case kind == "role" && q == observerRoleSQL && n == 3:
					f.data[q][0][0] = false
				case kind == "show" && q == `SHOW CREATE TABLE "App"."Events"` && n == 2:
					f.data[q][0][0] = strings.ReplaceAll(fixtureShow, "refresh_interval = -1", "refresh_interval = 1000")
				}
			}
			assertUnknownEvidence(t, f)
		})
	}
}

func TestInspectTablePublicArgumentsCancellationAndRedaction(t *testing.T) {
	f := newEvidenceFixture()
	db := evidencePool(t, f)
	var noContext context.Context
	for _, tc := range []struct {
		ctx          context.Context
		db           *sql.DB
		schema, name string
	}{
		{noContext, db, "App", "Events"}, {t.Context(), nil, "App", "Events"}, {t.Context(), db, "sys", "Events"}, {t.Context(), db, "App", `bad"name`}, {t.Context(), db, "App", "gomigrate_control"},
	} {
		e, err := InspectTable(tc.ctx, tc.db, tc.schema, tc.name)
		if !errors.Is(err, migrate.ErrInvalidArgument) || e.State != Unknown {
			t.Fatalf("bad arguments: %+v %v", e, err)
		}
	}
	if len(f.calls) != 0 {
		t.Fatal("invalid arguments queried the database")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if e, err := InspectTable(ctx, db, "App", "Events"); !errors.Is(err, context.Canceled) || e.State != Unknown || len(f.calls) != 0 {
		t.Fatalf("pre-canceled observation=%+v %v", e, err)
	}
	for _, cause := range []error{errors.New("dsn=postgres://secret-user:secret@host/private"), visibilityFailure{}, context.Canceled, context.DeadlineExceeded} {
		f := newEvidenceFixture()
		f.fail[evidenceShardsSQL] = cause
		e, err := InspectTable(t.Context(), evidencePool(t, f), "App", "Events")
		if !errors.Is(err, ErrDatabase) || !errors.Is(err, ErrEvidence) || e.State != Unknown || strings.Contains(err.Error(), "secret") {
			t.Fatalf("database failure=%+v %v", e, err)
		}
		if (errors.Is(cause, context.Canceled) || errors.Is(cause, context.DeadlineExceeded)) && !errors.Is(err, cause) {
			t.Fatal("lost context error identity")
		}
		if _, permissionDenied := cause.(visibilityFailure); permissionDenied && !errors.Is(err, ErrVisibility) {
			t.Fatal("lost permission-denied classification")
		}
	}
	f = newEvidenceFixture()
	f.rowError[evidenceColumnsSQL] = errors.New("private credential secret")
	assertUnknownEvidence(t, f)
	// Checkout belongs to the caller's cancellation budget as well as SQL reads.
	reserved, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer stop()
	e, err := InspectTable(ctx, db, "App", "Events")
	if !errors.Is(err, context.DeadlineExceeded) || e.State != Unknown {
		t.Fatalf("checkout deadline=%+v %v", e, err)
	}
	if err := reserved.Close(); err != nil {
		t.Fatal(err)
	}
}
