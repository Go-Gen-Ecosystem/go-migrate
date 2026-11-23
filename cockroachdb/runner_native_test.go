// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cockroachdb_test

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/cockroachdb"
	"github.com/go-gen-ecosystem/go-migrate/internal/testfixture"
)

const runnerNativeTable = "RunnerEvents"

type runnerNativeFixture struct {
	db      *sql.DB
	schema  string
	catalog *cockroachdb.Catalog
}

func runnerNativeQuote(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

func runnerNativeOpen(t *testing.T) *runnerNativeFixture {
	t.Helper()
	db, _ := testfixture.Cockroach(t)
	var entropy [16]byte
	if _, err := rand.Read(entropy[:]); err != nil {
		t.Fatal("generate runner fixture owner")
	}
	owner := hex.EncodeToString(entropy[:])
	schema := "gm_crdb_runner_" + owner
	f := &runnerNativeFixture{db: db, schema: schema}
	t.Logf("project=go-migrate owner=%s run=%s resource=schema %s; termination=identity-checked teardown; unexpected objects retained", t.Name(), owner, schema)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	var existing int
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM pg_catalog.pg_namespace WHERE nspname=$1", schema).Scan(&existing); err != nil || existing != 0 {
		t.Fatal("runner fixture namespace is not proven absent")
	}
	var schemaID int64
	created, marked := false, false
	marker := runnerNativeQuote(schema) + `."fixture_owner"`
	t.Cleanup(func() {
		if !created {
			return
		}
		clean, stop := context.WithTimeout(context.Background(), 30*time.Second)
		defer stop()
		var actual int64
		if err := db.QueryRowContext(clean, "SELECT oid FROM pg_catalog.pg_namespace WHERE nspname=$1", schema).Scan(&actual); err != nil || actual != schemaID {
			t.Error("runner cleanup refuses changed schema identity")
			return
		}
		if marked {
			var value string
			if err := db.QueryRowContext(clean, "SELECT owner FROM "+marker).Scan(&value); err != nil || value != owner {
				t.Error("runner cleanup refuses changed ownership marker")
				return
			}
		}
		rows, err := db.QueryContext(clean, "SELECT table_name FROM information_schema.tables WHERE table_catalog=current_database() AND table_schema=$1 ORDER BY table_name", schema)
		if err != nil {
			t.Error("runner cleanup cannot enumerate owned namespace")
			return
		}
		names := make([]string, 0, 3)
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				t.Error("runner cleanup cannot decode table inventory")
				break
			}
			if name != "fixture_owner" && name != "gomigrate_control" && name != runnerNativeTable {
				t.Error("runner cleanup refuses an unexpected table")
			}
			names = append(names, name)
		}
		inventoryErr := rows.Err()
		closeErr := rows.Close()
		if inventoryErr != nil || closeErr != nil {
			t.Error("runner cleanup cannot verify complete table inventory")
			return
		}
		for _, name := range names {
			if name != "fixture_owner" && name != "gomigrate_control" && name != runnerNativeTable {
				return
			}
		}
		for _, name := range names {
			if _, err := db.ExecContext(clean, "DROP TABLE "+runnerNativeQuote(schema)+"."+runnerNativeQuote(name)); err != nil {
				t.Error("runner cleanup cannot drop an owned table")
				return
			}
		}
		if _, err := db.ExecContext(clean, "DROP SCHEMA "+runnerNativeQuote(schema)+" RESTRICT"); err != nil {
			t.Error("runner cleanup retained unexpected schema objects")
			return
		}
		if err := db.QueryRowContext(clean, "SELECT count(*) FROM pg_catalog.pg_namespace WHERE nspname=$1", schema).Scan(&existing); err != nil || existing != 0 {
			t.Error("runner cleanup cannot confirm namespace absence")
		}
	})
	if _, err := db.ExecContext(ctx, "CREATE SCHEMA "+runnerNativeQuote(schema)); err != nil {
		t.Fatal("create owned runner schema")
	}
	created = true
	if err := db.QueryRowContext(ctx, "SELECT oid FROM pg_catalog.pg_namespace WHERE nspname=$1", schema).Scan(&schemaID); err != nil {
		t.Fatal("record owned runner schema physical identity")
	}
	if _, err := db.ExecContext(ctx, "CREATE TABLE "+marker+" (owner STRING PRIMARY KEY)"); err != nil {
		t.Fatal("create runner fixture ownership marker")
	}
	if _, err := db.ExecContext(ctx, "INSERT INTO "+marker+" VALUES ($1)", owner); err != nil {
		t.Fatal("persist runner fixture ownership marker")
	}
	marked = true
	var err error
	f.catalog, err = cockroachdb.ParseCatalog(fstest.MapFS{
		"1_events.up.sql":   {Data: []byte(`CREATE TABLE "RunnerEvents" (id INT8 PRIMARY KEY, "Title" STRING, active BOOL)`)},
		"1_events.down.sql": {Data: []byte(`DROP TABLE "RunnerEvents"`)},
	})
	if err != nil {
		t.Fatalf("parse native runner catalog: %v", err)
	}
	return f
}

func (f *runnerNativeFixture) runner(t *testing.T, db *sql.DB, catalog *cockroachdb.Catalog) *cockroachdb.Runner {
	t.Helper()
	runner, err := cockroachdb.NewRunner(db, f.schema, catalog)
	if err != nil {
		t.Fatal("construct real native runner")
	}
	return runner
}

func (f *runnerNativeFixture) oid(t *testing.T, table string) int64 {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var oid int64
	err := f.db.QueryRowContext(ctx, "SELECT c.oid FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname=$1 AND c.relname=$2", f.schema, table).Scan(&oid)
	if errors.Is(err, sql.ErrNoRows) {
		return 0
	}
	if err != nil {
		t.Fatal("independent physical object inspection failed")
	}
	return oid
}

func (f *runnerNativeFixture) journal(t *testing.T) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var snapshot string
	if err := f.db.QueryRowContext(ctx, "SELECT to_jsonb(c)::STRING FROM "+runnerNativeQuote(f.schema)+".gomigrate_control AS c").Scan(&snapshot); err != nil {
		t.Fatal("independent durable journal inspection failed")
	}
	return snapshot
}

func (f *runnerNativeFixture) assertPublished(t *testing.T, count int, oid int64) {
	t.Helper()
	var row struct {
		Payload struct {
			Applied []struct {
				Version, Checksum, Table string
				Object                   struct{ OID int64 }
			}
			Pending *json.RawMessage
		}
	}
	if err := json.Unmarshal([]byte(f.journal(t)), &row); err != nil || len(row.Payload.Applied) != count || row.Payload.Pending != nil {
		t.Fatal("independent journal does not match clean published history")
	}
	if count == 1 {
		applied := row.Payload.Applied[0]
		if applied.Version != "1" || applied.Table != runnerNativeTable || applied.Checksum != f.catalog.Migrations()[0].Checksum || applied.Object.OID != oid {
			t.Fatal("published history does not bind exact version, checksum and physical OID")
		}
	}
}

func runnerNativePlan(t *testing.T, ctx context.Context, runner *cockroachdb.Runner, dir migrate.Direction) cockroachdb.Plan {
	t.Helper()
	plan, err := runner.Plan(ctx, dir)
	if err != nil {
		t.Fatal("read actual native plan")
	}
	return plan
}

func TestCockroachRunnerNativeLifecycleAndApprovalABA(t *testing.T) {
	f := runnerNativeOpen(t)
	runner := f.runner(t, f.db, f.catalog)
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	if _, err := runner.Plan(ctx, migrate.Up); !errors.Is(err, migrate.ErrApprovalTarget) || f.oid(t, "gomigrate_control") != 0 {
		t.Fatal("uninitialized plan must refuse without creating control state")
	}
	if err := runner.Initialize(ctx); err != nil {
		t.Fatal("initialize actual native journal")
	}
	controlID := f.oid(t, "gomigrate_control")
	before := f.journal(t)
	if err := runner.Initialize(ctx); err != nil || f.journal(t) != before {
		t.Fatal("initialize did not preserve healthy journal")
	}
	up := runnerNativePlan(t, ctx, runner, migrate.Up)
	if up.Version != "1" || !strings.Contains(up.SQL, runnerNativeQuote(f.schema)+`."RunnerEvents"`) || f.journal(t) != before {
		t.Fatal("read-only native plan differs from exact qualified catalog")
	}
	if _, err := runner.Execute(ctx, migrate.Up, ""); !errors.Is(err, migrate.ErrPlanChanged) || f.journal(t) != before {
		t.Fatal("missing approval changed state or was accepted")
	}
	if _, err := runner.Execute(ctx, migrate.Up, up.ID); err != nil {
		t.Fatal("execute approved native CREATE")
	}
	firstID := f.oid(t, runnerNativeTable)
	if firstID == 0 {
		t.Fatal("approved CREATE has no independently visible object")
	}
	f.assertPublished(t, 1, firstID)
	// Prove the published table is usable through an independent SQL session.
	if _, err := f.db.ExecContext(ctx, "INSERT INTO "+runnerNativeQuote(f.schema)+`."RunnerEvents" VALUES (7,'fixture',true)`); err != nil {
		t.Fatal("published application table is unusable")
	}
	var title string
	if err := f.db.QueryRowContext(ctx, "SELECT \"Title\" FROM "+runnerNativeQuote(f.schema)+`."RunnerEvents" WHERE id=7`).Scan(&title); err != nil || title != "fixture" {
		t.Fatal("published application row did not survive commit")
	}
	noop := runnerNativePlan(t, ctx, runner, migrate.Up)
	if noop.Version != "" || noop.SQL != "" {
		t.Fatal("applied catalog did not produce a bounded no-op plan")
	}
	before = f.journal(t)
	if _, err := runner.Execute(ctx, migrate.Up, noop.ID); err != nil || f.oid(t, runnerNativeTable) != firstID || f.journal(t) != before {
		t.Fatal("approved no-op changed physical or durable state")
	}
	down := runnerNativePlan(t, ctx, runner, migrate.Down)
	if _, err := runner.Execute(ctx, migrate.Down, down.ID); err != nil || f.oid(t, runnerNativeTable) != 0 {
		t.Fatal("approved DROP did not remove the exact table")
	}
	f.assertPublished(t, 0, 0)
	if f.oid(t, "gomigrate_control") != controlID {
		t.Fatal("application rollback replaced the permanent journal identity")
	}
	upAgain := runnerNativePlan(t, ctx, runner, migrate.Up)
	if upAgain.ID == up.ID {
		t.Fatal("approval fingerprint suffered an Up/Down ABA")
	}
	before = f.journal(t)
	if _, err := runner.Execute(ctx, migrate.Up, up.ID); !errors.Is(err, migrate.ErrPlanChanged) || f.journal(t) != before || f.oid(t, runnerNativeTable) != 0 {
		t.Fatal("old approved CREATE survived a durable ABA")
	}
	if _, err := runner.Execute(ctx, migrate.Up, upAgain.ID); err != nil || f.oid(t, runnerNativeTable) == firstID {
		t.Fatal("fresh approval did not produce a distinct physical incarnation")
	}
	f.assertPublished(t, 1, f.oid(t, runnerNativeTable))
	if claim, err := f.runner(t, f.db, nil).InspectClaim(ctx); err != nil || claim != nil {
		t.Fatal("completed operations left an outstanding claim")
	}
}

func TestCockroachRunnerNativeConcurrentExecutorsAndCrossTarget(t *testing.T) {
	f := runnerNativeOpen(t)
	other := runnerNativeOpen(t)
	a := f.runner(t, f.db, f.catalog)
	b := f.runner(t, f.db, f.catalog)
	destination := other.runner(t, other.db, other.catalog)
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	for _, runner := range []*cockroachdb.Runner{a, destination} {
		if err := runner.Initialize(ctx); err != nil {
			t.Fatal("initialize concurrent target")
		}
	}
	plan := runnerNativePlan(t, ctx, a, migrate.Up)
	if peer := runnerNativePlan(t, ctx, b, migrate.Up); peer.ID != plan.ID {
		t.Fatal("independent runners disagree on same logical approval")
	}
	before := other.journal(t)
	if _, err := destination.Execute(ctx, migrate.Up, plan.ID); !errors.Is(err, migrate.ErrPlanChanged) || other.journal(t) != before || other.oid(t, runnerNativeTable) != 0 {
		t.Fatal("cross-schema approval mutated destination")
	}
	start := make(chan struct{})
	results := make(chan error, 2)
	var joined sync.WaitGroup
	for _, runner := range []*cockroachdb.Runner{a, b} {
		joined.Go(func() {
			<-start
			_, err := runner.Execute(ctx, migrate.Up, plan.ID)
			results <- err
		})
	}
	close(start)
	joined.Wait()
	close(results)
	winners := 0
	for err := range results {
		if err == nil {
			winners++
		} else if !errors.Is(err, migrate.ErrPlanChanged) && !errors.Is(err, migrate.ErrDirty) {
			var state interface{ SQLState() string }
			if !errors.As(err, &state) || state.SQLState() != "40001" {
				t.Fatal("concurrent loser returned an unclassified failure")
			}
		}
	}
	if winners != 1 || f.oid(t, runnerNativeTable) == 0 || runnerNativePlan(t, ctx, a, migrate.Up).Version != "" {
		t.Fatalf("concurrent dispatch did not publish exactly one completed migration: winners=%d", winners)
	}
	f.assertPublished(t, 1, f.oid(t, runnerNativeTable))
	// Match the destination's applied version/checksum before testing rollback
	// scope, so an empty history cannot explain the cross-target refusal.
	destinationUp := runnerNativePlan(t, ctx, destination, migrate.Up)
	if _, err := destination.Execute(ctx, migrate.Up, destinationUp.ID); err != nil {
		t.Fatal("seed independently authorized destination history")
	}
	sourceDown := runnerNativePlan(t, ctx, a, migrate.Down)
	before, destinationOID := other.journal(t), other.oid(t, runnerNativeTable)
	if _, err := destination.Execute(ctx, migrate.Down, sourceDown.ID); !errors.Is(err, migrate.ErrPlanChanged) || other.journal(t) != before || other.oid(t, runnerNativeTable) != destinationOID {
		t.Fatal("cross-target rollback ignored logical target identity")
	}
}

func TestCockroachRunnerNativeRefusesPhysicalDrift(t *testing.T) {
	for _, drift := range []string{"replacement", "definition", "preexisting"} {
		t.Run(drift, func(t *testing.T) {
			f := runnerNativeOpen(t)
			runner := f.runner(t, f.db, f.catalog)
			ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
			defer cancel()
			if err := runner.Initialize(ctx); err != nil {
				t.Fatal("initialize physical drift target")
			}
			up := runnerNativePlan(t, ctx, runner, migrate.Up)
			if drift == "preexisting" {
				if _, err := f.db.ExecContext(ctx, up.SQL); err != nil {
					t.Fatal("create owned preexisting table")
				}
				before, oid := f.journal(t), f.oid(t, runnerNativeTable)
				if _, err := runner.Execute(ctx, migrate.Up, up.ID); err == nil || f.journal(t) != before || f.oid(t, runnerNativeTable) != oid {
					t.Fatal("approved CREATE adopted a preexisting object")
				}
				return
			}
			if _, err := runner.Execute(ctx, migrate.Up, up.ID); err != nil {
				t.Fatal("seed applied drift target")
			}
			down := runnerNativePlan(t, ctx, runner, migrate.Down)
			if drift == "replacement" {
				if _, err := f.db.ExecContext(ctx, down.SQL); err != nil {
					t.Fatal("replace only owned physical table")
				}
				if _, err := f.db.ExecContext(ctx, up.SQL); err != nil {
					t.Fatal("create same-shape owned replacement")
				}
			} else if _, err := f.db.ExecContext(ctx, "ALTER TABLE "+runnerNativeQuote(f.schema)+`."RunnerEvents" ADD COLUMN external_note STRING`); err != nil {
				t.Fatal("change only owned table definition")
			}
			before, oid := f.journal(t), f.oid(t, runnerNativeTable)
			if _, err := runner.Execute(ctx, migrate.Down, down.ID); err == nil || f.journal(t) != before || f.oid(t, runnerNativeTable) != oid {
				t.Fatal("approved DROP ignored physical incarnation or shape drift")
			}
		})
	}
}
