// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cockroachdb

import (
	"database/sql"
	"errors"
	"io"
	"testing"
	"testing/fstest"

	migrate "github.com/go-gen-ecosystem/go-migrate"
)

// Drive the public methods through database/sql and the production journal.
// This check also runs when the native CockroachDB fixture is unavailable.
func initializedTestRunner(t *testing.T, db *sql.DB) *Runner {
	t.Helper()
	catalog, err := ParseCatalog(fstest.MapFS{
		"1_events.up.sql":   {Data: []byte("CREATE TABLE events (id UUID PRIMARY KEY)")},
		"1_events.down.sql": {Data: []byte("DROP TABLE events")},
	})
	if err != nil {
		t.Fatal(err)
	}
	runner, err := NewRunner(db, "public", catalog)
	if err != nil {
		t.Fatal(err)
	}
	if err := runner.Initialize(t.Context()); err != nil {
		t.Fatal(err)
	}
	return runner
}

func TestRunnerOnlyDispatchesTheReviewedStep(t *testing.T) {
	db, _ := storageFixtureDB(t)
	runner := initializedTestRunner(t, db)
	ctx := t.Context()
	up, err := runner.Plan(ctx, migrate.Up)
	if err != nil || up.Version != "1" {
		t.Fatalf("initial plan = %+v, %v", up, err)
	}
	if _, err := runner.Execute(ctx, migrate.Down, up.ID); !errors.Is(err, migrate.ErrNotEnoughApplied) {
		t.Fatalf("Down on empty history = %v", err)
	}
	applied, err := runner.Execute(ctx, migrate.Up, up.ID)
	if err != nil || applied != up {
		t.Fatalf("apply = %+v, %v", applied, err)
	}
	if pending, err := runner.InspectClaim(ctx); err != nil || pending != nil {
		t.Fatalf("outstanding claim after apply = %+v, %v", pending, err)
	}
	if _, err := runner.Execute(ctx, migrate.Up, up.ID); !errors.Is(err, migrate.ErrPlanChanged) {
		t.Fatalf("replayed apply = %v", err)
	}
	down, err := runner.Plan(ctx, migrate.Down)
	if err != nil || down.Version != up.Version || down.ID == up.ID {
		t.Fatalf("rollback plan = %+v, %v", down, err)
	}
	if _, err := runner.Execute(ctx, migrate.Down, up.ID); !errors.Is(err, migrate.ErrPlanChanged) {
		t.Fatalf("apply approval used for rollback = %v", err)
	}
	if _, err := runner.Execute(ctx, migrate.Down, down.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := runner.Execute(ctx, migrate.Down, down.ID); !errors.Is(err, migrate.ErrPlanChanged) || !errors.Is(err, migrate.ErrNotEnoughApplied) {
		t.Fatalf("replayed completed rollback = %v", err)
	}
	if _, err := runner.Plan(ctx, migrate.Down); !errors.Is(err, migrate.ErrNotEnoughApplied) || errors.Is(err, migrate.ErrPlanChanged) {
		t.Fatalf("plain rollback preview on empty history = %v", err)
	}
	again, err := runner.Plan(ctx, migrate.Up)
	if err != nil || again.Version != up.Version || again.ID == up.ID {
		t.Fatalf("recreated initial state reused an approval: %+v, %v", again, err)
	}
}

func TestRunnerRecoversLostDispatchReceiptWithoutReplayingDDL(t *testing.T) {
	db, f := storageFixtureDB(t)
	runner := initializedTestRunner(t, db)
	ctx := t.Context()
	up, err := runner.Plan(ctx, migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	// The first commit reserves the plan. The next one commits its DDL and
	// witness on the server, but reports EOF to the caller.
	f.failCommitAt = f.commits + 2
	f.commitErr, f.commitApply = io.EOF, true
	_, err = runner.Execute(ctx, migrate.Up, up.ID)
	if !errors.Is(err, migrate.ErrDirty) || !errors.Is(err, migrate.ErrCommitOutcomeUnknown) {
		t.Fatalf("lost receipt = %v", err)
	}
	operator, err := NewRunner(db, "public", nil)
	if err != nil {
		t.Fatal(err)
	}
	claim, err := operator.InspectClaim(ctx)
	if err != nil || claim == nil || !claim.CanResume || claim.CanCancel {
		t.Fatalf("committed claim = %+v, %v", claim, err)
	}
	if err := operator.Resume(ctx, claim.Token); err != nil {
		t.Fatal(err)
	}
	if err := operator.Resume(ctx, claim.Token); err != nil {
		t.Fatalf("retry after recovery = %v", err)
	}
	if next, err := runner.Plan(ctx, migrate.Up); err != nil || next.Version != "" {
		t.Fatalf("plan after recovery = %+v, %v", next, err)
	}
	dispatched := 0
	for _, statement := range f.execs {
		if statement == up.SQL {
			dispatched++
		}
	}
	if dispatched != 1 {
		t.Fatalf("application DDL dispatched %d times", dispatched)
	}
}
