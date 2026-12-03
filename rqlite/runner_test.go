// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package rqlite_test

import (
	"database/sql"
	"errors"
	"strings"
	"testing"
	"testing/fstest"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/rqlite"
)

func runnerCatalog(t *testing.T) *rqlite.Catalog {
	t.Helper()
	catalog, err := rqlite.ParseCatalog(fstest.MapFS{
		"1_events.up.sql":   &fstest.MapFile{Data: []byte(`CREATE TABLE events (id INTEGER PRIMARY KEY, message TEXT)`)},
		"1_events.down.sql": &fstest.MapFile{Data: []byte(`DROP TABLE events`)},
	})
	if err != nil {
		t.Fatal(err)
	}
	return catalog
}

func attachRunner(t *testing.T, c *rqlite.Client, target rqlite.Target, marked bool) *rqlite.Runner {
	t.Helper()
	r, err := rqlite.NewRunner(c, target, runnerCatalog(t), rqlite.RunnerOptions{MarkedOwnership: marked})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func runnerFixture(t *testing.T, marked bool) (*targetWire, *rqlite.Client, *rqlite.Runner) {
	t.Helper()
	w := newTargetWire(t)
	c := w.client("https://stage.invalid")
	if _, err := c.Enroll(t.Context(), targetForTest()); err != nil {
		t.Fatal(err)
	}
	r := attachRunner(t, c, targetForTest(), marked)
	if err := r.Initialize(t.Context()); err != nil {
		t.Fatal(err)
	}
	return w, c, r
}

func runnerPlan(t *testing.T, r *rqlite.Runner, dir migrate.Direction) rqlite.Plan {
	t.Helper()
	p, err := r.Plan(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.ID) != 64 || p.Version != "1" || p.Table != "events" || p.Direction != dir || len(p.JournalEpoch) != 64 || p.Binding.Target != targetForTest() {
		t.Fatalf("incomplete reviewed plan: %+v", p)
	}
	return p
}

func runnerCount(t *testing.T, w *targetWire, query string) int64 {
	t.Helper()
	var count int64
	if err := w.db.QueryRowContext(t.Context(), query).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func runnerSQL(t *testing.T, w *targetWire, query string) {
	t.Helper()
	if _, err := w.db.ExecContext(t.Context(), query); err != nil {
		t.Fatal(err)
	}
}

func TestRunnerPreservesDefaultDDLAndCommitsReceipt(t *testing.T) {
	w, c, r := runnerFixture(t, false)
	before := w.snapshot()
	if err := r.Initialize(t.Context()); err != nil || w.snapshot() != before {
		t.Fatalf("bootstrap is not idempotent: %v", err)
	}
	p := runnerPlan(t, r, migrate.Up)
	if p.Marker != "" || strings.Contains(p.SQL, "CHECK") {
		t.Fatalf("default CREATE acquired an ownership marker: %s", p.SQL)
	}
	if w.snapshot() != before {
		t.Fatal("Plan mutated coordinator")
	}
	if _, err := r.Execute(t.Context(), migrate.Up, strings.Repeat("0", 64)); err == nil || w.snapshot() != before {
		t.Fatalf("unapproved execution mutated state: %v", err)
	}
	foreign := targetForTest()
	foreign.RestoreGeneration = strings.Repeat("b", 64)
	if _, err := attachRunner(t, c, foreign, false).Execute(t.Context(), migrate.Up, p.ID); err == nil || w.snapshot() != before {
		t.Fatalf("wrong external generation authorized apply: %v", err)
	}
	foreign = targetForTest()
	foreign.DeploymentID = "stage-b"
	if _, err := attachRunner(t, c, foreign, false).Execute(t.Context(), migrate.Up, p.ID); err == nil || w.snapshot() != before {
		t.Fatalf("wrong deployment authorized apply: %v", err)
	}
	if _, err := r.Receipt(t.Context(), p.ID); err == nil {
		t.Fatal("absent receipt certified a commit")
	}
	applied, err := r.Execute(t.Context(), migrate.Up, p.ID)
	if err != nil || applied.ID != p.ID {
		t.Fatalf("approved apply: %+v %v", applied, err)
	}
	if runnerCount(t, w, `SELECT count(*) FROM main.sqlite_schema WHERE type='table' AND name='events'`) != 1 || runnerCount(t, w, `SELECT count(*) FROM main.gomigrate_events`) != 1 {
		t.Fatal("DDL and committed migration history disagree")
	}
	receipt, err := r.Receipt(t.Context(), p.ID)
	if err != nil || receipt.PlanID != p.ID || receipt.Version != p.Version || receipt.Direction != migrate.Up || receipt.Binding != p.Binding || receipt.JournalEpoch != p.JournalEpoch {
		t.Fatalf("positive commit receipt lost approved context: %+v %v", receipt, err)
	}
	if _, err := r.Plan(t.Context(), migrate.Down); !errors.Is(err, migrate.ErrIrreversible) {
		t.Fatalf("unmarked table became automatically reversible: %v", err)
	}
	if _, err := attachRunner(t, c, targetForTest(), true).Plan(t.Context(), migrate.Down); !errors.Is(err, migrate.ErrIrreversible) {
		t.Fatalf("changing current ownership mode retroactively marked installation: %v", err)
	}
	if err := r.Validate(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Status(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestRunnerRollsBackDDLAndHistoryOnLateSQLError(t *testing.T) {
	w, _, r := runnerFixture(t, false)
	p := runnerPlan(t, r, migrate.Up)
	before := w.snapshot()
	w.afterExecute = func(tx *sql.Tx) error {
		var tables, events int64
		if err := tx.QueryRowContext(t.Context(), `SELECT count(*) FROM main.sqlite_schema WHERE type='table' AND name='events'`).Scan(&tables); err != nil {
			t.Fatal(err)
		}
		if err := tx.QueryRowContext(t.Context(), `SELECT count(*) FROM main.gomigrate_events`).Scan(&events); err != nil {
			t.Fatal(err)
		}
		if tables != 1 || events != 1 {
			t.Fatalf("production composition did not put DDL and history in this transaction: tables=%d events=%d", tables, events)
		}
		// Simulate a final SQL failure only after the real composed effects exist.
		_, err := tx.ExecContext(t.Context(), `SELECT abs(-9223372036854775808)`)
		return err
	}
	if _, err := r.Execute(t.Context(), migrate.Up, p.ID); err == nil {
		t.Fatal("late SQL error reported success")
	}
	if w.afterExecute != nil {
		t.Fatal("late error proof never reached execution batch")
	}
	if w.snapshot() != before {
		t.Fatal("late SQL failure committed DDL, journal revision or history")
	}
	if _, err := r.Receipt(t.Context(), p.ID); err == nil {
		t.Fatal("rolled-back transaction acquired a positive receipt")
	}
}

func TestRunnerFencesGenerationAndCompetingApprovalInsideBatch(t *testing.T) {
	for _, race := range []string{"restore generation", "competing apply"} {
		t.Run(race, func(t *testing.T) {
			w, c, r := runnerFixture(t, false)
			p := runnerPlan(t, r, migrate.Up)
			w.beforeExecute = func() {
				if race == "restore generation" {
					next := p.Binding.Target
					next.RestoreGeneration = strings.Repeat("e", 64)
					if _, err := c.Rebind(t.Context(), p.Binding, next); err != nil {
						t.Fatal(err)
					}
				} else if _, err := attachRunner(t, c, targetForTest(), false).Execute(t.Context(), migrate.Up, p.ID); err != nil {
					t.Fatalf("competing real execution: %v", err)
				}
			}
			if _, err := r.Execute(t.Context(), migrate.Up, p.ID); err == nil {
				t.Fatal("stale in-flight execution succeeded")
			}
			want := int64(0)
			if race == "competing apply" {
				want = 1
			}
			if runnerCount(t, w, `SELECT count(*) FROM main.sqlite_schema WHERE type='table' AND name='events'`) != want || runnerCount(t, w, `SELECT count(*) FROM main.gomigrate_events`) != want {
				t.Fatal("fence loser dispatched DDL or duplicated history")
			}
		})
	}
}

func TestRunnerLostApplyReplyHasPositiveReceiptWithoutRetry(t *testing.T) {
	w, _, r := runnerFixture(t, false)
	p := runnerPlan(t, r, migrate.Up)
	w.loseReply = true
	writes := w.writes
	if _, err := r.Execute(t.Context(), migrate.Up, p.ID); !errors.Is(err, migrate.ErrCommitOutcomeUnknown) {
		t.Fatalf("lost apply acknowledgment certified outcome: %v", err)
	}
	if w.writes != writes+1 {
		t.Fatal("ambiguous apply was automatically resubmitted")
	}
	receipt, err := r.Receipt(t.Context(), p.ID)
	if err != nil || receipt.PlanID != p.ID || receipt.JournalEpoch != p.JournalEpoch {
		t.Fatalf("committed lost reply has no positive receipt: %+v %v", receipt, err)
	}
	before := w.snapshot()
	_, _ = r.Execute(t.Context(), migrate.Up, p.ID)
	if w.snapshot() != before || runnerCount(t, w, `SELECT count(*) FROM main.gomigrate_events`) != 1 {
		t.Fatal("explicit stale retry duplicated commit")
	}
}

func TestRunnerMarkedRollbackAndAuthoredReplacementSurvival(t *testing.T) {
	for _, replace := range []bool{false, true} {
		t.Run(map[bool]string{false: "owned rollback", true: "authored replacement"}[replace], func(t *testing.T) {
			w, _, r := runnerFixture(t, true)
			up := runnerPlan(t, r, migrate.Up)
			if up.Marker == "" || !strings.Contains(up.SQL, up.Marker) {
				t.Fatal("explicit marked mode omitted reviewable marker SQL")
			}
			if _, err := r.Execute(t.Context(), migrate.Up, up.ID); err != nil {
				t.Fatal(err)
			}
			down := runnerPlan(t, r, migrate.Down)
			if replace {
				runnerSQL(t, w, `DROP TABLE main.events`)
				runnerSQL(t, w, `CREATE TABLE main.events (id INTEGER NOT NULL PRIMARY KEY, message TEXT)`)
				runnerSQL(t, w, `INSERT INTO main.events VALUES(7,'replacement survives')`)
				before := w.snapshot()
				if _, err := r.Execute(t.Context(), migrate.Down, down.ID); err == nil || w.snapshot() != before {
					t.Fatalf("old approval dropped or adopted authored replacement: %v", err)
				}
				if runnerCount(t, w, `SELECT count(*) FROM main.events WHERE id=7`) != 1 {
					t.Fatal("unowned replacement data lost")
				}
			} else {
				if _, err := r.Execute(t.Context(), migrate.Down, down.ID); err != nil {
					t.Fatal(err)
				}
				if runnerCount(t, w, `SELECT count(*) FROM main.sqlite_schema WHERE name='events'`) != 0 || runnerCount(t, w, `SELECT count(*) FROM main.gomigrate_events`) != 2 {
					t.Fatal("approved DROP and immutable history disagree")
				}
				if receipt, err := r.Receipt(t.Context(), down.ID); err != nil || receipt.Direction != migrate.Down {
					t.Fatalf("rollback receipt: %+v %v", receipt, err)
				}
			}
		})
	}
}

func TestRunnerDropRefusesExternalSchemaAndTEMPObjects(t *testing.T) {
	for _, hazard := range []string{"index", "trigger", "inbound foreign key", "late TEMP trigger"} {
		t.Run(hazard, func(t *testing.T) {
			w, _, r := runnerFixture(t, true)
			up := runnerPlan(t, r, migrate.Up)
			if _, err := r.Execute(t.Context(), migrate.Up, up.ID); err != nil {
				t.Fatal(err)
			}
			runnerSQL(t, w, `INSERT INTO main.events VALUES(7,'keep')`)
			down := runnerPlan(t, r, migrate.Down)
			setup := func() {
				switch hazard {
				case "index":
					runnerSQL(t, w, `CREATE INDEX events_message ON events(message)`)
				case "trigger":
					runnerSQL(t, w, `CREATE TRIGGER events_external AFTER INSERT ON events BEGIN SELECT 1; END`)
				case "inbound foreign key":
					runnerSQL(t, w, `PRAGMA foreign_keys=ON`)
					runnerSQL(t, w, `CREATE TABLE child (id INTEGER PRIMARY KEY,parent INTEGER REFERENCES events(id) ON DELETE CASCADE)`)
					runnerSQL(t, w, `INSERT INTO child VALUES(1,7)`)
				case "late TEMP trigger":
					runnerSQL(t, w, `CREATE TEMP TRIGGER events_external AFTER INSERT ON main.events BEGIN SELECT 1; END`)
				}
			}
			if hazard == "late TEMP trigger" {
				w.beforeExecute = setup
			} else {
				setup()
			}
			before := w.snapshot()
			if _, err := r.Execute(t.Context(), migrate.Down, down.ID); err == nil {
				t.Fatal("external schema authorized automatic DROP")
			}
			if w.snapshot() != before || runnerCount(t, w, `SELECT count(*) FROM main.events WHERE id=7`) != 1 {
				t.Fatal("refused DROP changed table or history")
			}
			if hazard == "inbound foreign key" && runnerCount(t, w, `SELECT count(*) FROM main.child`) != 1 {
				t.Fatal("DROP caused external cascade")
			}
		})
	}
}

func TestRunnerMissingJournalCannotBeBootstrappedOverOldApproval(t *testing.T) {
	w, c, r := runnerFixture(t, false)
	p := runnerPlan(t, r, migrate.Up)
	runnerSQL(t, w, `DROP TABLE main.gomigrate_events`)
	before := w.snapshot()
	fresh := attachRunner(t, c, targetForTest(), false)
	if err := fresh.Initialize(t.Context()); err == nil || w.snapshot() != before {
		t.Fatalf("missing prior journal was silently reinitialized: %v", err)
	}
	if _, err := fresh.Execute(t.Context(), migrate.Up, p.ID); err == nil || w.snapshot() != before {
		t.Fatalf("old review survived lost journal identity: %v", err)
	}
}

func TestRunnerReplacedJournalEpochInvalidatesOldApproval(t *testing.T) {
	w, _, r := runnerFixture(t, false)
	p := runnerPlan(t, r, migrate.Up)
	if _, err := w.db.ExecContext(t.Context(), `UPDATE main.gomigrate_target SET journal_epoch=?`, strings.Repeat("f", 64)); err != nil {
		t.Fatal(err)
	}
	before := w.snapshot()
	if _, err := r.Execute(t.Context(), migrate.Up, p.ID); err == nil || w.snapshot() != before {
		t.Fatalf("replaced journal epoch accepted prior approval: %v", err)
	}
	if runnerCount(t, w, `SELECT count(*) FROM main.sqlite_schema WHERE name='events'`) != 0 {
		t.Fatal("lost journal identity dispatched application DDL")
	}
}
