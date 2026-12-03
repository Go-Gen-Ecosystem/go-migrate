// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package redshift

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"modernc.org/sqlite"
)

// wireFixture translates only Redshift catalog/LOCK/encoding syntax. Application
// DDL, controls, event payloads, CAS predicates and transaction commit/rollback
// run on a real isolated SQLite connection. This is composition evidence, not a
// substitute for the opt-in managed Redshift locking/catalog conformance test.
// Resources: one in-memory database, owned by this test, closed by Cleanup.
type wireFixture struct {
	base                            driver.Conn
	target                          Target
	version, caseSetting, collation string
	locks, ddl, commits             int
	failEvent, loseCommit           bool
	beforeLock                      func()
	superuser, securityAdmin        bool
	policyKind                      string
	policyReads                     int
}

func testTarget() Target {
	return Target{Namespace: "12345678-1234-4234-8234-123456789abc", Database: "fixture", Schema: "stage", RestoreGeneration: strings.Repeat("a", 64)}
}

func newWire(t *testing.T) (*wireFixture, *sql.DB) {
	t.Helper()
	base, err := (&sqlite.Driver{}).Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	w := &wireFixture{base: base, target: testTarget(), version: "PostgreSQL 8.0.2, Redshift 1.0.12345", caseSetting: "off", collation: "case_sensitive", superuser: true}
	for _, q := range []string{`ATTACH DATABASE ':memory:' AS stage`, `CREATE TABLE rs_meta(id INTEGER PRIMARY KEY AUTOINCREMENT,schema_name TEXT,name TEXT,comment TEXT NOT NULL DEFAULT '')`} {
		if _, err = w.exec(q, nil); err != nil {
			_ = base.Close()
			t.Fatal(err)
		}
	}
	db := sql.OpenDB(w)
	db.SetMaxOpenConns(1)
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
		if err := base.Close(); err != nil {
			t.Error(err)
		}
	})
	return w, db
}

func (w *wireFixture) Driver() driver.Driver                        { return wireDriver{w} }
func (w *wireFixture) Connect(context.Context) (driver.Conn, error) { return &wireConn{w: w}, nil }

type wireDriver struct{ w *wireFixture }

func (d wireDriver) Open(string) (driver.Conn, error) { return d.w.Connect(context.Background()) }

type wireConn struct {
	w           *wireFixture
	inTx, first bool
}

func (c *wireConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("unexpected Prepare") }
func (c *wireConn) Close() error                        { return nil }
func (c *wireConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}
func (c *wireConn) BeginTx(ctx context.Context, _ driver.TxOptions) (driver.Tx, error) {
	tx, err := c.w.base.(driver.ConnBeginTx).BeginTx(ctx, driver.TxOptions{})
	if err != nil {
		return nil, err
	}
	c.inTx, c.first = true, true
	return &wireTx{c: c, base: tx}, nil
}

type wireTx struct {
	c    *wireConn
	base driver.Tx
}

func (t *wireTx) Commit() error {
	err := t.base.Commit()
	t.c.inTx = false
	if err == nil {
		t.c.w.commits++
		if t.c.w.loseCommit {
			t.c.w.loseCommit = false
			return io.EOF
		}
	}
	return err
}
func (t *wireTx) Rollback() error { t.c.inTx = false; return t.base.Rollback() }

func (w *wireFixture) exec(query string, args []driver.NamedValue) (driver.Result, error) {
	return w.base.(driver.ExecerContext).ExecContext(context.Background(), query, args)
}
func (w *wireFixture) query(query string, args []driver.NamedValue) (driver.Rows, error) {
	return w.base.(driver.QueryerContext).QueryContext(context.Background(), query, args)
}
func named(values ...any) []driver.NamedValue {
	out := make([]driver.NamedValue, len(values))
	for i, v := range values {
		out[i] = driver.NamedValue{Ordinal: i + 1, Value: v}
	}
	return out
}

var createName = regexp.MustCompile(`^CREATE TABLE "([a-z_0-9]+)"\."([a-z_0-9]+)"`)
var commentName = regexp.MustCompile(`^COMMENT ON TABLE "([a-z_0-9]+)"\."([a-z_0-9]+)" IS '([^']*)'$`)
var dropName = regexp.MustCompile(`^DROP TABLE "([a-z_0-9]+)"\."([a-z_0-9]+)" RESTRICT$`)

func (c *wireConn) ExecContext(_ context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	if c.inTx && c.first {
		c.first = false
		if !strings.HasPrefix(q, "LOCK TABLE ") && !strings.HasPrefix(q, "CREATE TABLE ") {
			return nil, errors.New("snapshot operation before lock")
		}
	}
	if strings.HasPrefix(q, "LOCK TABLE ") {
		c.w.locks++
		if c.w.beforeLock != nil {
			c.w.beforeLock()
		}
		return driver.RowsAffected(0), nil
	}
	if c.w.failEvent && strings.HasPrefix(q, `INSERT INTO "stage"."gomigrate_rs_events"`) {
		return nil, errors.New("private-secret SQL constraint rejection")
	}
	if m := createName.FindStringSubmatch(q); m != nil {
		c.w.ddl++
		translated := strings.ReplaceAll(q, " ENCODE RAW", "")
		translated = strings.TrimSuffix(translated, " DISTSTYLE EVEN")
		result, err := c.w.exec(translated, args)
		if err == nil {
			_, err = c.w.exec(`INSERT INTO rs_meta(schema_name,name) VALUES ($1,$2)`, named(m[1], m[2]))
		}
		return result, err
	}
	if m := commentName.FindStringSubmatch(q); m != nil {
		return c.w.exec(`UPDATE rs_meta SET comment=$1 WHERE schema_name=$2 AND name=$3`, named(m[3], m[1], m[2]))
	}
	if m := dropName.FindStringSubmatch(q); m != nil {
		c.w.ddl++
		result, err := c.w.exec(strings.TrimSuffix(q, " RESTRICT"), args)
		if err == nil {
			_, err = c.w.exec(`DELETE FROM rs_meta WHERE schema_name=$1 AND name=$2`, named(m[1], m[2]))
		}
		return result, err
	}
	return c.w.exec(q, args)
}

func (c *wireConn) QueryContext(_ context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	if c.inTx && c.first {
		return nil, errors.New("snapshot query before lock")
	}
	switch q {
	case serverQuery:
		return valuesRows(c.w.version), nil
	case caseQuery:
		return valuesRows(c.w.caseSetting), nil
	case collationQuery:
		return valuesRows(c.w.collation), nil
	case identityQuery:
		return valuesRows(c.w.target.Namespace, c.w.target.Database), nil
	case superuserQuery:
		return valuesRows(c.w.superuser), nil
	case securityAdminQuery:
		return valuesRows(c.w.securityAdmin), nil
	case rlsPoliciesQuery, maskingPoliciesQuery:
		c.w.policyReads++
		count := int64(0)
		if q == rlsPoliciesQuery && c.w.policyKind == "rls" || q == maskingPoliciesQuery && c.w.policyKind == "masking" {
			count = 1
		}
		return valuesRows(count), nil
	case objectQuery:
		return c.w.query(`SELECT id,printf('created-%d',id),'r','owner',0,comment,length(comment) FROM rs_meta WHERE schema_name=$1 AND name=$2 LIMIT 2`, args)
	case columnsQuery:
		var name string
		r, err := c.w.query(`SELECT name FROM rs_meta WHERE id=$1`, args)
		if err != nil {
			return nil, err
		}
		v := make([]driver.Value, 1)
		err = r.Next(v)
		_ = r.Close()
		if err != nil {
			return nil, err
		}
		name = v[0].(string)
		return c.w.columnRows(name, false)
	case layoutQuery:
		return c.w.columnRows(args[2].Value.(string), true)
	case constraintsQuery, dependenciesQuery:
		return valuesRows(int64(0)), nil
	}
	if strings.HasPrefix(q, "SELECT COUNT(*) FROM pg_catalog.pg_class c") {
		return c.w.query(`SELECT COUNT(*) FROM rs_meta WHERE schema_name=$1 AND name IN ('gomigrate_rs_control','gomigrate_rs_events')`, args)
	}
	return c.w.query(q, args)
}

func (w *wireFixture) columnRows(name string, layout bool) (driver.Rows, error) {
	r, err := w.query(`PRAGMA stage.table_info("`+name+`")`, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = r.Close() }()
	var out [][]driver.Value
	for {
		v := make([]driver.Value, 6)
		err = r.Next(v)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if layout {
			out = append(out, []driver.Value{v[1], "none", false, int64(0), "", ""})
			continue
		}
		typeName := strings.ToUpper(v[2].(string))
		var oid, mod int64
		if strings.HasPrefix(typeName, "VARCHAR(") {
			n, _ := strconv.ParseInt(strings.TrimSuffix(strings.TrimPrefix(typeName, "VARCHAR("), ")"), 10, 64)
			oid, mod = 1043, n+4
		} else {
			pc := scalarColumn(Column{Type: typeName})
			oid, mod = pc.oid, pc.mod
		}
		out = append(out, []driver.Value{v[1], oid, mod, v[3].(int64) != 0, v[4] != nil, false, v[0].(int64) + 1})
	}
	width := 7
	if layout {
		width = 6
	}
	return &wireRows{width: width, data: out}, nil
}

type wireRows struct {
	width int
	data  [][]driver.Value
}

func valuesRows(v ...driver.Value) *wireRows {
	return &wireRows{width: len(v), data: [][]driver.Value{v}}
}
func (r *wireRows) Columns() []string {
	out := make([]string, r.width)
	for i := range out {
		out[i] = fmt.Sprint(i)
	}
	return out
}
func (r *wireRows) Close() error { return nil }
func (r *wireRows) Next(v []driver.Value) error {
	if len(r.data) == 0 {
		return io.EOF
	}
	copy(v, r.data[0])
	r.data = r.data[1:]
	return nil
}

func testCatalog(t *testing.T) *Catalog {
	t.Helper()
	cat, err := ParseCatalog(fstest.MapFS{
		"1_events.up.sql":   {Data: []byte(`CREATE TABLE stage.events(id INTEGER NOT NULL, active BOOLEAN, message VARCHAR)`)},
		"1_events.down.sql": {Data: []byte(`DROP TABLE stage.events`)},
		"2_more.up.sql":     {Data: []byte(`CREATE TABLE more(id BIGINT NOT NULL)`)},
		"2_more.down.sql":   {Data: []byte(`DROP TABLE more`)},
	})
	if err != nil {
		t.Fatal(err)
	}
	return cat
}
func testRunner(t *testing.T) (*wireFixture, *sql.DB, *Runner) {
	t.Helper()
	w, db := newWire(t)
	r, err := NewRunner(db, testTarget(), testCatalog(t))
	if err != nil {
		t.Fatal(err)
	}
	if err = r.Initialize(t.Context()); err != nil {
		t.Fatal(err)
	}
	return w, db, r
}
func mustExec(t *testing.T, w *wireFixture, q string, args ...any) {
	t.Helper()
	if _, err := w.exec(q, named(args...)); err != nil {
		t.Fatal(err)
	}
}
func objectCount(t *testing.T, w *wireFixture, name string) int64 {
	t.Helper()
	rows, err := w.query(`SELECT COUNT(*) FROM stage.sqlite_master WHERE type='table' AND name=$1`, named(name))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	v := make([]driver.Value, 1)
	if err = rows.Next(v); err != nil {
		t.Fatal(err)
	}
	return v[0].(int64)
}

func TestRunnerProductionCompositionAtomicityAndReceipts(t *testing.T) {
	w, _, r := testRunner(t)
	if err := r.Initialize(t.Context()); err != nil {
		t.Fatal(err)
	}
	p, err := r.Plan(t.Context(), migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(p.SQL, p.MetadataSQL) || !strings.Contains(p.DDL, `"stage"."events"`) || !validDigest(p.Marker) {
		t.Fatalf("incomplete preview: %+v", p)
	}
	w.failEvent = true
	if _, err = r.Execute(t.Context(), migrate.Up, p.ID); !errors.Is(err, ErrDatabase) || strings.Contains(err.Error(), "private-secret") {
		t.Fatalf("late failure: %v", err)
	}
	if objectCount(t, w, "events") != 0 {
		t.Fatal("DDL escaped failed receipt transaction")
	}
	if _, found, err := r.Receipt(t.Context(), p.ID); err != nil || found {
		t.Fatalf("receipt escaped rollback: %t %v", found, err)
	}
	w.failEvent = false
	if _, err = r.Execute(t.Context(), migrate.Up, p.ID); err != nil {
		t.Fatal(err)
	}
	mustExec(t, w, `INSERT INTO stage.events(id,active,message) VALUES (1,1,'preserved')`)
	if err = r.Validate(t.Context()); err != nil {
		t.Fatal(err)
	}
	if receipt, found, err := r.Receipt(t.Context(), p.ID); err != nil || !found || receipt.Revision != 1 || receipt.Marker != p.Marker {
		t.Fatalf("receipt: %+v %t %v", receipt, found, err)
	}
	before := w.ddl
	if _, err = r.Execute(t.Context(), migrate.Up, p.ID); !errors.Is(err, migrate.ErrPlanChanged) || w.ddl != before {
		t.Fatalf("reused approval dispatched DDL: %v", err)
	}
	down, err := r.Plan(t.Context(), migrate.Down)
	if err != nil {
		t.Fatal(err)
	}
	w.failEvent = true
	if _, err = r.Execute(t.Context(), migrate.Down, down.ID); !errors.Is(err, ErrDatabase) || objectCount(t, w, "events") != 1 {
		t.Fatalf("DROP escaped receipt failure: %v", err)
	}
	w.failEvent = false
	if _, err = r.Execute(t.Context(), migrate.Down, down.ID); err != nil {
		t.Fatal(err)
	}
	if objectCount(t, w, "events") != 0 {
		t.Fatal("marked rollback failed")
	}
	if _, found, err := r.Receipt(t.Context(), p.ID); err != nil || !found {
		t.Fatalf("Up receipt lost after Down: %t %v", found, err)
	}
	if _, err = r.Execute(t.Context(), migrate.Down, down.ID); !errors.Is(err, migrate.ErrPlanChanged) {
		t.Fatalf("Down reused: %v", err)
	}
}

func TestRunnerGenerationFenceAndCAS(t *testing.T) {
	w, db, r := testRunner(t)
	p, err := r.Plan(t.Context(), migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	b, err := r.InspectBinding(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	newTarget := b.Target
	newTarget.RestoreGeneration = strings.Repeat("b", 64)
	rotated, err := r.Rebind(t.Context(), b, newTarget)
	if err != nil {
		t.Fatal(err)
	}
	if rotated.Revision != b.Revision+1 {
		t.Fatal("binding revision did not advance")
	}
	if got, err := r.Rebind(t.Context(), b, newTarget); err != nil || got != rotated {
		t.Fatalf("explicit exact retry: %+v %v", got, err)
	}
	other := newTarget
	other.RestoreGeneration = strings.Repeat("c", 64)
	if _, err = r.Rebind(t.Context(), b, other); !errors.Is(err, ErrApprovalTarget) {
		t.Fatalf("stale CAS: %v", err)
	}
	before := w.ddl
	if _, err = r.Execute(t.Context(), migrate.Up, p.ID); !errors.Is(err, ErrApprovalTarget) || before != w.ddl {
		t.Fatalf("old generation: %v", err)
	}
	fresh, err := NewRunner(db, newTarget, testCatalog(t))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = fresh.Execute(t.Context(), migrate.Up, p.ID); !errors.Is(err, migrate.ErrPlanChanged) {
		t.Fatalf("stale plan on new generation: %v", err)
	}
	plan, err := fresh.Plan(t.Context(), migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = fresh.Execute(t.Context(), migrate.Up, plan.ID); err != nil {
		t.Fatal(err)
	}
}

func TestRunnerFenceIsRecheckedInsideWriteTransaction(t *testing.T) {
	w, _, r := testRunner(t)
	p, err := r.Plan(t.Context(), migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	lock := w.locks
	w.beforeLock = func() {
		// Execute's preliminary Plan sees G0. The write transaction observes
		// rotation before its first protected read and must refuse application SQL.
		if w.locks == lock+2 {
			mustExec(t, w, `UPDATE stage.gomigrate_rs_control SET generation=$1,binding_revision=2,previous_generation=$2,previous_revision=1`, strings.Repeat("b", 64), strings.Repeat("a", 64))
		}
	}
	before := w.ddl
	if _, err = r.Execute(t.Context(), migrate.Up, p.ID); !errors.Is(err, ErrApprovalTarget) || before != w.ddl {
		t.Fatalf("missing transaction generation fence: %v", err)
	}
}

func TestRunnerLostAcknowledgementAndCompetingApprovals(t *testing.T) {
	w, _, r := testRunner(t)
	p, err := r.Plan(t.Context(), migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	// Lose only the write commit, after Execute's preliminary read transaction.
	lock := w.locks
	w.beforeLock = func() {
		if w.locks == lock+2 {
			w.loseCommit = true
		}
	}
	if _, err = r.Execute(t.Context(), migrate.Up, p.ID); !errors.Is(err, migrate.ErrCommitOutcomeUnknown) {
		t.Fatalf("lost acknowledgement: %v", err)
	}
	w.beforeLock = nil
	if _, found, err := r.Receipt(t.Context(), p.ID); err != nil || !found || objectCount(t, w, "events") != 1 {
		t.Fatalf("positive receipt: %t %v", found, err)
	}
	p, err = r.Plan(t.Context(), migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	results := make(chan error, 2)
	for range 2 {
		go func() { _, err := r.Execute(t.Context(), migrate.Up, p.ID); results <- err }()
	}
	wins := 0
	var competingError error
	for range 2 {
		err := <-results
		if err == nil {
			wins++
		} else if !errors.Is(err, migrate.ErrPlanChanged) {
			competingError = err
		}
	}
	if competingError != nil {
		t.Fatal(competingError)
	}
	if wins != 1 {
		t.Fatalf("competing approval winners: %d", wins)
	}
}

func TestRunnerPreservesReplacementAndCorruptControls(t *testing.T) {
	w, _, r := testRunner(t)
	p, err := r.Plan(t.Context(), migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = r.Execute(t.Context(), migrate.Up, p.ID); err != nil {
		t.Fatal(err)
	}
	down, err := r.Plan(t.Context(), migrate.Down)
	if err != nil {
		t.Fatal(err)
	}
	conn := &wireConn{w: w}
	if _, err = conn.ExecContext(t.Context(), down.DDL, nil); err != nil {
		t.Fatal(err)
	}
	if _, err = conn.ExecContext(t.Context(), p.DDL, nil); err != nil {
		t.Fatal(err)
	}
	mustExec(t, w, `INSERT INTO stage.events(id,message) VALUES (42,'foreign')`)
	before := w.ddl
	if _, err = r.Execute(t.Context(), migrate.Down, down.ID); !errors.Is(err, ErrEvidence) || w.ddl != before || objectCount(t, w, "events") != 1 {
		t.Fatalf("replacement removed: %v", err)
	}
	mustExec(t, w, `INSERT INTO stage.gomigrate_rs_control SELECT * FROM stage.gomigrate_rs_control`)
	if _, err = r.Plan(t.Context(), migrate.Up); !errors.Is(err, ErrControlState) {
		t.Fatalf("unenforced duplicate singleton accepted: %v", err)
	}
}

func TestRunnerRejectsWrongServerIdentityAndSettings(t *testing.T) {
	for _, kind := range []string{"postgres", "namespace", "database", "case", "collation"} {
		t.Run(kind, func(t *testing.T) {
			w, db := newWire(t)
			switch kind {
			case "postgres":
				w.version = "PostgreSQL 18.0"
			case "namespace":
				w.target.Namespace = "12345678-1234-4234-8234-123456789abd"
			case "database":
				w.target.Database = "other"
			case "case":
				w.caseSetting = "on"
			case "collation":
				w.collation = "case_insensitive"
			}
			r, err := NewRunner(db, testTarget(), testCatalog(t))
			if err != nil {
				t.Fatal(err)
			}
			if err = r.Initialize(t.Context()); !errors.Is(err, ErrApprovalTarget) || w.ddl != 0 {
				t.Fatalf("unverified target initialized: %v", err)
			}
		})
	}
}
