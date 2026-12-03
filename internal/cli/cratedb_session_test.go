// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/cratedb"
	"github.com/go-gen-ecosystem/go-migrate/internal/config"
)

func TestCrateDBSessionSourceAndOperationGuards(t *testing.T) {
	g := mcpGlobals(nil)
	cfg := config.Config{Database: config.Database{Driver: config.CrateDBDriver, DSN: "invalid-private-uri"}, Migrations: config.Migrations{Dir: "missing-cratedb-catalog"}}
	for _, op := range []string{"redo", "repair", "baseline", "cancel-claim", "receipt", "tag", "mark-applied"} {
		if _, err := g.openCrateDB(t.Context(), cfg, op); !errors.Is(err, migrate.ErrInvalidArgument) || strings.Contains(err.Error(), "private-uri") {
			t.Fatalf("unsupported %s reached database or source: %v", op, err)
		}
	}
	for _, migrations := range []config.Migrations{
		{Table: "private-table"}, {LockTimeout: 1}, {AllowMissing: true}, {AllowOutOfOrder: true},
		{BaselineOnMigrate: "1"}, {Contexts: []string{"private-context"}}, {Labels: []string{"private-label"}}, {Placeholders: map[string]string{"x": "private-value"}},
	} {
		guarded := cfg
		guarded.Migrations = migrations
		if _, err := g.openCrateDB(t.Context(), guarded, "plan"); !errors.Is(err, migrate.ErrInvalidArgument) || !strings.Contains(err.Error(), "local paired SQL") || strings.Contains(err.Error(), "private-") {
			t.Fatalf("unsupported source option reached database: %v", err)
		}
	}
	for _, op := range []string{"plan", "bootstrap", "inspect-claim", "resume"} {
		guarded := cfg
		guarded.Database.Cluster = "private-cluster"
		if _, err := g.openCrateDB(t.Context(), guarded, op); !errors.Is(err, migrate.ErrInvalidArgument) || !strings.Contains(err.Error(), "cluster selector") || strings.Contains(err.Error(), "private-cluster") {
			t.Fatalf("cluster reached database for %s: %v", op, err)
		}
	}
	// Recovery and provisioning depend on the native coordinator, even if local
	// sources and their SQL-source settings have since become unavailable.
	cfg.Migrations.Placeholders = map[string]string{"unused": "private-value"}
	for _, op := range []string{"bootstrap", "inspect-claim", "resume"} {
		if _, err := g.openCrateDB(t.Context(), cfg, op); !errors.Is(err, config.ErrCrateDBConfig) || strings.Contains(err.Error(), "private-") {
			t.Fatalf("control operation consulted missing sources: %s %v", op, err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := g.openCrateDB(ctx, cfg, "plan"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := g.openCrateDB(nil, cfg, "plan"); !errors.Is(err, migrate.ErrInvalidArgument) { //nolint:staticcheck // Exercise nil-context rejection before accessing the source.
		t.Fatal(err)
	}
}

func TestCrateDBSessionSelectorsAndClaimEvidence(t *testing.T) {
	s := &crateDBSession{}
	if _, err := s.plan(t.Context(), nativeRequest{Direction: migrate.Up}); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatalf("uninitialized session accepted plan: %v", err)
	}
	if _, err := s.run(t.Context(), nativeRequest{Direction: migrate.Down, Steps: 1}, "reviewed"); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatalf("uninitialized session accepted execute: %v", err)
	}
	if _, err := s.status(t.Context()); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatalf("uninitialized session accepted status: %v", err)
	}
	for _, err := range []error{s.validate(t.Context()), s.bootstrap(t.Context()), s.resumeClaim(t.Context(), "token"), s.inspectClaim(t.Context(), &printer{})} {
		if !errors.Is(err, migrate.ErrInvalidArgument) {
			t.Fatalf("uninitialized control session accepted: %v", err)
		}
	}
	if err := s.close(); err != nil {
		t.Fatal(err)
	}
	for _, req := range []nativeRequest{{Direction: migrate.Up, Target: "1"}, {Direction: migrate.Down, Target: "0"}, {Direction: migrate.Down, Steps: 2}, {Direction: migrate.Up, Steps: 1}, {Direction: migrate.Direction(99)}, {Direction: migrate.Down, Steps: -1}} {
		if _, err := s.plan(t.Context(), req); !errors.Is(err, migrate.ErrInvalidArgument) || !strings.Contains(err.Error(), "one next version") {
			t.Fatalf("selector reached runner: %v", err)
		}
		if _, err := s.run(t.Context(), req, "reviewed"); !errors.Is(err, migrate.ErrInvalidArgument) {
			t.Fatal(err)
		}
	}
	if describeCrateDBClaim(nil) != nil {
		t.Fatal("invented clean claim")
	}
	for _, jsonMode := range []bool{false, true} {
		var output bytes.Buffer
		p := &printer{w: &output, json: jsonMode, command: "inspect-claim"}
		if err := emitCrateDBClaim(p, nil, cratedb.ErrControlState); !errors.Is(err, cratedb.ErrControlState) || output.Len() != 0 {
			t.Fatalf("unknown history reported clean: %v %s", err, &output)
		}
		claim := &cratedb.Claim{Token: strings.Repeat("c", 32), PlanID: strings.Repeat("a", 64), Version: "1", Direction: migrate.Down, Table: "events", SQL: `DROP TABLE "App"."events"`, Marker: "owned", BeforeStorageID: "storage_before"}
		err := emitCrateDBClaim(p, claim, errors.Join(migrate.ErrDirty, cratedb.ErrEvidence))
		if !errors.Is(err, migrate.ErrDirty) {
			t.Fatal(err)
		}
		if jsonMode {
			var attached dataError
			if !errors.As(err, &attached) {
				t.Fatal("durable claim omitted from failed inspection")
			}
			encoded, marshalErr := json.Marshal(errEnvelope("inspect-claim", err))
			if marshalErr != nil {
				t.Fatal(marshalErr)
			}
			for _, evidence := range []string{`"dirty":true`, `"observed":false`, `"before_storage_id":"storage_before"`, `"observed_storage_id":""`, `"can_resume":false`, claim.Token, claim.PlanID} {
				if !strings.Contains(string(encoded), evidence) {
					t.Fatalf("claim evidence %q absent: %s", evidence, encoded)
				}
			}
		} else if !strings.Contains(output.String(), claim.Token) || !strings.Contains(output.String(), "Before storage ID: storage_before") || strings.Contains(output.String(), "No unresolved") {
			t.Fatal(output.String())
		}
		output.Reset()
		claim.Observed, claim.CanResume, claim.Exists = true, true, true
		claim.ObservedStorageID = "storage_observed"
		view := describeCrateDBClaim(claim)
		if view.ObservedStorageID != claim.ObservedStorageID || view.BeforeStorageID != claim.BeforeStorageID || !view.CanResume || !view.Observed || !view.Exists || view.SQL != claim.SQL || view.Marker != claim.Marker {
			t.Fatalf("claim projection lost evidence: %+v", view)
		}
	}
	if _, ok := any(s).(nativeClaimCanceler); ok {
		t.Fatal("CrateDB exposed unsupported claim cancellation")
	}
}

type crateDBSessionRunnerProbe struct {
	plan            cratedb.Plan
	err             error
	plans, runs     int
	initializes     int
	resumes         int
	approved, token string
	lastDirection   migrate.Direction
}

func (r *crateDBSessionRunnerProbe) Plan(_ context.Context, dir migrate.Direction) (cratedb.Plan, error) {
	r.plans++
	r.lastDirection = dir
	return r.plan, r.err
}

func (r *crateDBSessionRunnerProbe) Execute(_ context.Context, dir migrate.Direction, approved string) (cratedb.Plan, error) {
	r.runs++
	r.lastDirection, r.approved = dir, approved
	return r.plan, r.err
}

func (r *crateDBSessionRunnerProbe) Status(context.Context) (migrate.Status, error) {
	return migrate.Status{}, r.err
}

func (r *crateDBSessionRunnerProbe) Validate(context.Context) error { return r.err }
func (r *crateDBSessionRunnerProbe) Initialize(context.Context) error {
	r.initializes++
	return r.err
}

func (r *crateDBSessionRunnerProbe) Resume(_ context.Context, token string) error {
	r.resumes++
	r.token = token
	return r.err
}

func TestCrateDBSessionExactApprovalNoReplayOrAutoInitialize(t *testing.T) {
	plan := cratedb.Plan{ID: strings.Repeat("a", 64), Version: "1", Description: "events", Source: "001_events.up.sql | 001_events.down.sql", Checksum: strings.Repeat("b", 64), Direction: migrate.Up, SQL: `CREATE TABLE "App"."events" ("id" INTEGER,CONSTRAINT "gm_owned" PRIMARY KEY ("id"))`}
	runner := &crateDBSessionRunnerProbe{plan: plan}
	s := &crateDBSession{singleSchemaSession: &singleSchemaSession[cratedb.Plan]{name: "CrateDB", runner: runner, project: projectCrateDBPlan}}
	var native nativeSession = s
	view, err := native.plan(t.Context(), nativeRequest{Direction: migrate.Up})
	if err != nil || view.PlanID != plan.ID || len(view.Migrations) != 1 || !view.Migrations[0].NoTransaction || !reflect.DeepEqual(view.Migrations[0].Statements, []string{plan.SQL}) {
		t.Fatalf("exact preview changed: %+v %v", view, err)
	}
	if _, err := native.run(t.Context(), nativeRequest{Direction: migrate.Up}, " "); !errors.Is(err, migrate.ErrInvalidArgument) || runner.runs != 0 {
		t.Fatalf("missing approval dispatched: %v %+v", err, runner)
	}
	out, err := native.run(t.Context(), nativeRequest{Direction: migrate.Up}, plan.ID)
	if err != nil || len(out.Applied) != 1 || out.Applied[0].Version != plan.Version || runner.runs != 1 || runner.approved != plan.ID || runner.lastDirection != migrate.Up {
		t.Fatalf("approved step changed: %+v %v %+v", out, err, runner)
	}
	runner.err = errors.Join(migrate.ErrCommitOutcomeUnknown, migrate.ErrDirty, cratedb.ErrDatabase)
	out, err = native.run(t.Context(), nativeRequest{Direction: migrate.Down, Steps: 1}, plan.ID)
	if !errors.Is(err, migrate.ErrCommitOutcomeUnknown) || runner.runs != 2 || len(out.Applied) != 0 || nativeRunData(out, err) != nil {
		t.Fatalf("uncertain step replayed or reported applied: %+v %v %+v", out, err, runner)
	}
	if runner.initializes != 0 {
		t.Fatal("plan or execute automatically initialized native state")
	}
	runner.err = nil
	token := strings.Repeat("c", 32)
	if err := any(s).(nativeTokenResumer).resumeClaim(t.Context(), token); err != nil || runner.resumes != 1 || runner.token != token || runner.runs != 2 || runner.initializes != 0 {
		t.Fatalf("recovery dispatched DDL or initialized state: %v %+v", err, runner)
	}
	if err := native.bootstrap(t.Context()); err != nil || runner.initializes != 1 {
		t.Fatalf("explicit bootstrap lost: %v %+v", err, runner)
	}
}

func TestCrateDBSessionOutcomeCodes(t *testing.T) {
	for _, tc := range []struct {
		err  error
		code string
	}{
		{cratedb.ErrControlState, "cratedb_control_state"}, {cratedb.ErrEvidence, "cratedb_schema_unverified"}, {cratedb.ErrVisibility, "cratedb_visibility_insufficient"}, {cratedb.ErrDatabase, "cratedb_database_unavailable"},
		{errors.Join(migrate.ErrDirty, cratedb.ErrEvidence), "dirty"}, {errors.Join(migrate.ErrCommitOutcomeUnknown, migrate.ErrDirty, cratedb.ErrDatabase), "commit_outcome_unknown"},
	} {
		if codes := errorCodes(tc.err); len(codes) == 0 || codes[0] != tc.code {
			t.Fatalf("CrateDB outcome codes=%v, want %s", codes, tc.code)
		}
	}
}
