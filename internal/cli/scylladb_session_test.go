// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"reflect"
	"strings"
	"testing"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/config"
	"github.com/go-gen-ecosystem/go-migrate/internal/cqlrunner"
	"github.com/go-gen-ecosystem/go-migrate/scylladb"
)

func TestScyllaDBOfflineCLIAndMCPUseProductCatalog(t *testing.T) {
	cassandraCLICatalog(t)
	// DESC is legal ScyllaDB6.2 CQL and reserved by the Apache profile. This proves
	// real product routing rather than merely renaming Cassandra output.
	write(t, "migrations/nested/001_events.up.cql", "CREATE TABLE desc (id uuid PRIMARY KEY, title text)")
	write(t, "migrations/nested/001_events.down.cql", "DROP TABLE desc")
	for _, args := range [][]string{{"--driver", "scylladb", "lint"}, {"--dsn", "scylladbs://user:private-password@not-a-server.invalid/keyspace", "lint"}} {
		out, code := runCLI(t, nil, args...)
		if code != ExitOK || !strings.Contains(out, "ScyllaDB CQL catalog is valid") || strings.Contains(out, "private-password") {
			t.Fatalf("offlineScylla %d %s", code, out)
		}
	}
	if out, code := runCLI(t, nil, "--driver", "cassandra", "-o", "json", "lint"); code != ExitError || decode(t, out).Error.Code != "invalid_argument" {
		t.Fatalf("Apache profile was broadened: %d %s", code, out)
	}
	cs := connectMCP(t, mcpGlobals(map[string]string{"GOMIGRATE_DRIVER": "scylladb"}))
	before := mongoCatalogSnapshot(t)
	env, failed := call(t, cs, "lint", nil)
	var data struct {
		Findings []json.RawMessage `json:"findings"`
	}
	if failed || !env.OK || json.Unmarshal(env.Data, &data) != nil || data.Findings == nil || len(data.Findings) != 0 {
		t.Fatalf("native MCP lint shape %+v", env)
	}
	if !reflect.DeepEqual(before, mongoCatalogSnapshot(t)) {
		t.Fatal("offline lint wrote files")
	}
	write(t, "migrations/nested/001_events.up.cql", "INSERT INTO desc (title) VALUES ('private-cql-value')")
	if env, failed := call(t, cs, "lint", nil); !failed || env.Error == nil || env.Error.Code != "invalid_argument" || strings.Contains(env.Error.Message, "private-cql-value") {
		t.Fatalf("unsupported CQL admitted/leaked: %+v", env)
	}
	if out, code := runCLI(t, nil, "--driver", "scylladb", "-o", "json", "lint", "--fail-on", "never"); code != ExitError || decode(t, out).OK || strings.Contains(out, "private-cql-value") {
		t.Fatalf("invalid native source bypassed threshold %d %s", code, out)
	}
}

func TestScyllaDBOfflineCredentialsOptionsAndScaffolding(t *testing.T) {
	cassandraCLICatalog(t)
	write(t, ".gomigrate.yaml", `database:
  driver: scylladb
  dsn: scylladbs://${SCYLLA_UNUSED_USER}:${SCYLLA_UNUSED_PASSWORD}@not-a-server.invalid/keyspace
  name: ${SCYLLA_UNUSED_KEYSPACE}
  password: ${SCYLLA_UNUSED_PASSWORD}
`)
	var out, stderr bytes.Buffer
	code := Run(t.Context(), "test", []string{"lint"}, &out, &stderr, func(key string) (string, bool) {
		if strings.HasPrefix(key, "SCYLLA_UNUSED_") {
			t.Fatalf("offline lint expanded %s", key)
		}
		return "", false
	})
	if code != ExitOK || !strings.Contains(out.String(), "ScyllaDB CQL catalog is valid") {
		t.Fatalf("offline %d %s %s", code, &out, &stderr)
	}
	for _, flags := range [][]string{{"--cluster", "private-selector"}, {"--table", "unused"}, {"--context", "production"}, {"--label", "production"}, {"--placeholder", "key=private-value"}, {"--baseline-on-migrate", "1"}, {"--github-source", "owner/repo@" + strings.Repeat("a", 40)}} {
		args := append([]string{"--driver", "scylladb", "-o", "json"}, flags...)
		text, code := runCLI(t, nil, append(args, "lint")...)
		if code != ExitError || decode(t, text).Error.Code != "invalid_argument" || strings.Contains(text, "private-value") || strings.Contains(text, "private-selector") {
			t.Fatalf("unused option %s: %d %s", flags[0], code, text)
		}
	}
	// Remove only the owned config fixture so authoring refusal is observed before
	// unrelated credential interpolation, and preserve all catalog files.
	if err := os.Remove(config.DefaultPath); err != nil {
		t.Fatal(err)
	}
	before := mongoCatalogSnapshot(t)
	for _, command := range [][]string{{"create", "not_sql"}, {"init", "--init-driver", "scylladb"}} {
		text, code := runCLI(t, nil, append([]string{"--driver", "scylladb", "-o", "json"}, command...)...)
		if code != ExitError || decode(t, text).Error.Code != "invalid_argument" || !strings.Contains(text, ".up.cql") || !strings.Contains(text, "--driver scylladb") {
			t.Fatalf("scaffold %d %s", code, text)
		}
	}
	cs := connectMCP(t, mcpGlobals(map[string]string{"GOMIGRATE_DRIVER": "scylladb"}))
	if env, failed := call(t, cs, "create_migration", map[string]any{"name": "not_sql", "up": cliCassandraTable}); !failed || env.Error == nil || env.Error.Code != "invalid_argument" || !strings.Contains(env.Error.Message, ".up.cql") {
		t.Fatal(env)
	}
	if !reflect.DeepEqual(before, mongoCatalogSnapshot(t)) {
		t.Fatal("refused authoring changed source")
	}
}

func TestScyllaDBSessionGuardsSourceFreeControlsAndNativeRouting(t *testing.T) {
	cassandraCLICatalog(t)
	g := mcpGlobals(nil)
	cfg := config.Default()
	cfg.Database.Driver, cfg.Database.DSN = config.ScyllaDBDriver, "invalid-private-uri"
	for _, op := range []string{"cancel-claim", "redo", "repair", "baseline"} {
		if _, err := g.openCQL(t.Context(), cfg, op); !errors.Is(err, migrate.ErrInvalidArgument) || !strings.Contains(err.Error(), "ScyllaDB") || strings.Contains(err.Error(), "private-uri") {
			t.Fatal(op, err)
		}
	}
	cfg.Migrations.Table = "unused"
	if _, err := g.openCQL(t.Context(), cfg, "plan"); !errors.Is(err, migrate.ErrInvalidArgument) || !strings.Contains(err.Error(), "local files") {
		t.Fatal(err)
	}
	cfg.Migrations.Table = ""
	cfg.Migrations.Dir = "missing-catalog"
	if _, err := g.openCQL(t.Context(), cfg, "plan"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	g.source = &selectedSource{option: func(context.Context) migrate.Option {
		t.Fatal("source-free control loaded old remote source")
		return nil
	}}
	for _, op := range []string{"bootstrap", "inspect-claim", "resume"} {
		if _, err := g.openCQL(t.Context(), cfg, op); !errors.Is(err, config.ErrScyllaDBConfig) || strings.Contains(err.Error(), "private-uri") {
			t.Fatal(op, err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := g.openCQL(ctx, cfg, "plan"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	write(t, "migrations/nested/001_events.up.cql", "INSERT INTO events (title) VALUES ('private-source')")
	for _, op := range []string{"up", "down", "status", "validate"} {
		out, code := runCLI(t, nil, "--driver", "scylladb", "--dsn", "invalid-private-uri", "-o", "json", op)
		if code != ExitError || decode(t, out).Error.Code != "invalid_argument" || strings.Contains(out, "private-source") || strings.Contains(out, "private-uri") {
			t.Fatalf("native routing %s %d %s", op, code, out)
		}
	}
	cs := connectMCP(t, mcpGlobals(map[string]string{"GOMIGRATE_DRIVER": "scylladb", "GOMIGRATE_DSN": "invalid-private-uri"}))
	for _, tool := range []string{"plan", "status", "validate", "apply", "rollback"} {
		if env, failed := call(t, cs, tool, nil); !failed || env.Error == nil || env.Error.Code != "invalid_argument" || !strings.Contains(env.Error.Message, ".cql") || strings.Contains(env.Error.Message, "private") {
			t.Fatal(tool, env)
		}
	}
}

func TestScyllaDBSharedSessionSelectorsAndOutput(t *testing.T) {
	s := &cqlSession{name: "ScyllaDB"}
	for _, req := range []nativeRequest{{Direction: migrate.Up, Target: "1"}, {Direction: migrate.Up, Steps: 1}, {Direction: migrate.Down, Steps: 2}, {Direction: migrate.Down, Target: "0"}} {
		if _, err := s.plan(t.Context(), req); !errors.Is(err, migrate.ErrInvalidArgument) || !strings.Contains(err.Error(), "ScyllaDB") {
			t.Fatal(err)
		}
		if _, err := s.run(t.Context(), req, "reviewed"); !errors.Is(err, migrate.ErrInvalidArgument) {
			t.Fatal(err)
		}
	}
	if _, err := nativeDownRequest(config.ScyllaDBDriver, migrate.DownTarget{Tag: "tag"}); !errors.Is(err, migrate.ErrInvalidArgument) || !strings.Contains(err.Error(), "ScyllaDB") {
		t.Fatal(err)
	}
	plan := scylladb.Plan{ID: strings.Repeat("a", 64), Version: "1", Direction: migrate.Up, Description: "events", Source: "nested/001_events.up.cql", Checksum: strings.Repeat("b", 64), CQL: `CREATE TABLE "ks"."events" ("id" uuid, PRIMARY KEY ("id")) WITH ID = 30000000-0000-4000-8000-000000000001`}
	view := singleSchemaPlan(plan.ID, plan.Direction, describeCQLPlan(cqlrunner.Plan(plan)), plan.CQL)
	raw, err := json.Marshal(view)
	if err != nil || !strings.Contains(string(raw), `"no_transaction":true`) || !reflect.DeepEqual(view.Migrations[0].Statements, []string{plan.CQL}) {
		t.Fatal(view, err)
	}
	var out bytes.Buffer
	p := &printer{w: &out}
	p.planData(view, config.ScyllaDBDriver)
	if !strings.Contains(out.String(), "Native ScyllaDB CQL preview:") || !strings.Contains(out.String(), plan.CQL+";") {
		t.Fatal(out.String())
	}
	if err := runNativeCommand(t.Context(), p, &session{native: s, dialect: config.ScyllaDBDriver}, nativeRequest{Direction: migrate.Up}, false, false, ""); !errors.Is(err, migrate.ErrInvalidArgument) || !strings.Contains(err.Error(), "--expect-plan") {
		t.Fatal(err)
	}
}

func TestScyllaDBSourceFreeControlsThroughPublicCLI(t *testing.T) {
	cassandraCLICatalog(t)
	write(t, config.DefaultPath, `database:
  driver: scylladb
  dsn: invalid-private-uri
migrations:
  dir: ${SCYLLA_UNUSED_RECOVERY_DIR}
  placeholders:
    unused: ${SCYLLA_UNUSED_RECOVERY_VALUE}
`)
	before := mongoCatalogSnapshot(t)
	for _, operation := range []string{"bootstrap", "inspect-claim", "resume"} {
		var out, stderr bytes.Buffer
		code := Run(t.Context(), "test", []string{"-o", "json", "--github-source", "owner/repo@" + strings.Repeat("a", 40), operation}, &out, &stderr, func(key string) (string, bool) {
			if strings.HasPrefix(key, "SCYLLA_UNUSED_RECOVERY_") {
				t.Fatalf("%s expanded irrelevant source option %s", operation, key)
			}
			return "", false
		})
		if code != ExitError || decode(t, out.String()).Error.Code != "invalid_argument" || strings.Contains(out.String()+stderr.String(), "invalid-private-uri") || strings.Contains(out.String(), "local files") {
			t.Fatalf("%s did not reach sanitized source-free config guard: %d %s %s", operation, code, &out, &stderr)
		}
	}
	if !reflect.DeepEqual(before, mongoCatalogSnapshot(t)) {
		t.Fatal("source-free controls wrote authoring files")
	}
}
