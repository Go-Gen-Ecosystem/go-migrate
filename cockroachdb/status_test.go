// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cockroachdb

import (
	"errors"
	"io"
	"testing"
	"testing/fstest"

	migrate "github.com/go-gen-ecosystem/go-migrate"
)

func TestStatusReportsDurableProgressThroughRecovery(t *testing.T) {
	db, f := storageFixtureDB(t)
	r := initializedTestRunner(t, db)
	ctx := t.Context()
	check := func(current string, dirty bool, pending int, state migrate.State) {
		t.Helper()
		rev := f.state.revision
		got, err := r.Status(ctx)
		if err != nil || got.Dirty != dirty || got.Current != current || got.Pending != pending || len(got.Migrations) != 1 ||
			got.Migrations[0].Version != "1" || got.Migrations[0].State != state || f.state.revision != rev {
			t.Fatalf("status = %+v, revision %d -> %d, err %v", got, rev, f.state.revision, err)
		}
	}
	check("", false, 1, migrate.StatePending)
	up, err := r.Plan(ctx, migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	f.commitErr, f.failCommitAt, f.commitApply = io.EOF, f.commits+2, true
	if _, err := r.Execute(ctx, migrate.Up, up.ID); !errors.Is(err, migrate.ErrDirty) {
		t.Fatalf("dispatch error = %v", err)
	}
	check("", true, 0, migrate.StateFailed)
	claim, err := r.InspectClaim(ctx)
	if err != nil || claim == nil {
		t.Fatalf("claim = %+v, %v", claim, err)
	}
	if err := r.Resume(ctx, claim.Token); err != nil {
		t.Fatal(err)
	}
	check("1", false, 0, migrate.StateApplied)
	replacement, err := ParseCatalog(fstest.MapFS{
		"1_events.up.sql": {Data: []byte("CREATE TABLE events (id INT8 PRIMARY KEY)")},
	})
	if err != nil {
		t.Fatal(err)
	}
	changed, err := NewRunner(db, "public", replacement)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := changed.Status(ctx); !errors.Is(err, migrate.ErrChecksumMismatch) {
		t.Fatalf("modified SQL status = %v", err)
	}
	down, err := r.Plan(ctx, migrate.Down)
	if err != nil {
		t.Fatal(err)
	}
	f.failCommitAt = f.commits + 2
	if _, err := r.Execute(ctx, migrate.Down, down.ID); !errors.Is(err, migrate.ErrDirty) {
		t.Fatalf("rollback error = %v", err)
	}
	check("1", true, 0, migrate.StateFailed)
}

func TestValidateChecksOlderAppliedTables(t *testing.T) {
	db, f := storageFixtureDB(t)
	runner := initializedTestRunner(t, db)
	runner.catalog = plannerTestCatalog(t)
	ctx := t.Context()
	for range 2 {
		up, err := runner.Plan(ctx, migrate.Up)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := runner.Execute(ctx, migrate.Up, up.ID); err != nil {
			t.Fatal(err)
		}
	}
	if err := runner.Validate(ctx); err != nil {
		t.Fatal(err)
	}
	before := f.state.revision
	replaced := f.state.objects["first_table"]
	replaced.oid++
	f.state.objects["first_table"] = replaced
	if err := runner.Validate(ctx); !errors.Is(err, migrate.ErrPlanChanged) || f.state.revision != before {
		t.Fatalf("validation after an older table was replaced = %v, revision %d", err, f.state.revision)
	}
}
