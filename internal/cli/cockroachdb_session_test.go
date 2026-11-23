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
	"github.com/go-gen-ecosystem/go-migrate/cockroachdb"
	"github.com/go-gen-ecosystem/go-migrate/internal/config"
)

func cockroachDBCLICatalog(t *testing.T) {
	t.Helper()
	t.Chdir(t.TempDir())
	if err := os.MkdirAll("migrations/nested", 0755); err != nil {
		t.Fatal(err)
	}
	write(t, "migrations/nested/001_events.up.sql", "CREATE TABLE events (id UUID PRIMARY KEY, label STRING NOT NULL)")
	write(t, "migrations/nested/001_events.down.sql", "DROP TABLE events")
}

func TestCockroachDBOfflineCatalogCLIAndMCP(t *testing.T) {
	cockroachDBCLICatalog(t)
	for _, args := range [][]string{{"--driver", "cockroachdb", "lint"}, {"--dsn", "cockroachdb://private-password@not-a-server.invalid/app?gomigrate_schema=public", "lint"}} {
		out, code := runCLI(t, nil, args...)
		if code != ExitOK || !strings.Contains(out, "offline structural validation only") || strings.Contains(out, "private-password") {
			t.Fatalf("offline native catalog=%d %s", code, out)
		}
	}
	write(t, ".gomigrate.yaml", `database:
  driver: cockroachdb
  dsn: cockroachdb://${CRDB_MISSING_USER}:${CRDB_MISSING_PASSWORD}@private.invalid/app?gomigrate_schema=public
  password: ${CRDB_MISSING_PASSWORD}
`)
	var out, stderr bytes.Buffer
	code := Run(t.Context(), "test", []string{"-o", "json", "lint"}, &out, &stderr, func(name string) (string, bool) {
		if strings.HasPrefix(name, "CRDB_MISSING_") {
			t.Fatal("offline lint expanded database credentials")
		}
		return "", false
	})
	envelope := decode(t, out.String())
	var findings findingsJSON
	if err := json.Unmarshal(envelope.Data, &findings); err != nil || code != ExitOK || !envelope.OK || findings.Findings == nil || len(findings.Findings) != 0 {
		t.Fatalf("offline JSON=%d %s %s", code, &out, &stderr)
	}
	cs := connectMCP(t, mcpGlobals(map[string]string{"GOMIGRATE_DRIVER": "cockroachdb"}))
	before := mongoCatalogSnapshot(t)
	if env, failed := call(t, cs, "lint", nil); failed || !env.OK {
		t.Fatalf("native MCP lint=%+v", env)
	}
	if !reflect.DeepEqual(before, mongoCatalogSnapshot(t)) {
		t.Fatal("lint wrote native sources")
	}
	write(t, "migrations/nested/001_events.up.sql", "CREATE TABLE events (id UUID DEFAULT 'private-payload' PRIMARY KEY)")
	if env, failed := call(t, cs, "lint", nil); !failed || env.Error == nil || env.Error.Code != "invalid_argument" || strings.Contains(env.Error.Message, "private-payload") {
		t.Fatalf("MCP certified invalid native source: %+v", env)
	}
	if out, code := runCLI(t, nil, "-o", "json", "lint", "--fail-on", "never"); code != ExitError || decode(t, out).OK || strings.Contains(out, "private-payload") {
		t.Fatalf("invalid native source bypassed lint: %d %s", code, out)
	}
}

func TestCockroachDBSourceAndCommandGuardsBeforeConnection(t *testing.T) {
	cockroachDBCLICatalog(t)
	for _, extra := range [][]string{{"--table", "unused"}, {"--context", "production"}, {"--label", "unused"}, {"--baseline-on-migrate", "1"}, {"--placeholder", "x=private-value"}, {"--cluster", "private-cluster"}, {"--github-source", "owner/repo@" + strings.Repeat("a", 40)}} {
		out, code := runCLI(t, nil, append(append([]string{"--driver", "cockroachdb", "-o", "json"}, extra...), "lint")...)
		if code != ExitError || decode(t, out).OK || strings.Contains(out, "private-value") || strings.Contains(out, "private-cluster") {
			t.Fatalf("unused native option %s accepted/leaked: %d %s", extra[0], code, out)
		}
	}
	before := mongoCatalogSnapshot(t)
	if out, code := runCLI(t, nil, "--driver", "cockroachdb", "-o", "json", "create", "bad_format"); code != ExitError || !strings.Contains(out, "version_description.up.sql") {
		t.Fatalf("generic scaffold used for paired catalog: %d %s", code, out)
	}
	cs := connectMCP(t, mcpGlobals(map[string]string{"GOMIGRATE_DRIVER": "cockroachdb"}))
	if env, failed := call(t, cs, "create_migration", map[string]any{"name": "bad_format", "up": "CREATE TABLE bad (id UUID PRIMARY KEY)"}); !failed || env.Error == nil || !strings.Contains(env.Error.Message, "version_description.up.sql") {
		t.Fatalf("MCP scaffold was not refused: %+v", env)
	}
	if !reflect.DeepEqual(before, mongoCatalogSnapshot(t)) {
		t.Fatal("refused authoring wrote files")
	}
	g := mcpGlobals(nil)
	cfg := config.Default()
	cfg.Database.Driver = config.CockroachDBDriver
	cfg.Database.DSN = "invalid-private-uri"
	for _, operation := range []string{"redo", "repair", "baseline"} {
		if _, err := g.openCockroachDB(t.Context(), cfg, operation); !errors.Is(err, migrate.ErrInvalidArgument) || strings.Contains(err.Error(), "private-uri") {
			t.Fatalf("unsupported operation: %v", err)
		}
	}
	cfg.Migrations.Dir = "missing-catalog"
	for _, operation := range []string{"bootstrap", "inspect-claim", "resume", "cancel-claim"} {
		if _, err := g.openCockroachDB(t.Context(), cfg, operation); !errors.Is(err, config.ErrCockroachDBConfig) {
			t.Fatalf("control consulted catalog: %s %v", operation, err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := g.openCockroachDB(ctx, cfg, "plan"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestCockroachDBNativeSelectorsPreviewAndClaimShape(t *testing.T) {
	s := &cockroachDBSession{}
	for _, req := range []nativeRequest{{Direction: migrate.Up, Target: "1"}, {Direction: migrate.Down, Target: "0"}, {Direction: migrate.Down, Steps: 2}, {Direction: migrate.Up, Steps: 1}} {
		if _, err := s.plan(t.Context(), req); !errors.Is(err, migrate.ErrInvalidArgument) || !strings.Contains(err.Error(), "one next version") {
			t.Fatalf("selector reached native runner: %v", err)
		}
		if _, err := s.run(t.Context(), req, "reviewed"); !errors.Is(err, migrate.ErrInvalidArgument) {
			t.Fatal(err)
		}
	}
	plan := cockroachdb.Plan{ID: strings.Repeat("a", 64), Version: "1", Description: "events", Source: "nested/001_events.up.sql | nested/001_events.down.sql", Checksum: strings.Repeat("b", 64), Direction: migrate.Up, SQL: `CREATE TABLE "Public"."events" ("id" UUID NOT NULL, PRIMARY KEY ("id"))`}
	view := singleSchemaPlan(plan.ID, plan.Direction, describeCockroachDBPlan(plan), plan.SQL)
	if len(view.Migrations) != 1 || view.Migrations[0].NoTransaction || !reflect.DeepEqual(view.Migrations[0].Statements, []string{plan.SQL}) {
		t.Fatalf("exact native plan altered: %+v", view)
	}
	var output bytes.Buffer
	p := &printer{w: &output}
	p.planData(view, config.CockroachDBDriver)
	if !strings.Contains(output.String(), "Native CockroachDB SQL preview:") || !strings.Contains(output.String(), plan.SQL+";") {
		t.Fatal(output.String())
	}
	claim := describeCockroachDBClaim(&cockroachdb.Claim{Token: strings.Repeat("c", 32), Phase: "claimed", Version: "1", Table: "events", SQL: plan.SQL, Direction: migrate.Up, CanCancel: true})
	encoded, err := json.Marshal(claim)
	if err != nil || !strings.Contains(string(encoded), `"direction":"up"`) || !strings.Contains(string(encoded), `"before_oid":0`) || !strings.Contains(string(encoded), `"can_cancel":true`) {
		t.Fatalf("incorrect claim machine shape: %s %v", encoded, err)
	}
	if describeCockroachDBClaim(nil) != nil {
		t.Fatal("clean state invented a claim")
	}
	for _, tc := range []struct {
		err  error
		code string
	}{{cockroachdb.ErrControlState, "cockroachdb_control_state"}, {cockroachdb.ErrDatabase, "cockroachdb_database_unavailable"}, {errors.Join(migrate.ErrDirty, cockroachdb.ErrControlState), "dirty"}, {errors.Join(migrate.ErrCommitOutcomeUnknown, migrate.ErrDirty, cockroachdb.ErrControlState), "commit_outcome_unknown"}} {
		if got := errorCodes(tc.err); len(got) == 0 || got[0] != tc.code {
			t.Fatalf("native outcome classification: %v", got)
		}
	}
}

func TestCockroachDBInitPreservesNativeManualFormat(t *testing.T) {
	t.Chdir(t.TempDir())
	if out, code := runCLI(t, nil, "init", "--init-driver", "cockroachdb"); code != ExitOK || !strings.Contains(out, "version_description.up.sql") || !strings.Contains(out, "gomigrate_schema") {
		t.Fatalf("native init=%d %s", code, out)
	}
	starter, err := os.ReadFile(config.DefaultPath)
	if err != nil || !strings.Contains(string(starter), "gomigrate_schema=public") || !strings.Contains(string(starter), "sslmode=verify-full") || strings.Contains(string(starter), "password:") {
		t.Fatalf("native starter lacks explicit schema/verified TLS or embeds credentials: %v", err)
	}
	cfg, err := config.Load(config.DefaultPath, true, config.Overrides{}, envFunc(nil), config.ForLint)
	if err != nil || cfg.Database.Driver != config.CockroachDBDriver || cfg.Migrations.Table != "" || cfg.Migrations.LockTimeout != 0 {
		t.Fatalf("native init emitted SQL runner options: %+v %v", cfg, err)
	}
	write(t, "migrations/001_events.up.sql", "CREATE TABLE events (id UUID PRIMARY KEY)")
	if out, code := runCLI(t, nil, "lint"); code != ExitOK || !strings.Contains(out, "CockroachDB table SQL catalog") {
		t.Fatalf("initialized native lint=%d %s", code, out)
	}
}
