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
	"github.com/go-gen-ecosystem/go-migrate/internal/config"
	"github.com/go-gen-ecosystem/go-migrate/yugabytedb"
)

func yugabyteDBCLICatalog(t *testing.T) {
	t.Helper()
	t.Chdir(t.TempDir())
	if err := os.MkdirAll("migrations/nested", 0755); err != nil {
		t.Fatal(err)
	}
	write(t, "migrations/nested/001_events.up.sql", "CREATE TABLE events (id UUID PRIMARY KEY, label TEXT NOT NULL)")
	write(t, "migrations/nested/001_events.down.sql", "DROP TABLE events")
}

func TestYugabyteDBOfflineCatalogCLIAndMCP(t *testing.T) {
	yugabyteDBCLICatalog(t)
	for _, args := range [][]string{{"--driver", "yugabytedb", "lint"}, {"--dsn", "yugabytedb://private-password@not-a-server.invalid/app?gomigrate_schema=public", "lint"}} {
		out, code := runCLI(t, nil, args...)
		if code != ExitOK || !strings.Contains(out, "YugabyteDB YSQL table catalog") || !strings.Contains(out, "offline structural validation only") || strings.Contains(out, "private-password") {
			t.Fatalf("offline YSQL catalog=%d %s", code, out)
		}
	}
	write(t, config.DefaultPath, "database:\n  driver: yugabytedb\n  dsn: yugabytedb://${YSQL_UNUSED_USER}:${YSQL_UNUSED_PASSWORD}@private.invalid/app?gomigrate_schema=public\n  password: ${YSQL_UNUSED_PASSWORD}\n")
	var out, stderr bytes.Buffer
	code := Run(t.Context(), "test", []string{"-o", "json", "lint"}, &out, &stderr, func(name string) (string, bool) {
		if strings.HasPrefix(name, "YSQL_UNUSED_") {
			t.Fatal("offline lint expanded database credentials")
		}
		return "", false
	})
	env := decode(t, out.String())
	var findings findingsJSON
	if json.Unmarshal(env.Data, &findings) != nil || code != ExitOK || !env.OK || findings.Findings == nil || len(findings.Findings) != 0 {
		t.Fatalf("offline JSON=%d %s %s", code, &out, &stderr)
	}
	cs := connectMCP(t, mcpGlobals(map[string]string{config.EnvDriver: config.YugabyteDBDriver}))
	before := mongoCatalogSnapshot(t)
	if env, failed := call(t, cs, "lint", nil); failed || !env.OK {
		t.Fatalf("MCP lint=%+v", env)
	}
	if !reflect.DeepEqual(before, mongoCatalogSnapshot(t)) {
		t.Fatal("offline lint changed native sources")
	}
	// The normal CLI/MCP composition must select YSQL's own physical profile.
	for _, statement := range []string{"CREATE TABLE events (id INT64 PRIMARY KEY)", "CREATE TABLE events (id UUID PRIMARY KEY,label STRING)", "CREATE TABLE events (id UUID DEFAULT 'private-payload' PRIMARY KEY)"} {
		write(t, "migrations/nested/001_events.up.sql", statement)
		if env, failed := call(t, cs, "lint", nil); !failed || env.Error == nil || env.Error.Code != "invalid_argument" || strings.Contains(env.Error.Message, "private-payload") {
			t.Fatalf("MCP accepted another native profile or exposed SQL: %+v", env)
		}
		if out, code := runCLI(t, nil, "--driver", "yugabytedb", "-o", "json", "lint", "--fail-on", "never"); code != ExitError || decode(t, out).OK || strings.Contains(out, "private-payload") {
			t.Fatalf("CLI bypassed YSQL structural validation: %d %s", code, out)
		}
	}
}

func TestYugabyteDBSourceAndOperationGuards(t *testing.T) {
	yugabyteDBCLICatalog(t)
	for _, extra := range [][]string{{"--table", "unused"}, {"--context", "production"}, {"--label", "unused"}, {"--baseline-on-migrate", "1"}, {"--placeholder", "x=private-value"}, {"--cluster", "private-cluster"}, {"--preserve-ddl=false"}, {"--github-source", "owner/repo@" + strings.Repeat("a", 40)}} {
		out, code := runCLI(t, nil, append(append([]string{"--driver", "yugabytedb", "-o", "json"}, extra...), "lint")...)
		if code != ExitError || decode(t, out).Error.Code != "invalid_argument" || strings.Contains(out, "private-value") || strings.Contains(out, "private-cluster") {
			t.Fatalf("unused %v: %d %s", extra, code, out)
		}
	}
	before := mongoCatalogSnapshot(t)
	if out, code := runCLI(t, nil, "--driver", "yugabytedb", "-o", "json", "create", "bad_format"); code != ExitError || !strings.Contains(out, "version_description.up.sql") {
		t.Fatalf("generic scaffold=%d %s", code, out)
	}
	cs := connectMCP(t, mcpGlobals(map[string]string{config.EnvDriver: config.YugabyteDBDriver}))
	if env, failed := call(t, cs, "create_migration", map[string]any{"name": "bad_format", "up": "CREATE TABLE x (id UUID PRIMARY KEY)"}); !failed || env.Error == nil || !strings.Contains(env.Error.Message, "version_description.up.sql") {
		t.Fatalf("MCP scaffold=%+v", env)
	}
	if !reflect.DeepEqual(before, mongoCatalogSnapshot(t)) {
		t.Fatal("refused scaffold wrote files")
	}
	g := mcpGlobals(nil)
	cfg := config.Config{Database: config.Database{Driver: config.YugabyteDBDriver, DSN: "invalid-private-uri"}, Migrations: config.Migrations{Dir: "missing-catalog"}}
	for _, op := range []string{"redo", "repair", "baseline", "cancel-claim", "receipt", "tag", "mark-applied"} {
		if _, err := g.openYugabyteDB(t.Context(), cfg, op); !errors.Is(err, migrate.ErrInvalidArgument) || strings.Contains(err.Error(), "private-uri") {
			t.Fatalf("unsupported %s: %v", op, err)
		}
	}
	for _, op := range []string{"bootstrap", "inspect-claim", "resume"} {
		if _, err := g.openYugabyteDB(t.Context(), cfg, op); !errors.Is(err, config.ErrYugabyteDBConfig) {
			t.Fatalf("control consulted missing catalog: %s %v", op, err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := g.openYugabyteDB(ctx, cfg, "plan"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	var nilContext context.Context
	if _, err := g.openYugabyteDB(nilContext, cfg, "plan"); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatal(err)
	}
	write(t, config.DefaultPath, "database:\n  driver: yugabytedb\n  dsn: invalid-private-target\nmigrations:\n  dir: ${YSQL_UNUSED_DIR}\n  placeholders:\n    private: ${YSQL_UNUSED_VALUE}\n")
	for _, args := range [][]string{{"bootstrap"}, {"inspect-claim"}, {"resume", "--token", strings.Repeat("a", 32)}} {
		out, code := runCLI(t, nil, append([]string{"-o", "json"}, args...)...)
		if code != ExitError || decode(t, out).Error.Code != "invalid_argument" || strings.Contains(out, "YSQL_UNUSED") || strings.Contains(out, "invalid-private-target") {
			t.Fatalf("source-free %v: %d %s", args, code, out)
		}
	}
}

func TestYugabyteDBSelectorsExactPreviewAndClaimEvidence(t *testing.T) {
	s := &yugabyteDBSession{}
	for _, req := range []nativeRequest{{Direction: migrate.Up, Target: "1"}, {Direction: migrate.Down, Target: "0"}, {Direction: migrate.Down, Steps: 2}, {Direction: migrate.Up, Steps: 1}, {Direction: migrate.Direction(99)}, {Direction: migrate.Down, Steps: -1}} {
		if _, err := s.plan(t.Context(), req); !errors.Is(err, migrate.ErrInvalidArgument) || !strings.Contains(err.Error(), "one next version") {
			t.Fatalf("selector reached runner: %v", err)
		}
		if _, err := s.run(t.Context(), req, "reviewed"); !errors.Is(err, migrate.ErrInvalidArgument) {
			t.Fatal(err)
		}
	}
	plan := yugabytedb.Plan{ID: strings.Repeat("a", 64), Version: "1", Description: "events", Source: "001_events.up.sql | 001_events.down.sql", Checksum: strings.Repeat("b", 64), Direction: migrate.Up, SQL: `CREATE TABLE "public"."events" ("id" pg_catalog."uuid" NOT NULL,CONSTRAINT "gm_own_marker" PRIMARY KEY ("id"))`}
	view := singleSchemaPlan(plan.ID, plan.Direction, describeYugabyteDBPlan(plan), plan.SQL)
	if len(view.Migrations) != 1 || !view.Migrations[0].NoTransaction || !reflect.DeepEqual(view.Migrations[0].Statements, []string{plan.SQL}) {
		t.Fatalf("native preview altered: %+v", view)
	}
	var output bytes.Buffer
	p := &printer{w: &output}
	p.planData(view, config.YugabyteDBDriver)
	if !strings.Contains(output.String(), "Native YugabyteDB YSQL preview:") || !strings.Contains(output.String(), plan.SQL+";") {
		t.Fatal(output.String())
	}
	if describeYugabyteDBClaim(nil) != nil {
		t.Fatal("invented clean claim")
	}
	for _, jsonMode := range []bool{false, true} {
		output.Reset()
		p := &printer{w: &output, json: jsonMode, command: "inspect-claim"}
		if err := emitYugabyteDBClaim(p, nil, yugabytedb.ErrControlState); !errors.Is(err, yugabytedb.ErrControlState) || output.Len() != 0 {
			t.Fatalf("unknown history reported clean: %v %s", err, &output)
		}
		claim := &yugabytedb.Claim{Token: strings.Repeat("c", 32), PlanID: plan.ID, Version: "1", Direction: migrate.Up, Table: "events", SQL: plan.SQL, Marker: "owned"}
		err := emitYugabyteDBClaim(p, claim, errors.Join(migrate.ErrDirty, yugabytedb.ErrEvidence))
		if !errors.Is(err, migrate.ErrDirty) {
			t.Fatal(err)
		}
		if jsonMode {
			var attached dataError
			if !errors.As(err, &attached) {
				t.Fatal("durable claim omitted from failed inspection")
			}
			encoded, err := json.Marshal(errEnvelope("inspect-claim", err))
			if err != nil || !strings.Contains(string(encoded), `"dirty":true`) || !strings.Contains(string(encoded), `"observed":false`) || strings.Contains(string(encoded), `"dirty":false`) {
				t.Fatalf("unknown observation: %s %v", encoded, err)
			}
		} else if !strings.Contains(output.String(), claim.Token) || strings.Contains(output.String(), "No unresolved") {
			t.Fatal(output.String())
		}
	}
	if _, ok := any(s).(nativeClaimCanceler); ok {
		t.Fatal("YSQL exposed unsupported claim cancellation")
	}
}

func TestYugabyteDBOutcomeCodesAndNativeInit(t *testing.T) {
	for _, tc := range []struct {
		err  error
		code string
	}{
		{yugabytedb.ErrControlState, "yugabytedb_control_state"}, {yugabytedb.ErrEvidence, "yugabytedb_schema_unverified"}, {yugabytedb.ErrDatabase, "yugabytedb_database_unavailable"},
		{errors.Join(migrate.ErrDirty, yugabytedb.ErrEvidence), "dirty"}, {errors.Join(migrate.ErrCommitOutcomeUnknown, migrate.ErrDirty, yugabytedb.ErrDatabase), "commit_outcome_unknown"},
	} {
		if codes := errorCodes(tc.err); len(codes) == 0 || codes[0] != tc.code {
			t.Fatalf("outcome codes=%v", codes)
		}
	}
	t.Chdir(t.TempDir())
	if out, code := runCLI(t, nil, "init", "--init-driver", "yugabytedb"); code != ExitOK || !strings.Contains(out, "version_description.up.sql") || !strings.Contains(out, "gomigrate_schema") {
		t.Fatalf("init=%d %s", code, out)
	}
	starter, err := os.ReadFile(config.DefaultPath)
	if err != nil || !strings.Contains(string(starter), "yugabytedb://localhost:5433/") || !strings.Contains(string(starter), "gomigrate_schema=public") || !strings.Contains(string(starter), "sslmode=verify-full") || strings.Contains(string(starter), "password:") {
		t.Fatalf("native starter=%s %v", starter, err)
	}
	cfg, err := config.Load(config.DefaultPath, true, config.Overrides{}, envFunc(nil), config.ForLint)
	if err != nil || cfg.Database.Driver != config.YugabyteDBDriver || cfg.Migrations.Table != "" || cfg.Migrations.LockTimeout != 0 {
		t.Fatalf("native config=%+v %v", cfg, err)
	}
	write(t, "migrations/001_events.up.sql", "CREATE TABLE events (id UUID PRIMARY KEY)")
	if out, code := runCLI(t, nil, "lint"); code != ExitOK || !strings.Contains(out, "YugabyteDB YSQL") {
		t.Fatalf("initialized lint=%d %s", code, out)
	}
}
