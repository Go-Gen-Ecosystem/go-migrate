// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"reflect"
	"strings"
	"testing"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/cassandra"
	"github.com/go-gen-ecosystem/go-migrate/internal/config"
	"github.com/go-gen-ecosystem/go-migrate/internal/cqlrunner"
)

func TestCassandraSessionSourceAndOperationGuards(t *testing.T) {
	cassandraCLICatalog(t)
	g := mcpGlobals(nil)
	cfg := config.Default()
	cfg.Database.Driver, cfg.Database.DSN = config.CassandraDriver, "invalid-private-uri"
	for _, operation := range []string{"cancel-claim", "redo", "repair", "baseline"} {
		if _, err := g.openCQL(t.Context(), cfg, operation); !errors.Is(err, migrate.ErrInvalidArgument) || strings.Contains(err.Error(), "private-uri") {
			t.Fatalf("unsupported %s did not reject before config/network access: %v", operation, err)
		}
	}
	for _, operation := range []string{"plan", "up", "down", "apply", "rollback", "status", "validate"} {
		cfg.Migrations.Table = "unused"
		if _, err := g.openCQL(t.Context(), cfg, operation); !errors.Is(err, migrate.ErrInvalidArgument) || !strings.Contains(err.Error(), "local files") {
			t.Fatalf("%s ignored source options: %v", operation, err)
		}
	}
	cfg.Migrations.Table = ""
	cfg.Migrations.Dir = "missing-catalog"
	if _, err := g.openCQL(t.Context(), cfg, "plan"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("catalog was not parsed before connection: %v", err)
	}
	// Journal operations use database-only configuration; an absent authoring
	// directory must not obscure the malformed connection's config error.
	for _, operation := range []string{"bootstrap", "inspect-claim", "resume"} {
		if _, err := g.openCQL(t.Context(), cfg, operation); err == nil || errors.Is(err, fs.ErrNotExist) || strings.Contains(err.Error(), "invalid-private-uri") {
			t.Fatalf("%s resolved source or exposed connection input: %v", operation, err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := g.openCQL(ctx, cfg, "plan"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestCassandraCLIAndMCPRouteCatalogBeforeConnection(t *testing.T) {
	cassandraCLICatalog(t)
	if out, code := runCLI(t, nil, "--driver", "cassandra", "--dsn", "invalid-private-uri", "-o", "json", "cancel-claim", "--token", strings.Repeat("a", 32)); code != ExitError || decode(t, out).Error.Code != "invalid_argument" || !strings.Contains(out, "unsupported for native Cassandra") || strings.Contains(out, "invalid-private-uri") {
		t.Fatalf("Cassandra cancellation was not refused before connection: %d %s", code, out)
	}
	write(t, "migrations/nested/001_events.up.cql", "INSERT INTO events (title) VALUES ('private-cql')")
	before := mongoCatalogSnapshot(t)
	for _, operation := range []string{"up", "down", "status", "validate"} {
		out, code := runCLI(t, nil, "--driver", "cassandra", "--dsn", "invalid-private-uri", "-o", "json", operation)
		if code != ExitError || decode(t, out).Error.Code != "invalid_argument" || strings.Contains(out, "private-cql") || strings.Contains(out, "invalid-private-uri") || strings.Contains(out, "offline lint only") {
			t.Fatalf("native CQL routing %s=%d %s", operation, code, out)
		}
	}
	cs := connectMCP(t, mcpGlobals(map[string]string{"GOMIGRATE_DRIVER": "cassandra", "GOMIGRATE_DSN": "invalid-private-uri"}))
	for _, tool := range []string{"plan", "status", "validate", "apply", "rollback"} {
		env, failed := call(t, cs, tool, nil)
		if !failed || env.Error == nil || env.Error.Code != "invalid_argument" || strings.Contains(env.Error.Message, "private") || !strings.Contains(env.Error.Message, ".cql") {
			t.Fatalf("MCP did not validate selected CQL catalog: %s %+v", tool, env)
		}
	}
	if !reflect.DeepEqual(before, mongoCatalogSnapshot(t)) {
		t.Fatal("refused operation changed authoring files")
	}
}

func TestCassandraSessionSelectorsAndExactCQLView(t *testing.T) {
	s := &cqlSession{name: "Cassandra"}
	for _, req := range []nativeRequest{{Direction: migrate.Up, Target: "1"}, {Direction: migrate.Up, Steps: 1}, {Direction: migrate.Down, Steps: 2}, {Direction: migrate.Down, Target: "0"}, {Direction: migrate.Down, Steps: -1}} {
		if _, err := s.plan(t.Context(), req); !errors.Is(err, migrate.ErrInvalidArgument) || !strings.Contains(err.Error(), "one next version") {
			t.Fatalf("unsupported selector: %v", err)
		}
		if _, err := s.run(t.Context(), req, "reviewed"); !errors.Is(err, migrate.ErrInvalidArgument) {
			t.Fatal(err)
		}
	}
	if _, err := nativeDownRequest(config.CassandraDriver, migrate.DownTarget{Tag: "release"}); !errors.Is(err, migrate.ErrInvalidArgument) || !strings.Contains(err.Error(), "Cassandra") {
		t.Fatal(err)
	}
	var output bytes.Buffer
	p := &printer{w: &output}
	if err := runNativeCommand(t.Context(), p, &session{native: s, dialect: config.CassandraDriver}, nativeRequest{Direction: migrate.Up}, false, false, ""); !errors.Is(err, migrate.ErrInvalidArgument) || !strings.Contains(err.Error(), "--expect-plan") {
		t.Fatal(err)
	}
	plan := cassandra.Plan{ID: strings.Repeat("a", 64), Version: "1", Direction: migrate.Up, Source: "nested/001_events.up.cql", Description: "events", Checksum: strings.Repeat("b", 64), CQL: `CREATE TABLE "app"."events" ("id" uuid PRIMARY KEY) WITH ID = 30000000-0000-4000-8000-000000000001`}
	view := singleSchemaPlan(plan.ID, plan.Direction, describeCQLPlan(cqlrunner.Plan(plan)), plan.CQL)
	if len(view.Migrations) != 1 || !view.Migrations[0].NoTransaction || len(view.Migrations[0].Commands) != 0 || !reflect.DeepEqual(view.Migrations[0].Statements, []string{plan.CQL}) {
		t.Fatalf("incorrect native CQL view: %+v", view)
	}
	encoded, err := json.Marshal(view)
	if err != nil || !strings.Contains(string(encoded), `"no_transaction":true`) {
		t.Fatalf("DDL transaction semantics omitted: %s %v", encoded, err)
	}
	p.planData(view, config.CassandraDriver)
	if !strings.Contains(output.String(), "Native Cassandra CQL preview:") || !strings.Contains(output.String(), plan.CQL+";") {
		t.Fatal(output.String())
	}
	if got := singleSchemaPlan(plan.ID, plan.Direction, migrationJSON{}, ""); len(got.Migrations) != 0 {
		t.Fatalf("no-op plan invented a statement: %+v", got)
	}
}

func TestCassandraClaimMachineShapeAndNilSession(t *testing.T) {
	claim := &cassandra.ClaimStatus{Token: strings.Repeat("a", 32), Version: "1", Direction: "down", Table: "events", BeforeID: "30000000-0000-4000-8000-000000000001"}
	encoded, err := json.Marshal(describeCQLClaim((*cqlrunner.ClaimStatus)(claim)))
	if err != nil || !strings.Contains(string(encoded), `"before_id":`) || strings.Contains(string(encoded), `"expected_id":`) || strings.Contains(string(encoded), `"BeforeID":`) {
		t.Fatalf("incorrect claim shape: %s %v", encoded, err)
	}
	if describeCQLClaim(nil) != nil {
		t.Fatal("clean state invented a claim")
	}
	var s *cqlSession
	if err := s.close(); err != nil {
		t.Fatal(err)
	}
	for _, fn := range []func(context.Context) error{s.validate, s.bootstrap, s.resume} {
		if err := fn(t.Context()); !errors.Is(err, migrate.ErrInvalidArgument) {
			t.Fatal(err)
		}
	}
	if _, err := s.status(t.Context()); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatal(err)
	}
	if err := s.inspectClaim(t.Context(), &printer{}); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatal(err)
	}
}
