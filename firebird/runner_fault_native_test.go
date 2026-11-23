// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package firebird_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/nakagami/firebirdsql"
)

type fbNativeGate struct {
	sync.Mutex
	sql           string
	calls         int
	opened        int
	closed        map[int]bool
	commitConn    int
	loseCommit    bool
	fired         bool
	entered       chan struct{}
	release       chan struct{}
	enteredOnce   sync.Once
	commitEntered chan struct{}
	commitRelease chan struct{}
	commitOnce    sync.Once
	diagnostics   []string
}

type fbNativeConnector struct {
	driver.Connector
	gate *fbNativeGate
}

//nolint:interfacebloat // Preserve the actual stock driver's database/sql methods.
type fbNativeDriverConn interface {
	driver.Conn
	driver.ConnBeginTx
	driver.ConnPrepareContext
	driver.ExecerContext
	driver.QueryerContext
	driver.Pinger
	driver.Validator
	driver.NamedValueChecker
}

type fbNativeGateConn struct {
	fbNativeDriverConn
	gate *fbNativeGate
	id   int
	seen bool
}

func (c fbNativeConnector) Connect(ctx context.Context) (driver.Conn, error) {
	raw, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	base, ok := raw.(fbNativeDriverConn)
	if !ok {
		_ = raw.Close()
		return nil, errors.New("stock Firebird driver method set changed")
	}
	c.gate.Lock()
	c.gate.opened++
	id := c.gate.opened
	c.gate.Unlock()
	return &fbNativeGateConn{fbNativeDriverConn: base, gate: c.gate, id: id}, nil
}

func (c *fbNativeGateConn) Close() error {
	c.gate.Lock()
	if c.gate.closed == nil {
		c.gate.closed = make(map[int]bool)
	}
	c.gate.closed[c.id] = true
	c.gate.Unlock()
	return c.fbNativeDriverConn.Close()
}

func (c *fbNativeGateConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	tx, err := c.fbNativeDriverConn.BeginTx(ctx, opts)
	c.observe("begin", err)
	if err != nil {
		return nil, err
	}
	c.gate.Lock()
	c.seen = false
	c.gate.Unlock()
	return &fbNativeGateTx{Tx: tx, conn: c}, nil
}

func (c *fbNativeGateConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	c.gate.Lock()
	matched := c.gate.sql != "" && query == c.gate.sql
	if matched {
		c.gate.calls++
		c.seen = true
	}
	c.gate.Unlock()
	if matched && c.gate.entered != nil {
		c.gate.enteredOnce.Do(func() { close(c.gate.entered) })
		select {
		case <-c.gate.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	result, err := c.fbNativeDriverConn.ExecContext(ctx, query, args)
	c.observe(fbNativeCategory(query), err)
	return result, err
}

func (c *fbNativeGateConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	rows, err := c.fbNativeDriverConn.QueryContext(ctx, query, args)
	c.observe(fbNativeCategory(query), err)
	return rows, err
}

func fbNativeCategory(query string) string {
	switch {
	case strings.Contains(query, "RDB$GET_CONTEXT"):
		return "target"
	case strings.Contains(query, "GOMIGRATE_FB_CONTROL"):
		return "coordinator"
	case strings.Contains(query, "RDB$"):
		return "metadata"
	case strings.Contains(query, "GOMIGRATE_FB_HISTORY"):
		return "history"
	default:
		return "application"
	}
}

func (c *fbNativeGateConn) observe(category string, err error) {
	if err == nil {
		return
	}
	var vendor *firebirdsql.FbError
	if !errors.As(err, &vendor) {
		return
	}
	c.gate.Lock()
	c.gate.diagnostics = append(c.gate.diagnostics, fmt.Sprintf("category=%s SQLCODE=%d GDS=%v", category, vendor.SQLCode, vendor.GDSCodes))
	c.gate.Unlock()
}

type fbNativeGateTx struct {
	driver.Tx
	conn *fbNativeGateConn
}

func (tx *fbNativeGateTx) Commit() error {
	g := tx.conn.gate
	g.Lock()
	matched := tx.conn.seen && g.commitEntered != nil
	g.Unlock()
	if matched {
		g.commitOnce.Do(func() { close(g.commitEntered) })
		<-g.commitRelease
	}
	if err := tx.Tx.Commit(); err != nil {
		return err
	}
	g.Lock()
	defer g.Unlock()
	if tx.conn.seen && g.loseCommit && !g.fired {
		g.fired = true
		g.commitConn = tx.conn.id
		// Interface-boundary loss, not a physical network packet drop: the
		// actual server COMMIT above succeeded before the driver returns EOF.
		return io.EOF
	}
	return nil
}

func TestFirebirdRunnerNativeReceiptAbsentBeforeCommit(t *testing.T) {
	f := fbNativeOpen(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	direct := fbNativeRunner(t, f.db, f.catalog)
	if err := direct.Initialize(ctx); err != nil {
		t.Fatal("initialize before-commit fixture")
	}
	plan := fbNativePlan(t, ctx, direct, migrate.Up)
	gate := &fbNativeGate{sql: plan.SQL, commitEntered: make(chan struct{}), commitRelease: make(chan struct{})}
	wrapped := fbNativeRunner(t, fbNativeGatedPool(t, f, gate), f.catalog)
	result, done := make(chan error, 1), make(chan struct{})
	go func() { defer close(done); _, err := wrapped.Execute(ctx, migrate.Up, plan.ID); result <- err }()
	var once sync.Once
	release := func() { once.Do(func() { close(gate.commitRelease) }) }
	t.Cleanup(func() {
		release()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("before-commit client did not terminate")
		}
	})
	select {
	case <-gate.commitEntered:
	case <-ctx.Done():
		t.Fatal("real application DDL never reached pre-COMMIT boundary")
	}
	recovery := fbNativeRunner(t, f.db, nil)
	if _, found, err := recovery.Receipt(ctx, plan.ID); err != nil || found {
		t.Fatal("uncommitted application transaction published a receipt")
	}
	if f.incarnation(t) != "" {
		t.Fatal("uncommitted CREATE became independently visible")
	}
	release()
	select {
	case err := <-result:
		if err != nil {
			t.Fatal("commit paused application transaction: ", err)
		}
	case <-ctx.Done():
		t.Fatal("paused commit failed to finish")
	}
	if receipt, found, err := recovery.Receipt(ctx, plan.ID); err != nil || !found || receipt.Revision != 1 || f.incarnation(t) == "" {
		t.Fatal("completed commit did not atomically publish receipt and object")
	}
}

func fbNativeGatedPool(t *testing.T, f *fbNativeFixture, gate *fbNativeGate) *sql.DB {
	t.Helper()
	d, ok := f.db.Driver().(driver.DriverContext)
	if !ok {
		t.Fatal("stock Firebird connector unavailable")
	}
	base, err := d.OpenConnector(f.dsn)
	if err != nil {
		t.Fatal("copy verified local stock-driver connection")
	}
	db := sql.OpenDB(fbNativeConnector{Connector: base, gate: gate})
	db.SetMaxOpenConns(2)
	db.SetMaxIdleConns(2)
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error("close exact-DDL observer pool")
		}
	})
	return db
}

func TestFirebirdRunnerNativeExternalDDLAfterValidation(t *testing.T) {
	for _, operation := range []string{"replace_nonempty", "replace_empty", "alter", "index"} {
		t.Run(operation, func(t *testing.T) { fbNativeExternalDDL(t, operation) })
	}
}

func fbNativeExternalDDL(t *testing.T, operation string) {
	t.Helper()
	f := fbNativeOpen(t)
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	runner := fbNativeRunner(t, f.db, f.catalog)
	if err := runner.Initialize(ctx); err != nil {
		t.Fatal("initialize external-DDL fixture")
	}
	up := fbNativePlan(t, ctx, runner, migrate.Up)
	if _, err := runner.Execute(ctx, migrate.Up, up.ID); err != nil {
		t.Fatal("seed owned application table")
	}
	// The exact independent replacement sequence must work without a runner
	// transaction before its rejection can count as protection.
	admin := func(ctx context.Context) error {
		switch operation {
		case "alter":
			return fbNativeAdminStatements(ctx, f.db, `ALTER TABLE "NativeEvents" ADD "Extra" INTEGER`)
		case "index":
			return fbNativeAdminStatements(ctx, f.db, `CREATE INDEX "NativeExtra" ON "NativeEvents" ("Flag")`)
		default:
			return fbNativeAdminReplace(ctx, f.db, `DROP TABLE "NativeEvents"`, up.SQL)
		}
	}
	if err := admin(ctx); err != nil {
		t.Fatal("independent replacement baseline failed: ", err)
	}
	// The replacement invalidates the original receipt. Rebootstrap this owned
	// test namespace rather than approving an already drifted object.
	f.cleanup(t)
	reopened, openErr := sql.Open("firebirdsql", f.dsn)
	if openErr != nil {
		t.Fatal("reopen owned baseline pool")
	}
	f.db = reopened
	runner = fbNativeRunner(t, f.db, f.catalog)
	if err := runner.Initialize(ctx); err != nil {
		t.Fatal("initialize after baseline")
	}
	up = fbNativePlan(t, ctx, runner, migrate.Up)
	if _, err := runner.Execute(ctx, migrate.Up, up.ID); err != nil {
		t.Fatal("seed after baseline")
	}
	tx, err := f.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		t.Fatal("seed own application data transaction")
	}
	if operation != "replace_empty" {
		if _, err := tx.ExecContext(ctx, `INSERT INTO "NativeEvents" ("Id") VALUES(1)`); err != nil {
			t.Fatal("seed original application row")
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal("commit original application row")
	}
	before := f.incarnation(t)
	journalBefore := f.snapshot(t)
	down := fbNativePlan(t, ctx, runner, migrate.Down)
	gate := &fbNativeGate{sql: down.SQL, entered: make(chan struct{}), release: make(chan struct{})}
	wrapped := fbNativeRunner(t, fbNativeGatedPool(t, f, gate), f.catalog)
	result, done := make(chan error, 1), make(chan struct{})
	go func() {
		defer close(done)
		_, err := wrapped.Execute(ctx, migrate.Down, down.ID)
		result <- err
	}()
	var once sync.Once
	release := func() { once.Do(func() { close(gate.release) }) }
	t.Cleanup(func() {
		release()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("paused native migration did not terminate")
		}
	})
	select {
	case <-gate.entered:
	case <-ctx.Done():
		t.Fatal("approved DROP did not reach the actual driver execution boundary")
	}
	adminCtx, stopAdmin := context.WithTimeout(ctx, 2*time.Second)
	defer stopAdmin()
	adminResult, adminDone := make(chan error, 1), make(chan struct{})
	go func() {
		defer close(adminDone)
		err := admin(adminCtx)
		adminResult <- err
	}()
	t.Cleanup(func() {
		stopAdmin()
		select {
		case <-adminDone:
		case <-time.After(10 * time.Second):
			t.Error("owned external-DDL client did not terminate")
		}
	})
	var adminErr error
	select {
	case adminErr = <-adminResult:
		if adminErr == nil {
			t.Log("independent admin committed while approved DROP was paused after validation")
		}
		if adminErr != nil {
			t.Logf("independent replacement rejected: %v", adminErr)
		}
	case <-ctx.Done():
		t.Fatal("bounded independent admin did not terminate while runner remained paused")
	}
	release()
	var migrationErr error
	select {
	case migrationErr = <-result:
	case <-ctx.Done():
		t.Fatal("approved DROP did not finish after releasing execution boundary")
	}
	t.Logf("external-DDL outcome admin=%v migration_succeeded=%t", adminErr, migrationErr == nil)
	if adminErr != nil && !errors.Is(adminErr, context.DeadlineExceeded) {
		t.Fatal("admin failed for an unclassified reason; cannot certify metadata protection: ", adminErr)
	}
	switch {
	case adminErr == nil:
		if operation == "alter" || operation == "index" {
			if migrationErr == nil || f.incarnation(t) == "" || f.snapshot(t) != journalBefore {
				t.Fatal("approved DROP destroyed external metadata mutation or appended a receipt")
			}
			query := `SELECT TRIM(RDB$FIELD_NAME) FROM RDB$RELATION_FIELDS WHERE RDB$RELATION_NAME='NativeEvents' AND RDB$FIELD_NAME='Extra'`
			if operation == "index" {
				query = `SELECT TRIM(RDB$INDEX_NAME) FROM RDB$INDICES WHERE RDB$RELATION_NAME='NativeEvents' AND RDB$INDEX_NAME='NativeExtra'`
			}
			if rows := f.read(t, query); len(rows) != 1 {
				t.Fatal("refused migration lost committed external metadata")
			}
			if rows := f.read(t, `SELECT CAST("Id" AS VARCHAR(16)) FROM "NativeEvents"`); len(rows) != 1 || rows[0] != "1" {
				t.Fatal("refused migration lost original application row")
			}
			return
		}
		current := f.incarnation(t)
		if current == "" || current == before {
			t.Fatal("approved DROP destroyed an independently committed replacement incarnation")
		}
		if rows := f.read(t, `SELECT CAST("Id" AS VARCHAR(16)) FROM "NativeEvents"`); len(rows) != 1 || rows[0] != "2" {
			t.Fatal("approved DROP lost the external admin's synthetic replacement row")
		}
	case migrationErr == nil:
		if f.incarnation(t) != "" {
			t.Fatal("successful approved DROP retained its original object")
		}
	default:
		t.Fatal("runner's own approved DROP failed despite exclusive retained relation interest")
	}
}

func fbNativeAdminReplace(ctx context.Context, db *sql.DB, drop, create string) error {
	return fbNativeAdminStatements(ctx, db, drop, create, `INSERT INTO "NativeEvents" ("Id") VALUES(2)`)
}

func fbNativeAdminStatements(ctx context.Context, db *sql.DB, statements ...string) error {
	for phase, statement := range statements {
		tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
		if err == nil {
			_, err = tx.ExecContext(ctx, statement)
			if err == nil {
				err = tx.Commit()
			} else {
				_ = tx.Rollback()
			}
		}
		if err != nil {
			if ctx.Err() != nil {
				return fmt.Errorf("phase=%d: %w", phase, ctx.Err())
			}
			var vendor *firebirdsql.FbError
			if errors.As(err, &vendor) {
				return fmt.Errorf("phase=%d SQLCODE=%d GDS=%v", phase, vendor.SQLCode, vendor.GDSCodes)
			}
			return fmt.Errorf("phase=%d cancellation=%t deadline=%t", phase, errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded))
		}
	}
	return nil
}

func TestFirebirdRunnerNativeCommittedThenDriverEOF(t *testing.T) {
	f := fbNativeOpen(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	direct := fbNativeRunner(t, f.db, f.catalog)
	if err := direct.Initialize(ctx); err != nil {
		t.Fatal("initialize commit-loss fixture")
	}
	gate := &fbNativeGate{loseCommit: true}
	pool := fbNativeGatedPool(t, f, gate)
	runner := fbNativeRunner(t, pool, f.catalog)
	for i, direction := range []migrate.Direction{migrate.Up, migrate.Down} {
		plan := fbNativePlan(t, ctx, runner, direction)
		gate.Lock()
		gate.sql, gate.fired = plan.SQL, false
		gate.Unlock()
		if _, err := runner.Execute(ctx, direction, plan.ID); !errors.Is(err, migrate.ErrCommitOutcomeUnknown) {
			t.Fatal("real successful COMMIT followed by driver EOF must remain outcome unknown")
		}
		gate.Lock()
		fired, retired, count := gate.fired, gate.closed[gate.commitConn], gate.calls
		gate.Unlock()
		if !fired || !retired || count != i+1 {
			t.Fatal("lost acknowledgement must retire exact connection without resubmitting DDL")
		}
		// Recovery deliberately reuses the caller's same pool; a separate stock
		// pool also observes the durable history and physical application state.
		recovery := fbNativeRunner(t, pool, nil)
		receipt, found, err := recovery.Receipt(ctx, plan.ID)
		if err != nil || !found || receipt.Revision != int64(i+1) || receipt.Direction != direction {
			t.Fatal("same-pool source-free receipt did not recover actual committed outcome")
		}
		rows := f.read(t, `SELECT CAST(REVISION AS VARCHAR(16)) FROM GOMIGRATE_FB_HISTORY WHERE PLAN_ID=?`, plan.ID)
		if len(rows) != 1 || rows[0] != fmt.Sprint(i+1) {
			t.Fatal("independent attachment did not observe one durable receipt")
		}
		if exists := f.incarnation(t) != ""; exists != (direction == migrate.Up) {
			t.Fatal("independent physical application state differs from committed receipt")
		}
		if _, err := runner.Execute(ctx, direction, plan.ID); !errors.Is(err, migrate.ErrPlanChanged) {
			t.Fatal("recovered approval must never replay")
		}
		gate.Lock()
		count = gate.calls
		gate.Unlock()
		if count != i+1 {
			t.Fatal("stale execution dispatched another DDL")
		}
	}
	t.Log("fault boundary: real stock-driver/server COMMIT succeeds, wrapper returns EOF; no physical packet-loss claim")
}

func TestFirebirdRunnerNativeCanceledLockWaiter(t *testing.T) {
	f := fbNativeOpen(t)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	runner := fbNativeRunner(t, f.db, f.catalog)
	if err := runner.Initialize(ctx); err != nil {
		t.Fatal("initialize lock-wait fixture")
	}
	plan := fbNativePlan(t, ctx, runner, migrate.Up)
	before := f.snapshot(t)
	owner, err := f.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		t.Fatal("open independent fence owner")
	}
	defer func() { _ = owner.Rollback() }()
	if _, err := owner.ExecContext(ctx, `UPDATE GOMIGRATE_FB_CONTROL SET REVISION=REVISION WHERE SINGLETON=1`); err != nil {
		t.Fatal("acquire independent control lock")
	}
	gate := &fbNativeGate{sql: plan.SQL}
	waiter := fbNativeRunner(t, fbNativeGatedPool(t, f, gate), f.catalog)
	waitCtx, stop := context.WithTimeout(ctx, 150*time.Millisecond)
	defer stop()
	if _, err := waiter.Execute(waitCtx, migrate.Up, plan.ID); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("blocked contender must report caller deadline")
	}
	gate.Lock()
	calls := gate.calls
	gate.Unlock()
	if calls != 0 {
		t.Fatal("canceled fence waiter dispatched application DDL")
	}
	if err := owner.Rollback(); err != nil {
		t.Fatal("release independent owner")
	}
	if f.snapshot(t) != before || f.incarnation(t) != "" {
		t.Fatal("canceled waiter changed history or application schema")
	}
	if next := fbNativePlan(t, ctx, runner, migrate.Up); next.ID != plan.ID {
		t.Fatal("fresh replan changed after fully rolled-back waiter")
	}
	if _, err := runner.Execute(ctx, migrate.Up, plan.ID); err != nil {
		t.Fatal("independent fresh execution remained blocked after cancellation")
	}
}
