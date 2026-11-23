// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cockroachdb

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"

	migrate "github.com/go-gen-ecosystem/go-migrate"
)

type storageFixtureObject struct {
	oid        int64
	definition string
}
type storageFixtureState struct {
	controlOID, revision int64
	epoch, payload       string
	objects              map[string]storageFixtureObject
}
type storageFixture struct {
	mu                                                                                              sync.Mutex
	state                                                                                           storageFixtureState
	version, autocommit, isolation                                                                  string
	commitErr                                                                                       error
	failCommitAt                                                                                    int
	commitApply, zeroCAS, badColumns, badIndex, badConstraint, badSuffix, rowSecurity, duplicateRow bool
	closed, commits                                                                                 int
	levels                                                                                          []driver.IsolationLevel
	execs                                                                                           []string
}

func storageFixtureDB(t *testing.T) (*sql.DB, *storageFixture) {
	t.Helper()
	f := &storageFixture{version: "CockroachDB CCL v25.4.21", autocommit: "off", isolation: "serializable", state: storageFixtureState{objects: make(map[string]storageFixtureObject)}}
	db := sql.OpenDB(storageFixtureConnector{f})
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	return db, f
}

type storageFixtureConnector struct{ fixture *storageFixture }

func (c storageFixtureConnector) Connect(ctx context.Context) (driver.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return &storageFixtureConn{fixture: c.fixture}, nil
}
func (c storageFixtureConnector) Driver() driver.Driver { return storageFixtureDriver{} }

type storageFixtureDriver struct{}

func (storageFixtureDriver) Open(string) (driver.Conn, error) {
	return nil, errors.New("use the fixture connector")
}

type storageFixtureConn struct {
	fixture *storageFixture
	tx      *storageFixtureState
}

func (c *storageFixtureConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("unexpected prepared statement")
}
func (c *storageFixtureConn) Close() error {
	c.fixture.mu.Lock()
	defer c.fixture.mu.Unlock()
	c.fixture.closed++
	return nil
}
func (c *storageFixtureConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}
func (c *storageFixtureConn) BeginTx(_ context.Context, opts driver.TxOptions) (driver.Tx, error) {
	c.fixture.mu.Lock()
	defer c.fixture.mu.Unlock()
	c.fixture.levels = append(c.fixture.levels, opts.Isolation)
	copy := c.fixture.state
	copy.objects = make(map[string]storageFixtureObject, len(c.fixture.state.objects))
	for name, obj := range c.fixture.state.objects {
		copy.objects[name] = obj
	}
	c.tx = &copy
	return storageFixtureTx{c}, nil
}

type storageFixtureTx struct{ conn *storageFixtureConn }

func (t storageFixtureTx) Commit() error {
	f := t.conn.fixture
	f.mu.Lock()
	defer f.mu.Unlock()
	f.commits++
	err := f.commitErr
	if f.failCommitAt != 0 && f.commits != f.failCommitAt {
		err = nil
	}
	if err == nil || f.commitApply {
		f.state = *t.conn.tx
	}
	t.conn.tx = nil
	return err
}
func (t storageFixtureTx) Rollback() error { t.conn.tx = nil; return nil }

type storageFixtureRows struct {
	columns []string
	data    [][]driver.Value
}

func (r *storageFixtureRows) Columns() []string { return r.columns }
func (r *storageFixtureRows) Close() error      { return nil }
func (r *storageFixtureRows) Next(dest []driver.Value) error {
	if len(r.data) == 0 {
		return io.EOF
	}
	copy(dest, r.data[0])
	r.data = r.data[1:]
	return nil
}
func fixtureRows(width int, data ...[]driver.Value) driver.Rows {
	return &storageFixtureRows{columns: make([]string, width), data: data}
}

func (c *storageFixtureConn) QueryContext(_ context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	f := c.fixture
	f.mu.Lock()
	defer f.mu.Unlock()
	st := &f.state
	if c.tx != nil {
		st = c.tx
	}
	switch {
	case q == "SELECT pg_catalog.version()":
		return fixtureRows(1, []driver.Value{f.version}), nil
	case q == "SHOW autocommit_before_ddl":
		return fixtureRows(1, []driver.Value{f.autocommit}), nil
	case q == "SHOW transaction_isolation":
		return fixtureRows(1, []driver.Value{f.isolation}), nil
	case q == storageIdentityQuery:
		return fixtureRows(4, []driver.Value{"22222222-2222-4222-8222-222222222222", "fixture", int64(10), int64(100)}), nil
	case q == storageRelationQuery:
		name := args[1].Value.(string)
		if name == controlTable {
			if st.controlOID == 0 {
				return fixtureRows(4), nil
			}
			return fixtureRows(4, []driver.Value{st.controlOID, "r", true, f.rowSecurity}), nil
		}
		obj, ok := st.objects[name]
		if !ok {
			return fixtureRows(4), nil
		}
		return fixtureRows(4, []driver.Value{obj.oid, "r", true, false}), nil
	case strings.Contains(q, "information_schema.columns"):
		typ := "boolean"
		if f.badColumns {
			typ = "text"
		}
		return fixtureRows(5, []driver.Value{"singleton", typ, "NO", nil, "NEVER"}, []driver.Value{"epoch", "uuid", "NO", nil, "NEVER"}, []driver.Value{"revision", "bigint", "NO", nil, "NEVER"}, []driver.Value{"payload", "jsonb", "NO", nil, "NEVER"}), nil
	case strings.Contains(q, "pg_catalog.pg_constraint"):
		check := "CHECK ((singleton))"
		if f.badConstraint {
			check = "CHECK (true)"
		}
		return fixtureRows(3, []driver.Value{"c", true, check}, []driver.Value{"p", true, "PRIMARY KEY (singleton ASC)"}), nil
	case strings.Contains(q, "pg_catalog.pg_index"):
		data := [][]driver.Value{{true, true, true, "1", true, true}}
		if f.badIndex {
			data = append(data, []driver.Value{false, true, true, "2", true, true})
		}
		return fixtureRows(6, data...), nil
	case strings.Contains(q, "pg_catalog.pg_trigger"):
		return fixtureRows(1, []driver.Value{int64(0)}), nil
	case strings.HasPrefix(q, "SELECT singleton, epoch::STRING"):
		data := [][]driver.Value{{true, st.epoch, st.revision, st.payload}}
		if f.duplicateRow {
			data = append(data, data[0])
		}
		return fixtureRows(4, data...), nil
	case strings.Contains(q, "SHOW CREATE TABLE"):
		name := storageFixtureTable(q)
		if name == controlTable {
			def := `CREATE TABLE public.gomigrate_control (singleton BOOL NOT NULL, epoch UUID NOT NULL, revision INT8 NOT NULL, payload JSONB NOT NULL, PRIMARY KEY (singleton ASC), CHECK (singleton))`
			if f.badSuffix {
				def += ` WITH (ttl_expiration_expression = 'now()')`
			}
			return fixtureRows(1, []driver.Value{def}), nil
		}
		return fixtureRows(1, []driver.Value{st.objects[name].definition}), nil
	default:
		return nil, errors.New("unexpected storage fixture query")
	}
}

func storageFixtureTable(q string) string {
	_, rest, ok := strings.Cut(q, `"public"."`)
	if !ok {
		return ""
	}
	name, _, _ := strings.Cut(rest, `"`)
	return name
}

func (c *storageFixtureConn) ExecContext(_ context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	f := c.fixture
	f.mu.Lock()
	defer f.mu.Unlock()
	f.execs = append(f.execs, q)
	if strings.HasPrefix(q, "SET LOCAL ") {
		return driver.RowsAffected(0), nil
	}
	if c.tx == nil {
		return nil, errors.New("storage write outside transaction")
	}
	st := c.tx
	switch {
	case strings.HasPrefix(q, `CREATE TABLE "public"."gomigrate_control"`):
		st.controlOID = 200
	case strings.HasPrefix(q, `INSERT INTO "public"."gomigrate_control"`):
		st.epoch = "11111111-1111-4111-8111-111111111111"
		st.revision = 0
		st.payload = args[0].Value.(string)
	case strings.HasPrefix(q, `UPDATE "public"."gomigrate_control"`):
		if f.zeroCAS || args[0].Value != st.epoch || args[1].Value != st.revision {
			return driver.RowsAffected(0), nil
		}
		st.revision++
		if len(args) > 2 {
			st.payload = args[2].Value.(string)
		}
	case strings.HasPrefix(q, `CREATE TABLE `):
		name := storageFixtureTable(q)
		st.objects[name] = storageFixtureObject{oid: 300 + st.revision, definition: q}
	case strings.HasPrefix(q, `DROP TABLE `):
		delete(st.objects, storageFixtureTable(q))
	default:
		return nil, errors.New("unexpected storage fixture write")
	}
	return driver.RowsAffected(1), nil
}

type storageTestPGError string

func (e storageTestPGError) Error() string    { return "private-dsn private-value" }
func (e storageTestPGError) SQLState() string { return string(e) }

func TestStorageTransactionsUseVerifiedLocalSettingsAndNoRetries(t *testing.T) {
	for _, tc := range []struct {
		name, version, autocommit, isolation string
		commit                               error
		want                                 error
		unknown                              bool
	}{
		{name: "clean"},
		{name: "wrong engine", version: "PostgreSQL 16.15", want: migrate.ErrUnsupportedDialect},
		{name: "autocommit enabled", autocommit: "on", want: ErrControlState},
		{name: "wrong isolation", isolation: "read committed", want: ErrControlState},
		{name: "definite retry", commit: storageTestPGError("40001"), want: ErrDatabase},
		{name: "ambiguous response", commit: storageTestPGError("40003"), want: ErrDatabase, unknown: true},
		{name: "partial schema commit", commit: storageTestPGError("XXA00"), want: ErrDatabase, unknown: true},
		{name: "lost commit reply", commit: errors.New("private-dsn transport"), want: ErrDatabase, unknown: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, f := storageFixtureDB(t)
			if tc.version != "" {
				f.version = tc.version
			}
			if tc.autocommit != "" {
				f.autocommit = tc.autocommit
			}
			if tc.isolation != "" {
				f.isolation = tc.isolation
			}
			f.commitErr = tc.commit
			calls := 0
			err := (storage{db: db, schema: "public"}).transaction(t.Context(), func(*sql.Tx) error { calls++; return nil })
			if !errors.Is(err, tc.want) || errors.Is(err, migrate.ErrCommitOutcomeUnknown) != tc.unknown {
				t.Fatalf("classification=%v want=%v unknown=%v", err, tc.want, tc.unknown)
			}
			if err != nil && strings.Contains(err.Error(), "private-") {
				t.Fatal("driver diagnostics escaped")
			}
			if calls > 1 || f.commits > 1 {
				t.Fatal("transaction retried")
			}
			wantCalls := 1
			if tc.version != "" || tc.autocommit != "" || tc.isolation != "" {
				wantCalls = 0
			}
			if calls != wantCalls {
				t.Fatalf("work calls=%d want=%d", calls, wantCalls)
			}
			if tc.version == "" && (len(f.levels) != 1 || f.levels[0] != driver.IsolationLevel(sql.LevelSerializable)) {
				t.Fatalf("isolation=%v", f.levels)
			}
			if tc.want == nil && f.closed != 0 {
				t.Fatal("clean transaction discarded reusable connection")
			}
			if tc.want != nil && f.closed != 1 {
				t.Fatal("failed transaction retained session")
			}
		})
	}
}

func TestStorageWorkFailureNeverSendsCommit(t *testing.T) {
	db, f := storageFixtureDB(t)
	err := (storage{db: db, schema: "public"}).transaction(t.Context(), func(*sql.Tx) error { return migrate.ErrPlanChanged })
	if !errors.Is(err, migrate.ErrPlanChanged) || errors.Is(err, migrate.ErrCommitOutcomeUnknown) || f.commits != 0 || f.closed != 1 {
		t.Fatalf("work error=%v commits=%d closed=%d", err, f.commits, f.closed)
	}
}

func TestStorageCancellationBeforeCommitPreservesContext(t *testing.T) {
	db, f := storageFixtureDB(t)
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	err := (storage{db: db, schema: "public"}).transaction(ctx, func(*sql.Tx) error { cancel(); return nil })
	if !errors.Is(err, context.Canceled) || errors.Is(err, migrate.ErrCommitOutcomeUnknown) || f.commits != 0 {
		t.Fatalf("cancellation sent or misclassified commit: %v commits=%d", err, f.commits)
	}
}

func TestStorageGenesisCASFenceAndIdentity(t *testing.T) {
	db, f := storageFixtureDB(t)
	s := storage{db: db, schema: "public"}
	ctx := t.Context()
	if err := s.initialize(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.initialize(ctx); err != nil {
		t.Fatal(err)
	}
	var original storedState
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		st, err := s.load(ctx, tx, true)
		if err != nil {
			return err
		}
		original = st
		if err := s.fence(ctx, tx, st); err != nil {
			return err
		}
		st.Revision++
		return s.save(ctx, tx, st, st.Payload)
	})
	if err != nil {
		t.Fatal(err)
	}
	if f.state.revision != 2 {
		t.Fatalf("fence/save revision=%d", f.state.revision)
	}
	if err := s.transaction(ctx, func(tx *sql.Tx) error { return s.save(ctx, tx, original, original.Payload) }); !errors.Is(err, migrate.ErrPlanChanged) {
		t.Fatalf("stale CAS=%v", err)
	}
	f.state.controlOID++
	if err := s.transaction(ctx, func(tx *sql.Tx) error { return s.fence(ctx, tx, original) }); !errors.Is(err, migrate.ErrPlanChanged) {
		t.Fatalf("replaced control target=%v", err)
	}
}

func TestStorageRejectsMalformedExistingControlBeforeWriting(t *testing.T) {
	for _, change := range []func(*storageFixture){
		func(f *storageFixture) { f.badColumns = true }, func(f *storageFixture) { f.badIndex = true }, func(f *storageFixture) { f.badConstraint = true }, func(f *storageFixture) { f.badSuffix = true }, func(f *storageFixture) { f.rowSecurity = true }, func(f *storageFixture) { f.duplicateRow = true }, func(f *storageFixture) { f.state.payload = `{}` },
	} {
		db, f := storageFixtureDB(t)
		s := storage{db: db, schema: "public"}
		if err := s.initialize(t.Context()); err != nil {
			t.Fatal(err)
		}
		before := len(f.execs)
		change(f)
		if err := s.initialize(t.Context()); !errors.Is(err, ErrControlState) {
			t.Fatalf("foreign control accepted: %v", err)
		}
		for _, q := range f.execs[before:] {
			if !strings.HasPrefix(q, "SET LOCAL ") {
				t.Fatalf("malformed control mutated: %s", q)
			}
		}
	}
}

func TestStorageJSONRejectsCorruptionBeforeTypedAllocation(t *testing.T) {
	for _, raw := range []string{`{}`, `null`, `{"Applied":null}`, `{"applied":null,"applied":[]}`, `{"applied":null,"APPLIED":[]}`, `{"applied":null,"unknown":"private-value"}`, `{"applied":null} {"applied":null}`, `{"applied":[` + strings.Repeat(`{},`, 10000) + `{}]}`, `{"applied":` + strings.Repeat(`[`, 20) + `null` + strings.Repeat(`]`, 20) + `}`} {
		if _, err := decodeStoragePayload(raw); !errors.Is(err, ErrControlState) || strings.Contains(err.Error(), "private-value") {
			t.Fatalf("invalid JSON accepted/leaked: %v", err)
		}
	}
	for _, raw := range []string{`{"applied":null}`, `{"applied":[]}`} {
		if _, err := decodeStoragePayload(raw); err != nil {
			t.Fatal(err)
		}
	}
}
