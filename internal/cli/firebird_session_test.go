// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/firebird"
	"github.com/go-gen-ecosystem/go-migrate/internal/config"
)

func firebirdCLICatalog(t *testing.T) {
	t.Helper()
	t.Chdir(t.TempDir())
	if err := os.MkdirAll("migrations/nested", 0755); err != nil {
		t.Fatal(err)
	}
	write(t, "migrations/nested/001_events.up.sql", "CREATE TABLE events (id INTEGER PRIMARY KEY, flag BOOLEAN)")
	write(t, "migrations/nested/001_events.down.sql", "DROP TABLE events")
}

func TestFirebirdNativeSourceAndControlGuardsBeforeConnection(t *testing.T) {
	firebirdCLICatalog(t)
	g := mcpGlobals(nil)
	cfg := config.Default()
	cfg.Database.Driver, cfg.Database.DSN = config.FirebirdDriver, "invalid-private-uri"
	for _, operation := range []string{"redo", "repair", "baseline", "inspect-claim", "resume", "cancel-claim"} {
		if _, err := g.openFirebird(t.Context(), cfg, operation); !errors.Is(err, migrate.ErrInvalidArgument) || strings.Contains(err.Error(), "private-uri") {
			t.Fatalf("unsupported operation %s: %v", operation, err)
		}
	}
	for _, set := range []func(*config.Config){
		func(c *config.Config) { c.Migrations.Table = "unused" },
		func(c *config.Config) { c.Migrations.AllowMissing = true },
		func(c *config.Config) { c.Migrations.Contexts = []string{"unused"} },
		func(c *config.Config) { c.Migrations.Placeholders = map[string]string{"x": "private-value"} },
		func(c *config.Config) { c.Database.Cluster = "private-cluster" },
	} {
		copy := cfg
		set(&copy)
		if _, err := g.openFirebird(t.Context(), copy, "plan"); !errors.Is(err, migrate.ErrInvalidArgument) || strings.Contains(err.Error(), "private-value") || strings.Contains(err.Error(), "private-cluster") {
			t.Fatalf("unused option reached connection: %v", err)
		}
	}
	cfg.Migrations.Dir = "missing-catalog"
	g.source = &selectedSource{option: func(context.Context) migrate.Option { t.Fatal("journal control accessed remote source"); return nil }}
	for _, operation := range []string{"bootstrap", "receipt"} {
		if _, err := g.openFirebird(t.Context(), cfg, operation); !errors.Is(err, config.ErrFirebirdConfig) {
			t.Fatalf("control consulted catalog: %s %v", operation, err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := g.openFirebird(ctx, cfg, "plan"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if out, code := runCLI(t, nil, "--driver", "firebird", "-o", "json", "receipt", "--plan-id", "private-input"); code != ExitError || decode(t, out).Error.Code != "invalid_argument" || strings.Contains(out, "private-input") {
		t.Fatalf("invalid receipt selector reached connection or leaked: %d %s", code, out)
	}
}

func TestFirebirdNativeSelectorsExactPreviewAndReceiptJSON(t *testing.T) {
	s := &firebirdSession{}
	for _, req := range []nativeRequest{{Direction: migrate.Up, Target: "1"}, {Direction: migrate.Down, Target: "0"}, {Direction: migrate.Down, Steps: 2}, {Direction: migrate.Up, Steps: 1}} {
		if _, err := s.plan(t.Context(), req); !errors.Is(err, migrate.ErrInvalidArgument) || !strings.Contains(err.Error(), "one next version") {
			t.Fatalf("selector reached runner: %v", err)
		}
		if _, err := s.run(t.Context(), req, "reviewed"); !errors.Is(err, migrate.ErrInvalidArgument) {
			t.Fatal(err)
		}
	}
	plan := firebird.Plan{ID: strings.Repeat("a", 64), Version: "1", Description: "events", Source: "001_events.up.sql | 001_events.down.sql", Checksum: strings.Repeat("b", 64), Direction: migrate.Up, SQL: `CREATE TABLE "EVENTS" ("ID" INTEGER NOT NULL, PRIMARY KEY ("ID"))`}
	view := singleSchemaPlan(plan.ID, plan.Direction, describeFirebirdPlan(plan), plan.SQL)
	if len(view.Migrations) != 1 || view.Migrations[0].NoTransaction || !reflect.DeepEqual(view.Migrations[0].Statements, []string{plan.SQL}) {
		t.Fatalf("exact atomic preview changed: %+v", view)
	}
	var out bytes.Buffer
	(&printer{w: &out}).planData(view, config.FirebirdDriver)
	if !strings.Contains(out.String(), "Native Firebird SQL preview:") || !strings.Contains(out.String(), plan.SQL+";") {
		t.Fatal(out.String())
	}
	if findings := firebirdApplyFindings(plan); len(findings) != 0 {
		t.Fatalf("valid canonical Up was blocked: %+v", findings)
	}
	r := describeFirebirdReceipt(firebird.Receipt{Revision: 1, Direction: migrate.Up, Version: "1", Table: "EVENTS", PlanID: plan.ID, Incarnation: strings.Repeat("c", 64), Shape: strings.Repeat("d", 64)})
	encoded, err := json.Marshal(r)
	if err != nil || !strings.Contains(string(encoded), `"direction":"up"`) || !strings.Contains(string(encoded), `"revision":1`) || !strings.Contains(string(encoded), `"incarnation":`) || !strings.Contains(string(encoded), `"plan_id":`) {
		t.Fatalf("receipt shape changed: %s %v", encoded, err)
	}
}

func TestFirebirdNativeManualAuthoringAndCredentialFreeLint(t *testing.T) {
	firebirdCLICatalog(t)
	write(t, ".gomigrate.yaml", "database:\n  driver: firebird\n  dsn: firebird://${FB_MISSING_USER}:${FB_MISSING_PASSWORD}@unused.invalid/example\nmigrations:\n  dir: migrations\n")
	var out, stderr bytes.Buffer
	code := Run(t.Context(), "test", []string{"-o", "json", "lint"}, &out, &stderr, func(name string) (string, bool) {
		if strings.HasPrefix(name, "FB_MISSING_") {
			t.Fatal("offline lint expanded credentials")
		}
		return "", false
	})
	if code != ExitOK || !decode(t, out.String()).OK {
		t.Fatalf("valid pair not lintable offline: %d %s %s", code, &out, &stderr)
	}
	before := mongoCatalogSnapshot(t)
	if out, code := runCLI(t, nil, "--driver", "firebird", "-o", "json", "create", "bad_format"); code != ExitError || !strings.Contains(out, "version_description.up.sql") {
		t.Fatalf("invalid SQL scaffolding permitted: %d %s", code, out)
	}
	cs := connectMCP(t, mcpGlobals(map[string]string{"GOMIGRATE_DRIVER": "firebird"}))
	if env, failed := call(t, cs, "create_migration", map[string]any{"name": "bad_format", "up": "CREATE TABLE events (id INTEGER PRIMARY KEY)"}); !failed || env.Error == nil || !strings.Contains(env.Error.Message, "version_description.up.sql") {
		t.Fatalf("MCP scaffolding not refused: %+v", env)
	}
	if !reflect.DeepEqual(before, mongoCatalogSnapshot(t)) {
		t.Fatal("refused authoring wrote files")
	}
}

func TestFirebirdStructuredOutcomeCodes(t *testing.T) {
	for _, tc := range []struct {
		err  error
		code string
	}{
		{firebird.ErrControlState, "firebird_control_state"}, {firebird.ErrEvidence, "firebird_schema_unverified"},
		{firebird.ErrCoordinatorBusy, "firebird_coordinator_busy"}, {firebird.ErrDatabase, "firebird_database_unavailable"},
		{config.ErrFirebirdConfig, "invalid_argument"}, {config.ErrFirebirdConnect, "firebird_database_unavailable"},
		{errors.Join(migrate.ErrCommitOutcomeUnknown, firebird.ErrDatabase), "commit_outcome_unknown"},
		{errors.Join(migrate.ErrPlanChanged, firebird.ErrEvidence), "plan_changed"},
	} {
		if got := errorCodes(tc.err); len(got) == 0 || got[0] != tc.code {
			t.Fatalf("outcome classification: %v", got)
		}
	}
}
