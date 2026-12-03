// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package migrate

// Regression tests for the second independent review: each reproduces a
// finding that was proven with a probe before the fix.

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/fstest"
)

func TestMarkRanRollbackKeepsPreexistingObject(t *testing.T) {
	ctx := context.Background()
	db := openDB(t)
	if _, err := db.Exec("CREATE TABLE legacy (id INTEGER)"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO legacy VALUES (42)"); err != nil {
		t.Fatal(err)
	}
	const legacy = "-- +migrate Precondition onFail=MARK_RAN expect=0 SELECT COUNT(*) FROM sqlite_master WHERE name = 'legacy'\n" +
		"-- +migrate Up\nCREATE TABLE legacy (id INTEGER);\n-- +migrate Down\n"
	m := newM(t, db, files("1_legacy.sql", legacy+"DROP TABLE legacy;"))
	res, err := m.Up(ctx)
	if err != nil || !res.Applied[0].MarkedRan {
		t.Fatalf("Up = %+v, %v", res, err)
	}
	if st, _ := m.Status(ctx); st.Migrations[0].State != StateMarkedRan {
		t.Fatalf("state = %s, want %s", st.Migrations[0].State, StateMarkedRan)
	}
	edited := strings.Replace(legacy, "id INTEGER", "id INTEGER NOT NULL", 1)
	m = newM(t, db, files("1_legacy.sql", edited+"DROP TABLE legacy;"))
	if rr, err := m.Repair(ctx, RepairTarget{Migration: "1", Action: RepairAcceptChecksum}); err != nil || len(rr.Realigned) != 1 {
		t.Fatalf("Repair marked migration = %+v, %v", rr, err)
	}
	rollback, err := m.PlanDown(ctx, DownTarget{})
	if err != nil || len(rollback) != 1 || len(m.Statements(rollback[0], Down)) != 0 {
		t.Fatalf("adopted rollback preview = %+v, %v", rollback, err)
	}
	id := m.PlanID(Down, rollback)
	if id == m.PlanID(Down, m.Migrations()) {
		t.Fatal("history-only and SQL rollback approvals must differ")
	}
	res, err = m.Down(ctx, DownTarget{}, ExpectPlan(id))
	if err != nil || !res.Applied[0].MarkedRan {
		t.Fatalf("Down = %+v, %v", res, err)
	}
	var n int
	if err := db.QueryRow("SELECT COUNT(*) FROM legacy").Scan(&n); err != nil || n != 1 {
		t.Fatalf("rolling back a MARK_RAN migration must not run its Down SQL: rows=%d err=%v", n, err)
	}
	if st, _ := m.Status(ctx); st.Pending != 1 {
		t.Fatalf("the migration must be pending again: %+v", st)
	}
	// Redo of a marked migration re-evaluates the precondition instead of running Up.
	if _, err := m.Up(ctx); err != nil {
		t.Fatal(err)
	}
	if res, err := m.Redo(ctx); err != nil || !res.Applied[0].MarkedRan {
		t.Fatalf("Redo = %+v, %v", res, err)
	}
}

func TestMarkedResultReportsOnlyPersistedHistory(t *testing.T) {
	ctx, db := t.Context(), openDB(t)
	fsys := files("1_base.sql", "CREATE TABLE base (id INTEGER);")
	if _, err := newM(t, db, fsys).Up(ctx); err != nil {
		t.Fatal(err)
	}
	const adopted = "-- +migrate Precondition onFail=MARK_RAN expect=0 SELECT 1\nCREATE TABLE unused (id INTEGER);"
	for _, file := range []string{"2_second.sql", "3_third.sql"} {
		fsys[file] = &fstest.MapFile{Data: []byte(adopted)}
	}
	m := newM(t, db, fsys)
	exec := func(query string) {
		t.Helper()
		if _, err := db.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	assertPartial := func(res *Result, err error, want string) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), "refused") || len(res.Applied) != 1 ||
			res.Applied[0].Version != want || !res.Applied[0].MarkedRan {
			t.Fatalf("partial result = %+v, %v; want only version %s", res, err, want)
		}
		var rows string
		if err := db.QueryRow("SELECT group_concat(version, ',') FROM (SELECT version FROM gomigrate_history ORDER BY installed_rank)").Scan(&rows); err != nil || rows != "1,2" {
			t.Fatalf("persisted versions = %q, %v; want 1,2", rows, err)
		}
	}
	exec("CREATE TRIGGER refuse_mark BEFORE INSERT ON gomigrate_history WHEN NEW.version='3' BEGIN SELECT RAISE(ABORT,'refused'); END")
	res, err := m.Up(ctx)
	assertPartial(res, err, "2")
	exec("DROP TRIGGER refuse_mark")
	if _, err := m.Up(ctx); err != nil {
		t.Fatal(err)
	}
	exec("CREATE TRIGGER refuse_forget BEFORE DELETE ON gomigrate_history WHEN OLD.version='2' BEGIN SELECT RAISE(ABORT,'refused'); END")
	res, err = m.Down(ctx, DownTarget{Steps: 2})
	assertPartial(res, err, "3")
}

func TestMarkedRepeatableRetainsIdentityAcrossRollbackAndReapply(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		name := "fresh"
		if legacy {
			name = "legacy-history"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			db := openDB(t)
			fsys := files(
				"1_base.sql", "CREATE TABLE base (id INTEGER);",
				"2_latest.sql", "-- +migrate Up\nCREATE TABLE latest (id INTEGER);\n-- +migrate Down\nDROP TABLE latest;",
			)
			const repeatable = "-- +migrate Precondition onFail=MARK_RAN expect=1 SELECT COUNT(*) FROM sqlite_master WHERE name = 'gate'\n" +
				"DROP VIEW IF EXISTS v;\nCREATE VIEW v AS SELECT id FROM base;"
			if legacy {
				if _, err := newM(t, db, fsys).Up(ctx); err != nil {
					t.Fatal(err)
				}
			}
			fsys["R__view.sql"] = &fstest.MapFile{Data: []byte(repeatable)}
			m := newM(t, db, fsys)
			if legacy {
				plan, err := m.Plan(ctx, "")
				if err != nil || len(plan) != 1 {
					t.Fatalf("legacy fixture plan = %+v, %v", plan, err)
				}
				// This is the representation written before repeatable MARK_RAN
				// identity was recovered from the R: key. It must remain readable.
				if _, err := db.Exec("INSERT INTO gomigrate_history (installed_rank, version, description, kind, script, checksum, installed_by, installed_on, execution_ms, success) SELECT 3, 'R:view', 'view', 'marked', 'R__view.sql', ?, installed_by, installed_on, 0, 1 FROM gomigrate_history WHERE version = '2'", plan[0].Checksum); err != nil {
					t.Fatal(err)
				}
			} else {
				res, err := m.Up(ctx)
				if err != nil || len(res.Applied) != 3 || !res.Applied[2].MarkedRan || !res.Applied[2].Repeatable {
					t.Fatalf("initial Up = %+v, %v", res, err)
				}
			}
			assertStatus := func(current string, pending int, state State) {
				t.Helper()
				st, err := newM(t, db, fsys).Status(ctx)
				if err != nil || st.Current != current || st.Pending != pending || st.Dirty || len(st.Migrations) != 3 || st.Migrations[2].State != state || !st.Migrations[2].Repeatable {
					t.Fatalf("Status = %+v, %v; want current=%q pending=%d repeatable=%s", st, err, current, pending, state)
				}
			}
			assertHistory := func(wantKind string, emptyChecksum bool) {
				t.Helper()
				var kind, checksum string
				var rank, count int
				var success bool
				if err := db.QueryRow("SELECT kind, checksum, installed_rank, success FROM gomigrate_history WHERE version = 'R:view'").Scan(&kind, &checksum, &rank, &success); err != nil {
					t.Fatal(err)
				}
				if err := db.QueryRow("SELECT COUNT(*) FROM gomigrate_history WHERE version = 'R:view'").Scan(&count); err != nil {
					t.Fatal(err)
				}
				if kind != wantKind || (checksum == "") != emptyChecksum || rank != 3 || !success || count != 1 {
					t.Fatalf("persisted repeatable: kind=%q checksum=%q rank=%d success=%v count=%d", kind, checksum, rank, success, count)
				}
			}
			assertStatus("2", 0, StateMarkedRan)
			assertHistory("marked", false)
			if err := m.Validate(ctx); err != nil {
				t.Fatalf("Validate marked repeatable: %v", err)
			}
			if res, err := m.Up(ctx); err != nil || len(res.Applied) != 0 {
				t.Fatalf("unchanged marked repeatable must be a no-op: %+v, %v", res, err)
			}
			plan, err := m.PlanDown(ctx, DownTarget{Steps: 1})
			if err != nil || len(plan) != 1 || plan[0].Version != "2" || plan[0].Repeatable {
				t.Fatalf("numeric rollback plan = %+v, %v", plan, err)
			}
			if res, err := m.Down(ctx, DownTarget{Steps: 1}); err != nil || len(res.Applied) != 1 || res.Applied[0].Version != "2" {
				t.Fatalf("numeric Down = %+v, %v", res, err)
			}
			if tableExists(t, db, "latest") || !tableExists(t, db, "base") {
				t.Fatal("rollback must remove only the latest numeric migration")
			}
			assertStatus("1", 2, StateOutdated)
			assertHistory("marked", true)
			if res, err := m.Up(ctx); err != nil || len(res.Applied) != 2 || !res.Applied[1].MarkedRan {
				t.Fatalf("re-mark after numeric rollback = %+v, %v", res, err)
			}
			assertStatus("2", 0, StateMarkedRan)
			assertHistory("marked", false)
			if _, err := db.Exec("CREATE TABLE gate (id INTEGER)"); err != nil {
				t.Fatal(err)
			}
			fsys["R__view.sql"] = &fstest.MapFile{Data: []byte(strings.Replace(repeatable, "SELECT id FROM base", "SELECT DISTINCT id FROM base", 1))}
			m = newM(t, db, fsys)
			assertStatus("2", 1, StateOutdated)
			if res, err := m.Up(ctx); err != nil || len(res.Applied) != 1 || res.Applied[0].MarkedRan || !res.Applied[0].Repeatable {
				t.Fatalf("reapply after precondition and checksum change = %+v, %v", res, err)
			}
			assertStatus("2", 0, StateApplied)
			assertHistory("repeatable", false)
			var rows int
			if err := db.QueryRow("SELECT COUNT(*) FROM v").Scan(&rows); err != nil || rows != 0 {
				t.Fatalf("repeatable SQL must have created the view: rows=%d err=%v", rows, err)
			}
		})
	}
}

func TestContinuePreconditionDoesNotBreakLaterRuns(t *testing.T) {
	ctx := context.Background()
	db := openDB(t)
	fsys := files(
		"1_maybe.sql", "-- +migrate Precondition onFail=CONTINUE expect=1 SELECT COUNT(*) FROM sqlite_master WHERE name = 'gate'\nCREATE TABLE maybe (id INTEGER);",
		"2_b.sql", "CREATE TABLE b (id INTEGER);",
	)
	res, err := newM(t, db, fsys).Up(ctx)
	if err != nil {
		t.Fatal(err)
	}
	eq(t, versions(res), []string{"2"})
	if _, err := newM(t, db, fsys).Up(ctx); err != nil {
		t.Fatalf("a CONTINUE-skipped migration must not become out_of_order: %v", err)
	}
	if _, err := db.Exec("CREATE TABLE gate (id INTEGER)"); err != nil {
		t.Fatal(err)
	}
	res, err = newM(t, db, fsys).Up(ctx)
	if err != nil {
		t.Fatal(err)
	}
	eq(t, versions(res), []string{"1"})
}

func TestRepairNeverRealignsRepeatables(t *testing.T) {
	ctx := context.Background()
	db := openDB(t)
	fsys := files("R__v.sql", "DROP VIEW IF EXISTS v;\nCREATE VIEW v AS SELECT 1 AS x;")
	if _, err := newM(t, db, fsys).Up(ctx); err != nil {
		t.Fatal(err)
	}
	fsys["R__v.sql"] = &fstest.MapFile{Data: []byte("DROP VIEW IF EXISTS v;\nCREATE VIEW v AS SELECT 2 AS x;")}
	m := newM(t, db, fsys)
	if rr, err := m.Repair(ctx, RepairTarget{Migration: "R:v", Action: RepairAcceptChecksum}); !errors.Is(err, ErrInvalidArgument) || len(rr.Realigned) != 0 {
		t.Fatalf("Repair = %+v, %v", rr, err)
	}
	if res, err := m.Up(ctx); err != nil || len(res.Applied) != 1 {
		t.Fatalf("the changed repeatable must still be applied: %+v, %v", res, err)
	}
}

func TestDownToTagUsesApplicationOrder(t *testing.T) {
	ctx := context.Background()
	db := openDB(t)
	two := "-- +migrate Up\nCREATE TABLE b (id INTEGER);\n-- +migrate Down\nDROP TABLE b;"
	three := "-- +migrate Up\nCREATE TABLE c (id INTEGER);\n-- +migrate Down\nDROP TABLE c;"
	if _, err := newM(t, db, files("1_a.sql", "CREATE TABLE a (id INTEGER);", "3_c.sql", three)).Up(ctx); err != nil {
		t.Fatal(err)
	}
	m := newM(t, db, files("1_a.sql", "CREATE TABLE a (id INTEGER);", "2_b.sql", two, "3_c.sql", three), WithAllowOutOfOrder(true))
	if _, err := m.Up(ctx); err != nil { // applies 2 after 3
		t.Fatal(err)
	}
	if err := m.Tag(ctx, "rel1"); err != nil { // tags 2, the latest applied
		t.Fatal(err)
	}
	plan, err := m.PlanDown(ctx, DownTarget{Tag: "rel1"})
	if err != nil || len(plan) != 0 {
		t.Fatalf("nothing was applied after the tag, plan = %v, %v", plan, err)
	}
}

func TestPlanSimulatesBaselineOnMigrate(t *testing.T) {
	ctx := context.Background()
	db := openDB(t)
	if _, err := db.Exec("CREATE TABLE a (id INTEGER)"); err != nil {
		t.Fatal(err)
	}
	fsys := files("1_a.sql", "CREATE TABLE a (id INTEGER);", "2_b.sql", "CREATE TABLE b (id INTEGER);", "3_c.sql", "CREATE TABLE c (id INTEGER);")
	m := newM(t, db, fsys, WithBaselineOnMigrate("2"))
	plan, err := m.Plan(ctx, "")
	if err != nil || len(plan) != 1 || plan[0].Version != "3" {
		t.Fatalf("the dry run must show what Up will really do: %v, %v", plan, err)
	}
	if _, err := New(db, "sqlite", WithBaselineOnMigrate("abc")); !errors.Is(err, ErrInvalidVersion) {
		t.Fatalf("an invalid baseline version must fail New: %v", err)
	}
}

func TestRunAlwaysIsNotPending(t *testing.T) {
	ctx := context.Background()
	db := openDB(t)
	fsys := files("1_t.sql", "CREATE TABLE hits (n INTEGER);", "R__touch.sql", "-- +migrate RunAlways\nINSERT INTO hits VALUES (1);")
	m := newM(t, db, fsys)
	if _, err := m.Up(ctx); err != nil {
		t.Fatal(err)
	}
	st, _ := m.Status(ctx)
	if st.Pending != 0 || st.Migrations[1].State != StateRunAlways {
		t.Fatalf("RunAlways must not count as pending: %+v", st)
	}
}

func TestDownRefusesDriftAndPartialRollbackInvalidates(t *testing.T) {
	ctx := context.Background()
	db := openDB(t)
	fsys := files(
		"1_a.sql", "-- +migrate Up\nCREATE TABLE a (id INTEGER);\n-- +migrate Down\nDROP TABLE nope;",
		"2_b.sql", "-- +migrate Up\nCREATE TABLE b (id INTEGER);\n-- +migrate Down\nDROP TABLE b;",
		"R__v.sql", "DROP VIEW IF EXISTS v;\nCREATE VIEW v AS SELECT id FROM a;",
	)
	if _, err := newM(t, db, fsys).Up(ctx); err != nil {
		t.Fatal(err)
	}
	// Down of 2 succeeds, down of 1 fails: repeatables must still be invalidated.
	res, err := newM(t, db, fsys).Down(ctx, DownTarget{Steps: 2})
	if err == nil || len(res.Applied) != 1 {
		t.Fatalf("Down = %+v, %v", res, err)
	}
	if st, _ := newM(t, db, fsys).Status(ctx); st.Migrations[2].State != StateOutdated {
		t.Fatalf("repeatable state after partial rollback = %s", st.Migrations[2].State)
	}
	fsys["1_a.sql"] = &fstest.MapFile{Data: []byte("-- +migrate Up\nCREATE TABLE a (id BIGINT);\n-- +migrate Down\nDROP TABLE a;")}
	if _, err := newM(t, db, fsys).Down(ctx, DownTarget{}); !errors.Is(err, ErrChecksumMismatch) {
		t.Fatalf("rolling back an edited migration must fail: %v", err)
	}
}

func TestPlanIDBindsApprovalToExecution(t *testing.T) {
	ctx := context.Background()
	db := openDB(t)
	fsys := files("1_a.sql", "CREATE TABLE a (id INTEGER);")
	m := newM(t, db, fsys)
	plan, err := m.Plan(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	id := m.PlanID(Up, plan)
	// The pending set changes after approval: the run must refuse.
	fsys["2_b.sql"] = &fstest.MapFile{Data: []byte("CREATE TABLE b (id INTEGER);")}
	if _, err := newM(t, db, fsys).Up(ctx, ExpectPlan(id)); !errors.Is(err, ErrPlanChanged) {
		t.Fatalf("Up with a stale plan = %v, want ErrPlanChanged", err)
	}
	if tableExists(t, db, "a") {
		t.Fatal("nothing may run when the plan changed")
	}
	if _, err := m.Up(ctx, ExpectPlan(id)); err != nil {
		t.Fatalf("Up with the approved plan: %v", err)
	}
	if _, err := m.Down(ctx, DownTarget{Steps: 1, To: "0"}); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("conflicting down selectors = %v", err)
	}
}
