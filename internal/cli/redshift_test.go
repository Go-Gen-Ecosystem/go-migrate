// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/config"
	"github.com/go-gen-ecosystem/go-migrate/redshift"
)

func redshiftCLISource(t *testing.T) {
	t.Helper()
	t.Chdir(t.TempDir())
	if err := os.MkdirAll("migrations", 0755); err != nil {
		t.Fatal(err)
	}
	write(t, "migrations/001_events.sql", "-- +migrate Up\nTRUNCATE TABLE events;\n-- +migrate Down\nSELECT 1;")
}

func TestRedshiftOfflineCLILintWithoutConnectionCredentials(t *testing.T) {
	redshiftCLISource(t)
	for _, args := range [][]string{{"--driver", "redshift"}, {"--dsn", "redshift://private-password@not-a-server.invalid/dev"}} {
		out, code := runCLI(t, nil, append(args, "lint", "--fail-on", "warning")...)
		if code != ExitLint || !strings.Contains(out, "truncate") || strings.Contains(out, "private-password") {
			t.Fatalf("Redshift offline lint=%d %s", code, out)
		}
	}
	write(t, ".gomigrate.yaml", "database:\n  dsn: redshift://${REDSHIFT_MISSING_USER}:${REDSHIFT_MISSING_PASSWORD}@private.invalid/dev\n  password: ${REDSHIFT_MISSING_PASSWORD}\n")
	var output, stderr bytes.Buffer
	code := Run(t.Context(), "test", []string{"-o", "json", "lint", "--fail-on", "warning"}, &output, &stderr, func(name string) (string, bool) {
		if strings.HasPrefix(name, "REDSHIFT_MISSING_") {
			t.Fatal("offline lint expanded database credentials")
		}
		return "", false
	})
	env := decode(t, output.String())
	var data findingsJSON
	if err := json.Unmarshal(env.Data, &data); err != nil || code != ExitLint || !env.OK {
		t.Fatalf("offline Redshift JSON=%d %s %s: %v", code, &output, &stderr, err)
	}
	found := false
	for _, finding := range data.Findings {
		if finding.Rule == "truncate" && finding.Source == "001_events.sql" {
			found = true
		}
	}
	if !found {
		t.Fatalf("TRUNCATE did not reach generic production lint: %+v", data)
	}
	if out, code := runCLI(t, nil, "--driver", "redshift", "-o", "github", "lint", "--fail-on", "never"); code != ExitOK || !strings.Contains(out, "file=migrations/001_events.sql") {
		t.Fatalf("Redshift annotations=%d %s", code, out)
	}
}

func TestRedshiftMCPAndCLIRejectInvalidTargetsWithoutExposingCredentials(t *testing.T) {
	redshiftCLISource(t)
	before := mongoCatalogSnapshot(t)
	cs := connectMCP(t, mcpGlobals(map[string]string{"GOMIGRATE_DSN": "redshift://private-password@not-a-server.invalid/dev"}))
	if env, failed := call(t, cs, "lint", nil); failed || !env.OK || !strings.Contains(string(env.Data), `"rule":"truncate"`) || strings.Contains(string(env.Data), "private-password") {
		t.Fatalf("Redshift MCP lint=%+v", env)
	}
	for _, tool := range []string{"plan", "status", "validate", "apply", "rollback"} {
		env, failed := call(t, cs, tool, nil)
		if !failed || env.Error == nil || env.Error.Code != "invalid_argument" || strings.Contains(env.Error.Message, "private-password") {
			t.Fatalf("Redshift MCP online %s=%+v", tool, env)
		}
	}
	for _, selector := range [][]string{{"--driver", "redshift"}, {"--dsn", "redshift://private-password@127.0.0.1:1/dev"}, {"--driver", "postgres", "--dsn", "redshift://private-password@127.0.0.1:1/dev"}} {
		for _, command := range [][]string{{"up", "--dry-run"}, {"down", "--dry-run"}, {"status"}, {"validate"}, {"bootstrap"}, {"inspect-claim"}, {"resume"}} {
			args := append(append([]string{"-o", "json"}, selector...), command...)
			out, code := runCLI(t, nil, args...)
			env := decode(t, out)
			if code != ExitError || env.Error == nil || env.Error.Code != "invalid_argument" || strings.Contains(out, "private-password") {
				t.Fatalf("Redshift online route %v=%d %s", command, code, out)
			}
		}
	}
	if !reflect.DeepEqual(before, mongoCatalogSnapshot(t)) {
		t.Fatal("offline lint/refused online commands changed SQL source")
	}
}

func TestRedshiftInitAllowsCredentialFreeLintAndDescribesExecution(t *testing.T) {
	t.Chdir(t.TempDir())
	if out, code := runCLI(t, nil, "init", "--init-driver", "redshift"); code != ExitOK || !strings.Contains(out, "bootstrap") {
		t.Fatalf("Redshift init=%d %s", code, out)
	}
	cfg, err := config.Load(config.DefaultPath, true, config.Overrides{}, envFunc(nil), config.ForLint)
	if err != nil || cfg.Database.Driver != config.RedshiftDriver || cfg.Database.DSN != "" || cfg.Migrations.Table != "" || cfg.Migrations.LockTimeout != 0 {
		t.Fatalf("offline starter config=%+v %v", cfg, err)
	}
	write(t, "migrations/001_events.sql", "-- +migrate Up\nTRUNCATE events;\n-- +migrate Down\nSELECT 1;")
	if out, code := runCLI(t, nil, "lint", "--fail-on", "warning"); code != ExitLint || !strings.Contains(out, "truncate") {
		t.Fatalf("initialized lint=%d %s", code, out)
	}
	if out, code := runCLI(t, nil, "--help"); code != ExitOK || !strings.Contains(out, "redshift (transactional table migrations)") {
		t.Fatalf("Redshift help=%d %s", code, out)
	}
}

func TestRedshiftPreviewShowsBothStatementsAndRestoreBinding(t *testing.T) {
	target := redshift.Target{Namespace: "12345678-1234-4234-8234-123456789abc", Database: "staging", Schema: "app", RestoreGeneration: strings.Repeat("a", 64)}
	binding := redshift.Binding{Target: target, Instance: strings.Repeat("b", 64), Revision: 3}
	plan := redshift.Plan{Version: "1", ID: strings.Repeat("c", 64), Direction: migrate.Up, Binding: binding, Reversible: true,
		DDL: "CREATE TABLE app.events (id INTEGER ENCODE RAW) DISTSTYLE EVEN", MetadataSQL: "COMMENT ON TABLE app.events IS 'gomigrate-marker'"}
	step := projectRedshiftPlan(plan)
	view := singleSchemaPlan(step.id, step.direction, step.row, step.sql)
	view.RedshiftBinding = step.review.RedshiftBinding
	if !reflect.DeepEqual(view.Migrations[0].Statements, []string{plan.DDL, plan.MetadataSQL}) || view.Migrations[0].NoTransaction || view.RedshiftBinding.Target != target {
		t.Fatalf("incomplete transactional preview: %+v", view)
	}
	var out bytes.Buffer
	(&printer{w: &out}).planData(view, config.RedshiftDriver)
	for _, field := range []string{target.Namespace, target.Database, target.Schema, target.RestoreGeneration, plan.DDL, plan.MetadataSQL} {
		if !strings.Contains(out.String(), field) {
			t.Fatalf("Redshift preview omitted %q: %s", field, &out)
		}
	}
	next := target
	next.RestoreGeneration = strings.Repeat("d", 64)
	approval := redshiftRebindID(binding, next)
	for _, change := range []func(*redshift.Binding){
		func(b *redshift.Binding) { b.Target.Schema = "other" },
		func(b *redshift.Binding) { b.Target.Database = "other" },
		func(b *redshift.Binding) { b.Target.Namespace = "22345678-1234-4234-8234-123456789abc" },
		func(b *redshift.Binding) { b.Target.RestoreGeneration = strings.Repeat("e", 64) },
		func(b *redshift.Binding) { b.Instance = strings.Repeat("f", 64) },
		func(b *redshift.Binding) { b.Revision++ },
	} {
		changed := binding
		change(&changed)
		if approval == redshiftRebindID(changed, next) {
			t.Fatalf("generation change approval survived a binding change: %+v", changed)
		}
	}
	next.RestoreGeneration = strings.Repeat("e", 64)
	if approval == redshiftRebindID(binding, next) {
		t.Fatal("generation change approval survived a destination change")
	}
}
