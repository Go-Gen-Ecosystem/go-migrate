// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package firebird_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	native "github.com/go-gen-ecosystem/go-migrate/firebird"
	"github.com/go-gen-ecosystem/go-migrate/internal/testfixture"
)

const fbNativeTable = "NativeEvents"

type fbNativeFixture struct {
	db      *sql.DB
	dsn     string
	catalog *native.Catalog
}

func TestFirebirdRunnerNativeRefusesExternalDrift(t *testing.T) {
	for _, change := range []string{"preexisting", "alter", "recreate"} {
		t.Run(change, func(t *testing.T) {
			f := fbNativeOpen(t)
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			runner := fbNativeRunner(t, f.db, f.catalog)
			if err := runner.Initialize(ctx); err != nil {
				t.Fatal("initialize drift fixture")
			}
			up := fbNativePlan(t, ctx, runner, migrate.Up)
			if change == "preexisting" {
				if err := fbNativeAdminStatements(ctx, f.db, up.SQL); err != nil {
					t.Fatal("create independently owned preexisting fixture table: ", err)
				}
			} else {
				if _, err := runner.Execute(ctx, migrate.Up, up.ID); err != nil {
					t.Fatal("seed before external drift")
				}
			}
			before := f.incarnation(t)
			var approved string
			if change != "preexisting" {
				approved = fbNativePlan(t, ctx, runner, migrate.Down).ID
			}
			switch change {
			case "alter":
				if err := fbNativeAdminStatements(ctx, f.db, `ALTER TABLE "NativeEvents" ADD "Extra" INTEGER`); err != nil {
					t.Fatal("alter own disposable table: ", err)
				}
			case "recreate":
				if err := fbNativeAdminReplace(ctx, f.db, `DROP TABLE "NativeEvents"`, up.SQL); err != nil {
					t.Fatal("replace own disposable table: ", err)
				}
				if f.incarnation(t) == before {
					t.Fatal("independent recreation did not change incarnation")
				}
			}
			journal, actual := f.snapshot(t), f.incarnation(t)
			direction, id := migrate.Down, approved
			if change == "preexisting" {
				direction, id = migrate.Up, up.ID
			}
			if _, err := runner.Plan(ctx, direction); !errors.Is(err, migrate.ErrPlanChanged) {
				t.Fatal("preview certified externally changed object")
			}
			if _, err := runner.Execute(ctx, direction, id); !errors.Is(err, migrate.ErrPlanChanged) {
				t.Fatal("approved execution accepted external object drift")
			}
			if f.snapshot(t) != journal || f.incarnation(t) != actual {
				t.Fatal("drift rejection changed external object or journal")
			}
		})
	}
}

func fbNativeOpen(t *testing.T) *fbNativeFixture {
	t.Helper()
	return fbNativeOpenDSN(t, os.Getenv("GOMIGRATE_TEST_FIREBIRD_DSN"))
}

func fbNativeOpenDSN(t *testing.T, raw string) *fbNativeFixture {
	t.Helper()
	shared := testfixture.FirebirdDatabase(t, raw, fbNativeTable, "GOMIGRATE_FB_HISTORY", "GOMIGRATE_FB_CONTROL")
	f := &fbNativeFixture{db: shared.DB, dsn: shared.DSN}
	var err error
	f.catalog, err = native.ParseCatalog(fstest.MapFS{
		"1_events.up.sql":   {Data: []byte(`CREATE TABLE "NativeEvents" ("Id" INTEGER PRIMARY KEY,"Flag" BOOLEAN,"Born" DATE)`)},
		"1_events.down.sql": {Data: []byte(`DROP TABLE "NativeEvents"`)},
	})
	if err != nil {
		t.Fatal("compile native integration catalog")
	}
	return f
}

func fbNativeRunner(t *testing.T, db *sql.DB, cat *native.Catalog) *native.Runner {
	t.Helper()
	runner, err := native.NewRunner(db, cat)
	if err != nil {
		t.Fatal("construct public Firebird runner")
	}
	return runner
}

func (f *fbNativeFixture) read(t *testing.T, query string, args ...any) []string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	tx, err := f.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted, ReadOnly: true})
	if err != nil {
		t.Fatal("independent native read transaction")
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		t.Fatal("independent native query failed")
	}
	var values []string
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			t.Fatal("independent native scalar scan")
		}
		values = append(values, value)
	}
	rowsErr, closeErr := rows.Err(), rows.Close()
	if rowsErr != nil || closeErr != nil || tx.Commit() != nil {
		t.Fatal("independent native read could not complete")
	}
	return values
}

func (f *fbNativeFixture) incarnation(t *testing.T) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	tx, err := f.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted, ReadOnly: true})
	if err != nil {
		t.Fatal("physical incarnation read transaction")
	}
	defer func() { _ = tx.Rollback() }()
	var key []byte
	var version int64
	err = tx.QueryRowContext(ctx, "SELECT RDB$DB_KEY,RDB$RECORD_VERSION FROM RDB$RELATIONS WHERE RDB$RELATION_NAME=?", fbNativeTable).Scan(&key, &version)
	if errors.Is(err, sql.ErrNoRows) {
		if err := tx.Commit(); err != nil {
			t.Fatal("commit physical absence observation")
		}
		return ""
	}
	if err != nil || len(key) != 8 || version <= 0 || tx.Commit() != nil {
		t.Fatal("physical incarnation unavailable")
	}
	return hex.EncodeToString(key) + ":" + strconv.FormatInt(version, 10)
}

func (f *fbNativeFixture) snapshot(t *testing.T) [32]byte {
	t.Helper()
	values := f.read(t, "SELECT TRIM(INSTANCE)||':'||TRIM(TARGET)||':'||CAST(CONTROL_ID AS VARCHAR(10))||':'||CAST(HISTORY_ID AS VARCHAR(10))||':'||CAST(REVISION AS VARCHAR(32)) FROM GOMIGRATE_FB_CONTROL WHERE SINGLETON=1")
	values = append(values, f.read(t, "SELECT CAST(REVISION AS VARCHAR(32))||':'||TRIM(PLAN_ID)||':'||VERSION_LABEL||':'||CAST(DIRECTION AS VARCHAR(5))||':'||TRIM(CHECKSUM)||':'||TABLE_NAME||':'||TRIM(INCARNATION)||':'||TRIM(SHAPE) FROM GOMIGRATE_FB_HISTORY ORDER BY REVISION")...)
	return sha256.Sum256([]byte(strings.Join(values, "\n")))
}

func fbNativePlan(t *testing.T, ctx context.Context, runner *native.Runner, dir migrate.Direction) native.Plan {
	t.Helper()
	plan, err := runner.Plan(ctx, dir)
	if err != nil {
		t.Fatalf("public native plan: %v", err)
	}
	return plan
}

func TestFirebirdRunnerNativeRoundTripAndReceipts(t *testing.T) {
	f := fbNativeOpen(t)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	runner := fbNativeRunner(t, f.db, f.catalog)
	if _, err := runner.Plan(ctx, migrate.Up); err == nil {
		t.Fatal("uninitialized plan accepted an unavailable journal")
	}
	if rows := f.read(t, "SELECT TRIM(RDB$RELATION_NAME) FROM RDB$RELATIONS WHERE RDB$RELATION_NAME IN ('GOMIGRATE_FB_CONTROL','GOMIGRATE_FB_HISTORY')"); len(rows) != 0 {
		t.Fatal("read-only plan bootstrapped the journal")
	}
	if err := fbNativeRunner(t, f.db, nil).Initialize(ctx); err != nil {
		t.Fatalf("real native initialize: %v", err)
	}
	before := f.snapshot(t)
	if err := runner.Initialize(ctx); err != nil || f.snapshot(t) != before {
		t.Fatal("idempotent bootstrap changed healthy journal")
	}
	up := fbNativePlan(t, ctx, runner, migrate.Up)
	if up.Version != "1" || len(up.ID) != 64 || f.snapshot(t) != before {
		t.Fatal("prediction changed actual history or lost approval")
	}
	if _, err := runner.Execute(ctx, migrate.Up, ""); !errors.Is(err, migrate.ErrPlanChanged) || f.snapshot(t) != before {
		t.Fatal("unapproved native execution changed durable state")
	}
	if _, err := runner.Execute(ctx, migrate.Up, up.ID); err != nil {
		t.Fatalf("real approved CREATE: %v", err)
	}
	first := f.incarnation(t)
	if first == "" {
		t.Fatal("approved CREATE lacks a physical incarnation")
	}
	recovery := fbNativeRunner(t, f.db, nil)
	receipt, found, err := recovery.Receipt(ctx, up.ID)
	if err != nil || !found || receipt.Revision != 1 || receipt.PlanID != up.ID || receipt.Version != "1" || receipt.Direction != migrate.Up || receipt.Table != fbNativeTable || len(receipt.Incarnation) != 64 || len(receipt.Shape) != 64 {
		t.Fatal("fresh source-free lookup lost atomic CREATE receipt")
	}
	before = f.snapshot(t)
	if _, err := runner.Execute(ctx, migrate.Up, up.ID); !errors.Is(err, migrate.ErrPlanChanged) || f.snapshot(t) != before || f.incarnation(t) != first {
		t.Fatal("committed approval replay changed physical or durable state")
	}
	down := fbNativePlan(t, ctx, runner, migrate.Down)
	if _, err := runner.Execute(ctx, migrate.Down, down.ID); err != nil || f.incarnation(t) != "" {
		t.Fatalf("real approved DROP: %v", err)
	}
	removed, found, err := recovery.Receipt(ctx, down.ID)
	if err != nil || !found || removed.Revision != 2 || removed.Incarnation != receipt.Incarnation || removed.Shape != receipt.Shape || removed.Direction != migrate.Down {
		t.Fatal("DROP receipt lost the exact removed incarnation")
	}
	if original, found, err := recovery.Receipt(ctx, up.ID); err != nil || !found || original != receipt {
		t.Fatal("later rollback erased immutable original receipt")
	}
	fresh := fbNativePlan(t, ctx, runner, migrate.Up)
	if fresh.ID == up.ID {
		t.Fatal("Up/Down journal revision allowed approval ABA")
	}
	before = f.snapshot(t)
	if _, err := runner.Execute(ctx, migrate.Up, up.ID); !errors.Is(err, migrate.ErrPlanChanged) || f.snapshot(t) != before {
		t.Fatal("old pre-ABA approval was accepted")
	}
	if _, found, err := recovery.Receipt(ctx, strings.Repeat("e", 64)); err != nil || found {
		t.Fatal("receipt lookup invented an uncommitted operation")
	}
}

func TestFirebirdRunnerNativeConcurrentAndCrossDatabase(t *testing.T) {
	a := fbNativeOpen(t)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	gate := &fbNativeGate{}
	first, second := fbNativeRunner(t, fbNativeGatedPool(t, a, gate), a.catalog), fbNativeRunner(t, fbNativeGatedPool(t, a, gate), a.catalog)
	t.Cleanup(func() {
		gate.Lock()
		defer gate.Unlock()
		for _, diagnostic := range gate.diagnostics {
			t.Log(diagnostic)
		}
	})
	if err := first.Initialize(ctx); err != nil {
		t.Fatalf("initialize actual concurrent target: %v", err)
	}
	plan := fbNativePlan(t, ctx, first, migrate.Up)
	gate.Lock()
	gate.sql = plan.SQL
	gate.Unlock()
	fbNativeRace(t, ctx, first, second, migrate.Up, plan.ID)
	gate.Lock()
	upCalls := gate.calls
	gate.Unlock()
	if upCalls != 1 {
		t.Fatal("concurrent Up dispatched more than once")
	}
	if a.incarnation(t) == "" || fbNativePlan(t, ctx, first, migrate.Up).Version != "" {
		t.Fatal("concurrent clients did not publish exactly one migration")
	}
	t.Run("cross-database", func(t *testing.T) {
		fbNativeCrossDatabase(t, ctx, first, plan.ID)
	})
	down := fbNativePlan(t, ctx, first, migrate.Down)
	gate.Lock()
	gate.sql, gate.calls = down.SQL, 0
	gate.Unlock()
	fbNativeRace(t, ctx, first, second, migrate.Down, down.ID)
	gate.Lock()
	downCalls := gate.calls
	gate.Unlock()
	if downCalls != 1 {
		t.Fatal("concurrent Down dispatched more than once")
	}
	if a.incarnation(t) != "" {
		t.Fatal("concurrent Down retained application table")
	}
	if receipt, found, err := first.Receipt(ctx, down.ID); err != nil || !found || receipt.Revision != 2 {
		t.Fatal("concurrent Down did not publish exactly one receipt")
	}
}

func fbNativeRace(t *testing.T, ctx context.Context, first, second *native.Runner, direction migrate.Direction, id string) {
	t.Helper()
	start := make(chan struct{})
	result := make(chan error, 2)
	var joined sync.WaitGroup
	for _, runner := range []*native.Runner{first, second} {
		joined.Go(func() { <-start; _, err := runner.Execute(ctx, direction, id); result <- err })
	}
	close(start)
	joined.Wait()
	close(result)
	winners := 0
	for err := range result {
		switch {
		case err == nil:
			winners++
		case errors.Is(err, migrate.ErrPlanChanged):
		case direction == migrate.Down && errors.Is(err, native.ErrCoordinatorBusy):
		default:
			t.Fatalf("concurrent native loser: %v", err)
		}
	}
	if winners != 1 {
		t.Fatal("concurrent clients did not publish exactly one migration")
	}
}

func fbNativeCrossDatabase(t *testing.T, ctx context.Context, first *native.Runner, approvedUp string) {
	t.Helper()
	raw := os.Getenv("GOMIGRATE_TEST_FIREBIRD_SECOND_DSN")
	if raw == "" {
		t.Skip("optional second exclusive Firebird database not configured")
	}
	b := fbNativeOpenDSN(t, raw)
	destination := fbNativeRunner(t, b.db, b.catalog)
	if err := destination.Initialize(ctx); err != nil {
		t.Fatal("initialize second actual target")
	}
	before := b.snapshot(t)
	if _, err := destination.Execute(ctx, migrate.Up, approvedUp); !errors.Is(err, migrate.ErrPlanChanged) || b.snapshot(t) != before || b.incarnation(t) != "" {
		t.Fatal("cross-database approval mutated destination")
	}
	bUp := fbNativePlan(t, ctx, destination, migrate.Up)
	if _, err := destination.Execute(ctx, migrate.Up, bUp.ID); err != nil {
		t.Fatal("seed matching destination history")
	}
	bIncarnation, before := b.incarnation(t), b.snapshot(t)
	aDown := fbNativePlan(t, ctx, first, migrate.Down)
	if _, err := destination.Execute(ctx, migrate.Down, aDown.ID); !errors.Is(err, migrate.ErrPlanChanged) || b.snapshot(t) != before || b.incarnation(t) != bIncarnation {
		t.Fatal("cross-database rollback ignored matching history's target identity")
	}
}
