// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/config"
	"github.com/go-gen-ecosystem/go-migrate/neo4j"
)

func TestNeo4jNativeConstructorAndSourceFreeControls(t *testing.T) {
	neo4jCLICatalog(t)
	for _, operation := range []string{"plan", "up", "down", "status", "validate", "bootstrap", "inspect-claim", "resume", "cancel-claim"} {
		cfg := config.Default()
		cfg.Database = config.Database{Driver: config.Neo4jDriver, DSN: "bolt://user:private-password@127.0.0.1:1/neo4j"}
		g := mcpGlobals(nil)
		control := nativeControlOperation(operation)
		if control {
			cfg.Migrations = config.Migrations{Dir: "missing", Table: "unused", Placeholders: map[string]string{"unused": "${UNSET}"}}
			g.source = &selectedSource{option: func(context.Context) migrate.Option {
				t.Fatal("operator control consulted migration source")
				return nil
			}}
		}
		s, err := g.openNeo4j(t.Context(), cfg, operation)
		if err != nil {
			t.Fatalf("%s constructor: %v", operation, err)
		}
		native, ok := s.native.(*neo4jSession)
		if !ok || native.driver == nil || s.dialect != config.Neo4jDriver || control && (native.journal == nil || native.runner != nil) || !control && (native.runner == nil || native.journal != nil) {
			t.Fatalf("%s did not select native runner/source-free journal", operation)
		}
		if native.driver.Target().User != nil || native.driver.Target().Path != "" {
			t.Fatal("Neo4j driver retained URI credentials or treated database as route path")
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}
	write(t, ".gomigrate.yaml", `database:
  driver: neo4j
  dsn: bolt://127.0.0.1:1/neo4j
migrations:
  dir: ${UNSET_CATALOG}
  placeholders:
    unused: ${UNSET_CATALOG}
`)
	for _, operation := range []string{"bootstrap", "inspect-claim", "resume", "cancel-claim"} {
		s, err := mcpGlobals(nil).open(t.Context(), operation)
		if err != nil {
			t.Fatalf("%s resolved missing authoring source: %v", operation, err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestNeo4jNativePreIOGuardsAndCypherPreview(t *testing.T) {
	neo4jCLICatalog(t)
	for _, args := range [][]string{
		{"up"}, {"down"}, {"up", "--dry-run", "--to", "1"},
		{"down", "--dry-run", "--steps", "2"}, {"down", "--dry-run", "--to-tag", "release"},
		{"redo"}, {"repair", "1", "--clear-failed"}, {"baseline", "1"},
	} {
		out, code := runCLI(t, nil, append([]string{"--driver", "neo4j", "--dsn", "bolt://user:private-password@127.0.0.1:1/neo4j", "-o", "json"}, args...)...)
		if code != ExitError || decode(t, out).OK || strings.Contains(out, "private-password") || strings.Contains(out, "Neo4j database request failed") {
			t.Fatalf("unsupported command contacted database or leaked credentials (%v): %d %s", args, code, out)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	cfg := config.Default()
	if _, err := mcpGlobals(nil).openNeo4j(ctx, cfg, "up"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	plan := neo4j.Plan{ID: strings.Repeat("a", 64), Direction: migrate.Up, Version: "1", Description: "person email", Source: "001_person_email.up.cypher", Checksum: strings.Repeat("b", 64), Cypher: "CREATE RANGE INDEX `person_email` FOR (n:`Person`) ON (n.`email`)"}
	data := singleSchemaPlan(plan.ID, plan.Direction, describeNeo4jPlan(plan), plan.Cypher)
	if len(data.Migrations) != 1 || data.Migrations[0].NoTransaction || len(data.Migrations[0].Commands) != 0 || !reflect.DeepEqual(data.Migrations[0].Statements, []string{plan.Cypher}) {
		t.Fatalf("native Cypher preview changed type or command: %+v", data)
	}
	var text bytes.Buffer
	(&printer{w: &text}).planData(data, config.Neo4jDriver)
	if !strings.Contains(text.String(), "Native Neo4j Cypher preview:") || !strings.Contains(text.String(), plan.Cypher+";") {
		t.Fatal(text.String())
	}
	for _, err := range []error{migrate.ErrDirty, errors.Join(migrate.ErrDirty, neo4j.ErrDatabase), errors.Join(migrate.ErrCommitOutcomeUnknown, neo4j.ErrDatabase)} {
		if nativeRunData(runJSON{Applied: []migrationJSON{}}, err) != nil {
			t.Fatal("uncertain Neo4j outcome exposed empty applied list")
		}
	}
}

func TestNeo4jMCPUsesSharedSingleUseGrantsAndNoOperatorTools(t *testing.T) {
	for _, action := range []string{"apply", "rollback"} {
		g := mcpGlobals(nil)
		g.overrides.Driver, g.overrides.DSN, g.overrides.Table = config.Neo4jDriver, "bolt://127.0.0.1:1/neo4j", "unsupported_history"
		grant := newMCPGrant(action, "reviewed", false)
		cs := connectMCP(t, g, grant)
		list, err := cs.ListTools(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, tool := range list.Tools {
			if nativeControlOperation(tool.Name) {
				t.Fatalf("operator-only tool exposed to MCP: %s", tool.Name)
			}
		}
		for _, tool := range []string{"plan", "status", "validate", "apply", "rollback"} {
			env, failed := call(t, cs, tool, nil)
			if !failed || env.Error == nil || env.Error.Code != "invalid_argument" || !strings.Contains(env.Error.Message, "Neo4j schema validation") || grant.used.Load() {
				t.Fatalf("native preview bypassed source guard or spent grant: %s %+v", tool, env)
			}
		}
		env, failed := call(t, cs, action, map[string]any{"confirm": true, "plan_id": "reviewed"})
		if !failed || env.Error == nil || env.Error.Code != "invalid_argument" || !grant.used.Load() {
			t.Fatalf("native attempt did not consume grant: %+v", env)
		}
		env, failed = call(t, cs, action, map[string]any{"confirm": true, "plan_id": "reviewed"})
		if !failed || env.Error == nil || env.Error.Code != "operator_approval_required" {
			t.Fatalf("native grant replayed: %+v", env)
		}
	}
}

func TestNeo4jOperatorCancelTokenGuardAndInit(t *testing.T) {
	t.Chdir(t.TempDir())
	var out, stderr bytes.Buffer
	code := Run(t.Context(), "test", []string{"--driver", "neo4j", "--dsn", "${UNUSED_PRIVATE_URI}", "-o", "json", "cancel-claim", "--token", "invalid-private-token"}, &out, &stderr, func(name string) (string, bool) {
		if name == "UNUSED_PRIVATE_URI" {
			t.Fatal("invalid claim token resolved database credentials")
		}
		return "", false
	})
	if code != ExitError || decode(t, out.String()).Error.Code != "invalid_argument" || strings.Contains(out.String()+stderr.String(), "invalid-private-token") {
		t.Fatalf("invalid cancel token=%d %s %s", code, &out, &stderr)
	}
	if out, code := runCLI(t, nil, "init", "--init-driver", "neo4j"); code != ExitOK || !strings.Contains(out, "*.up.cypher") {
		t.Fatalf("Neo4j init=%d %s", code, out)
	}
	cfg, err := config.Load(config.DefaultPath, true, config.Overrides{}, envFunc(nil), config.ForLint)
	if err != nil || cfg.Database.Driver != config.Neo4jDriver || cfg.Migrations.Table != "" || cfg.Migrations.LockTimeout != 0 {
		t.Fatalf("Neo4j init emitted SQL options: %+v %v", cfg, err)
	}
	write(t, filepath.Join("migrations", "001_person_email.up.cypher"), cliNeo4jSchema)
	if out, code := runCLI(t, nil, "lint"); code != ExitOK || !strings.Contains(out, "Neo4j schema catalog is valid") {
		t.Fatalf("initialized manual catalog did not lint: %d %s", code, out)
	}
	entries, err := os.ReadDir("migrations")
	if err != nil || len(entries) != 1 {
		t.Fatalf("init/cancel generated unexpected files: %v %v", entries, err)
	}
}

func TestNeo4jMachineErrorsAndClaimShape(t *testing.T) {
	for _, tc := range []struct {
		err  error
		code string
	}{
		{neo4j.ErrDatabase, "neo4j_database_unavailable"}, {neo4j.ErrControlState, "neo4j_control_state"},
		{errors.Join(migrate.ErrDirty, neo4j.ErrControlState), "dirty"}, {errors.Join(migrate.ErrCommitOutcomeUnknown, neo4j.ErrDatabase), "commit_outcome_unknown"},
		{errors.Join(migrate.ErrPlanChanged, neo4j.ErrDatabase), "plan_changed"},
		{migrate.ErrNotEnoughApplied, "not_enough_applied"},
		{nativeGrantError(errors.Join(migrate.ErrNotEnoughApplied, migrate.ErrPlanChanged)), "plan_changed"},
		{errors.Join(migrate.ErrDirty, migrate.ErrPlanChanged, migrate.ErrNotEnoughApplied), "dirty"},
		{errors.Join(migrate.ErrCommitOutcomeUnknown, migrate.ErrPlanChanged, migrate.ErrNotEnoughApplied), "commit_outcome_unknown"},
	} {
		if actual := errorCodes(tc.err); len(actual) == 0 || actual[0] != tc.code {
			t.Fatalf("wrong Neo4j outcome code: %v", actual)
		}
	}
	stale := newErrorJSON(nativeGrantError(errors.Join(migrate.ErrNotEnoughApplied, migrate.ErrPlanChanged)))
	if !reflect.DeepEqual(stale.Codes, []string{"plan_changed", "not_enough_applied"}) {
		t.Fatalf("stale native rollback lost its cause: %+v", stale)
	}
	claim := &neo4j.ClaimStatus{Token: strings.Repeat("a", 32), CancellationToken: "c" + strings.Repeat("b", 32), CancellationReady: true, Statement: neo4j.Statement{Kind: neo4j.CreateRangeIndex, Name: "app", Properties: []string{"id"}, Cypher: cliNeo4jSchema}}
	view := describeNeo4jClaim(claim)
	claim.Statement.Properties[0] = "changed"
	encoded, err := json.Marshal(view)
	if err != nil || !strings.Contains(string(encoded), `"cancellation_ready":true`) || !strings.Contains(string(encoded), `"properties":["id"]`) || strings.Contains(string(encoded), `"CancellationReady"`) {
		t.Fatalf("incorrect claim machine shape: %s %v", encoded, err)
	}
}
