// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package firebird_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	native "github.com/go-gen-ecosystem/go-migrate/firebird"
	_ "github.com/nakagami/firebirdsql"
)

const fbNativeTable = "NativeEvents"

type fbNativeFixture struct {
	db                            *sql.DB
	dsn, path, guid, fileID, user string
	owned                         bool
	catalog                       *native.Catalog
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

// Databases are provisioned externally. A physical-file keyed ownership lock
// serializes opt-in consumers, including aliases of the same database. The
// suite only removes its own tables; it never creates or deletes database files.
func fbNativeOpenDSN(t *testing.T, raw string) *fbNativeFixture {
	t.Helper()
	if raw == "" {
		t.Skip("owned local Firebird fixture DSN not configured")
	}
	if os.Getenv("GOMIGRATE_TEST_FIREBIRD_DISPOSABLE") != "1" {
		t.Fatal("explicit disposable Firebird fixture required")
	}
	if !strings.HasPrefix(raw, "firebird://") {
		raw = "firebird://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.User == nil || net.ParseIP(u.Hostname()) == nil || !net.ParseIP(u.Hostname()).IsLoopback() || u.Port() == "" || u.Fragment != "" {
		t.Fatal("native Firebird tests require an authenticated numeric loopback fixture URL")
	}
	q := u.Query()
	q.Set("charset", "UTF8")
	q.Set("wire_crypt", "required")
	q.Set("auth_plugin_list", "Srp256,Srp")
	u.RawQuery = q.Encode()
	f := &fbNativeFixture{dsn: u.String(), user: u.User.Username()}
	f.db, err = sql.Open("firebirdsql", f.dsn)
	if err != nil {
		t.Fatal("open externally provisioned native database")
	}
	f.db.SetMaxOpenConns(4)
	f.db.SetMaxIdleConns(2)
	t.Cleanup(func() { f.cleanup(t) })
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	tx, err := f.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted, ReadOnly: true})
	if err != nil {
		t.Fatal("external database identity transaction")
	}
	defer func() { _ = tx.Rollback() }()
	var version string
	if err := tx.QueryRowContext(ctx, "SELECT RDB$GET_CONTEXT('SYSTEM','DB_GUID'),RDB$GET_CONTEXT('SYSTEM','DB_FILE_ID'),RDB$GET_CONTEXT('SYSTEM','DB_NAME'),RDB$GET_CONTEXT('SYSTEM','ENGINE_VERSION') FROM RDB$DATABASE").Scan(&f.guid, &f.fileID, &f.path, &version); err != nil || len(f.guid) != 38 || len(f.fileID) != 32 || f.path == "" || !strings.HasPrefix(version, "5.0.") {
		t.Fatal("cannot certify external Firebird5 physical target")
	}
	if err := tx.Commit(); err != nil {
		t.Fatal("external database identity transaction did not complete")
	}
	key := sha256.Sum256([]byte(f.guid + "\x00" + f.fileID))
	lock := filepath.Join(os.TempDir(), fmt.Sprintf("gomigrate-firebird-%x.lock", key[:16]))
	for {
		err = os.Mkdir(lock, 0700)
		if err == nil {
			break
		}
		if !errors.Is(err, os.ErrExist) {
			t.Fatal("cannot acquire private Firebird test ownership")
		}
		select {
		case <-ctx.Done():
			t.Fatal("externally provisioned Firebird database remains in use; no stale takeover")
		case <-time.After(50 * time.Millisecond):
		}
	}
	handle, err := os.Open(lock)
	if err != nil {
		t.Fatal("open native ownership identity")
	}
	lockInfo, statErr := handle.Stat()
	closeErr := handle.Close()
	if statErr != nil || closeErr != nil {
		t.Fatal("capture stable native ownership identity")
	}
	t.Cleanup(func() {
		f.cleanup(t)
		info, err := os.Lstat(lock)
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || !os.SameFile(info, lockInfo) {
			t.Error("refuse replaced native ownership lock")
			return
		}
		if err := os.Remove(lock); err != nil {
			t.Error("remove exclusive Firebird test lock")
		}
	})
	tx, err = f.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted, ReadOnly: true})
	if err != nil {
		t.Fatal("empty database preflight")
	}
	defer func() { _ = tx.Rollback() }()
	var count int
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM RDB$RELATIONS WHERE COALESCE(RDB$SYSTEM_FLAG,0)=0").Scan(&count); err != nil || count != 0 {
		t.Fatal("external disposable Firebird database has preexisting objects; refusing mutation")
	}
	if err := tx.Commit(); err != nil {
		t.Fatal("empty database preflight did not complete")
	}
	f.owned = true
	t.Logf("project=go-migrate owner=%s externally provisioned database=%s lock=%s; cleanup=verified test-table DROP,pool close,lock removal; database lifecycle belongs to external fixture", t.Name(), f.path, lock)
	f.catalog, err = native.ParseCatalog(fstest.MapFS{
		"1_events.up.sql":   {Data: []byte(`CREATE TABLE "NativeEvents" ("Id" INTEGER PRIMARY KEY,"Flag" BOOLEAN,"Born" DATE)`)},
		"1_events.down.sql": {Data: []byte(`DROP TABLE "NativeEvents"`)},
	})
	if err != nil {
		t.Fatal("compile native integration catalog")
	}
	return f
}
func (f *fbNativeFixture) cleanup(t *testing.T) {
	t.Helper()
	if f.db == nil {
		return
	}
	defer func() {
		if err := f.db.Close(); err != nil {
			t.Error("close owned native Firebird pool")
		}
		f.db = nil
	}()
	if !f.owned {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	tx, err := f.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		t.Error("cleanup cannot open independent transaction")
		return
	}
	defer func() { _ = tx.Rollback() }()
	var guid, fileID string
	if err := tx.QueryRowContext(ctx, "SELECT RDB$GET_CONTEXT('SYSTEM','DB_GUID'),RDB$GET_CONTEXT('SYSTEM','DB_FILE_ID') FROM RDB$DATABASE").Scan(&guid, &fileID); err != nil || guid != f.guid || fileID != f.fileID {
		t.Error("cleanup refuses changed physical database identity")
		return
	}
	rows, err := tx.QueryContext(ctx, "SELECT TRIM(RDB$RELATION_NAME),TRIM(RDB$OWNER_NAME),COALESCE(RDB$RELATION_TYPE,0) FROM RDB$RELATIONS WHERE COALESCE(RDB$SYSTEM_FLAG,0)=0")
	if err != nil {
		t.Error("cleanup cannot inventory private database")
		return
	}
	names := make(map[string]bool)
	valid := true
	for rows.Next() {
		var name, owner string
		var kind int
		if err := rows.Scan(&name, &owner, &kind); err != nil {
			valid = false
			break
		}
		valid = valid && kind == 0 && strings.EqualFold(owner, f.user) && (name == fbNativeTable || name == "GOMIGRATE_FB_CONTROL" || name == "GOMIGRATE_FB_HISTORY")
		names[name] = true
	}
	rowsErr, closeErr := rows.Err(), rows.Close()
	if !valid || rowsErr != nil || closeErr != nil {
		t.Error("cleanup refuses foreign or incomplete table inventory")
		return
	}
	for _, name := range []string{fbNativeTable, "GOMIGRATE_FB_HISTORY", "GOMIGRATE_FB_CONTROL"} {
		if names[name] {
			if _, err := tx.ExecContext(ctx, `DROP TABLE "`+name+`"`); err != nil {
				t.Error("cleanup cannot drop verified owned table")
				return
			}
		}
	}
	if err := tx.Commit(); err != nil {
		t.Error("cleanup table transaction failed")
		return
	}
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
