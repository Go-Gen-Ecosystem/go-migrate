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
	"github.com/go-gen-ecosystem/go-migrate/spanner"
)

func spannerCLICatalog(t *testing.T) {
	t.Helper()
	t.Chdir(t.TempDir())
	if err := os.MkdirAll("migrations/nested", 0755); err != nil {
		t.Fatal(err)
	}
	write(t, "migrations/nested/001_events.up.sql", "CREATE TABLE events (id INT64 NOT NULL, label STRING(MAX)) PRIMARY KEY (id)")
	write(t, "migrations/nested/001_events.down.sql", "DROP TABLE events")
}

func TestSpannerOfflineCatalogCLIAndMCP(t *testing.T) {
	spannerCLICatalog(t)
	for _, args := range [][]string{{"--driver", "spanner", "lint"}, {"--dsn", "spanner://projects/private-password/instances/local/databases/offline", "lint"}} {
		out, code := runCLI(t, nil, args...)
		if code != ExitOK || !strings.Contains(out, "offline structural validation only") || strings.Contains(out, "private-password") {
			t.Fatalf("offline native catalog=%d %s", code, out)
		}
	}
	write(t, ".gomigrate.yaml", `database:
  driver: spanner
  dsn: spanner://projects/${SPANNER_MISSING_PROJECT}/instances/local/databases/offline
  password: ${SPANNER_MISSING_PASSWORD}
`)
	var out, stderr bytes.Buffer
	code := Run(t.Context(), "test", []string{"-o", "json", "lint"}, &out, &stderr, func(name string) (string, bool) {
		if strings.HasPrefix(name, "SPANNER_MISSING_") {
			t.Fatal("offline lint expanded database credentials")
		}
		return "", false
	})
	envelope := decode(t, out.String())
	var findings findingsJSON
	if err := json.Unmarshal(envelope.Data, &findings); err != nil || code != ExitOK || !envelope.OK || findings.Findings == nil || len(findings.Findings) != 0 {
		t.Fatalf("offline JSON=%d %s %s", code, &out, &stderr)
	}
	cs := connectMCP(t, mcpGlobals(map[string]string{"GOMIGRATE_DRIVER": "spanner"}))
	before := mongoCatalogSnapshot(t)
	if env, failed := call(t, cs, "lint", nil); failed || !env.OK {
		t.Fatalf("native MCP lint=%+v", env)
	}
	if !reflect.DeepEqual(before, mongoCatalogSnapshot(t)) {
		t.Fatal("lint wrote native sources")
	}
	write(t, "migrations/nested/001_events.up.sql", "CREATE TABLE events (id INT64 DEFAULT 5) PRIMARY KEY (id) /* private-payload */")
	if env, failed := call(t, cs, "lint", nil); !failed || env.Error == nil || env.Error.Code != "invalid_argument" || strings.Contains(env.Error.Message, "private-payload") {
		t.Fatalf("MCP certified invalid native source: %+v", env)
	}
	if out, code := runCLI(t, nil, "-o", "json", "lint", "--fail-on", "never"); code != ExitError || decode(t, out).OK || strings.Contains(out, "private-payload") {
		t.Fatalf("invalid native source bypassed lint: %d %s", code, out)
	}
}

func TestSpannerModeAndUnusedCommandGuards(t *testing.T) {
	spannerCLICatalog(t)
	for _, flag := range []string{"--preserve-ddl", "--preserve-ddl=false"} {
		for _, args := range [][]string{{"--driver", "sqlite", "lint"}, {"--driver", "spanner", "down"}, {"--driver", "spanner", "bootstrap"}, {"--driver", "spanner", "inspect-claim"}, {"--driver", "spanner", "resume"}, {"--driver", "spanner", "create", "invalid"}, {"init", "--init-driver", "spanner"}, {"--driver", "sqlite", "mcp"}} {
			args = append([]string{"-o", "json", flag}, args...)
			out, code := runCLI(t, nil, args...)
			if code != ExitError || decode(t, out).Error.Code != "invalid_argument" || !strings.Contains(out, "--preserve-ddl") {
				t.Fatalf("ignored mode %v: %d %s", args, code, out)
			}
		}
	}
	for _, args := range [][]string{{"--driver", "spanner", "--preserve-ddl", "lint"}, {"--driver", "spanner", "lint"}} {
		if out, code := runCLI(t, nil, args...); code != ExitOK {
			t.Fatalf("mode lint=%d %s", code, out)
		}
	}
	before := mongoCatalogSnapshot(t)
	for _, args := range [][]string{{"-o", "json", "--driver", "spanner", "create", "invalid"}, {"-o", "json", "init", "--init-driver", "spanner"}} {
		if out, code := runCLI(t, nil, args...); code != ExitError || !strings.Contains(out, "version_description.up.sql") {
			t.Fatalf("native scaffold=%d %s", code, out)
		}
	}
	cs := connectMCP(t, mcpGlobals(map[string]string{"GOMIGRATE_DRIVER": "spanner"}))
	if env, failed := call(t, cs, "create_migration", map[string]any{"name": "invalid", "up": "CREATE TABLE x (id INT64) PRIMARY KEY(id)"}); !failed || env.Error == nil {
		t.Fatalf("MCP scaffold accepted: %+v", env)
	}
	if !reflect.DeepEqual(before, mongoCatalogSnapshot(t)) {
		t.Fatal("refused command changed files")
	}
}

func TestSpannerSessionCompositionGuards(t *testing.T) {
	spannerCLICatalog(t)
	g := &globals{}
	cfg := config.Config{Database: config.Database{Driver: config.SpannerDriver}, Migrations: config.Migrations{Dir: "migrations"}}
	for _, args := range [][]string{{"--table", "unused"}, {"--context", "unused"}, {"--placeholder", "x=private-value"}, {"--cluster", "unused"}} {
		out, code := runCLI(t, nil, append(append([]string{"--driver", "spanner", "-o", "json"}, args...), "lint")...)
		if code != ExitError || decode(t, out).Error.Code != "invalid_argument" || strings.Contains(out, "private-value") {
			t.Fatalf("unused %s: %d %s", args[0], code, out)
		}
	}
	write(t, ".gomigrate.yaml", "database:\n  driver: spanner\n  dsn: invalid-private-target\nmigrations:\n  dir: ${SPANNER_UNUSED_DIR}\n  placeholders:\n    private: ${SPANNER_UNUSED_VALUE}\n")
	for _, op := range []string{"bootstrap", "inspect-claim", "resume"} {
		out, code := runCLI(t, nil, "-o", "json", op)
		if code != ExitError || decode(t, out).Error.Code != "invalid_argument" || strings.Contains(out, "SPANNER_UNUSED") || strings.Contains(out, "invalid-private-target") {
			t.Fatalf("source-free %s: %d %s", op, code, out)
		}
	}
	cfg.Migrations.Dir = "missing-catalog"
	for _, op := range []string{"bootstrap", "inspect-claim", "resume"} {
		_, err := g.openSpanner(t.Context(), cfg, op)
		if !errors.Is(err, config.ErrSpannerConfig) {
			t.Fatalf("%s touched missing source before config validation: %v", op, err)
		}
	}
	for _, op := range []string{"cancel-claim", "redo", "repair", "receipt", "baseline"} {
		if _, err := g.openSpanner(t.Context(), cfg, op); !errors.Is(err, migrate.ErrInvalidArgument) {
			t.Fatalf("unsupported %s: %v", op, err)
		}
	}
	s := &spannerSession{}
	for _, req := range []nativeRequest{{Direction: migrate.Up, Steps: 1}, {Direction: migrate.Down, Steps: 2}, {Direction: migrate.Up, Target: "1"}} {
		if _, err := s.plan(t.Context(), req); !errors.Is(err, migrate.ErrInvalidArgument) {
			t.Fatal(err)
		}
		if _, err := s.run(t.Context(), req, "approved"); !errors.Is(err, migrate.ErrInvalidArgument) {
			t.Fatal(err)
		}
	}
	calls := 0
	s.cleanup = func() { calls++ }
	if err := s.close(); err != nil || calls != 1 {
		t.Fatalf("cleanup: %d %v", calls, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := g.openSpanner(ctx, cfg, "up"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestSpannerPlanUsesExactSQLAndInstalledMode(t *testing.T) {
	for _, mode := range []spanner.OwnershipMode{spanner.Marked, spanner.PreserveDDL} {
		plan := spanner.Plan{ID: "approved", Version: "1", Direction: migrate.Up, SQL: "EXACT REVIEWED SQL", Mode: mode, Warning: "ownership warning"}
		view := describeSpannerPreview(plan)
		if view.OwnershipMode != string(mode) || view.Warning != plan.Warning || len(view.Migrations) != 1 || !view.Migrations[0].NoTransaction || !reflect.DeepEqual(view.Migrations[0].Statements, []string{plan.SQL}) {
			t.Fatalf("preview=%+v", view)
		}
	}
	if view := describeSpannerPreview(spanner.Plan{Direction: migrate.Up}); view.Warning != "" || view.OwnershipMode != "" {
		t.Fatalf("no-op policy=%+v", view)
	}
	g := &globals{preserveDDL: true}
	if g.spannerMode() != spanner.PreserveDDL {
		t.Fatal("operator mode lost")
	}
}

func TestSpannerUnknownHistoryNeverReportsClean(t *testing.T) {
	for _, jsonMode := range []bool{false, true} {
		var output bytes.Buffer
		p := &printer{w: &output, json: jsonMode, command: "inspect-claim"}
		err := emitSpannerClaim(p, nil, spanner.ErrControlState)
		if !errors.Is(err, spanner.ErrControlState) || output.Len() != 0 {
			t.Fatalf("unreadable history claimed success: %v %q", err, output.String())
		}
		claim := &spanner.ClaimStatus{PlanID: "approved", OperationID: "durable", State: spanner.Unknown}
		err = emitSpannerClaim(p, claim, migrate.ErrDirty)
		if !errors.Is(err, migrate.ErrDirty) {
			t.Fatal(err)
		}
		if jsonMode {
			var attached dataError
			if !errors.As(err, &attached) {
				t.Fatalf("durable claim lost error data: %v", err)
			}
		} else if !strings.Contains(output.String(), "durable") || strings.Contains(output.String(), "No unresolved") {
			t.Fatalf("known unknown claim missing: %s", &output)
		}
	}
}
