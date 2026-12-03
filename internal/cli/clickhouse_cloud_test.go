// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/clickhouse"
	"github.com/go-gen-ecosystem/go-migrate/internal/config"
)

const cliCloudCreate = "CREATE TABLE testdb.accounts (id UInt64) ENGINE = MergeTree ORDER BY id"

func TestClickHouseCloudReviewAndUnknownOutcome(t *testing.T) {
	binding := clickhouse.CloudBinding{Target: clickhouse.CloudTarget{Endpoint: "service.region.clickhouse.cloud:9440", ServiceID: "12345678-1234-1234-1234-123456789abc", Database: "testdb", RestoreGeneration: strings.Repeat("a", 64)}, DatabaseUUID: "22345678-1234-1234-1234-123456789abc"}
	plan := clickhouse.CloudPlan{Plan: clickhouse.Plan{ID: strings.Repeat("b", 64), Version: "1", Direction: migrate.Up, SQL: cliCloudCreate}, Binding: binding}
	step := projectCloudPlan(plan)
	view := singleSchemaPlan(step.id, step.direction, step.row, step.sql)
	view.nativeReviewMetadata = step.review
	encoded, err := json.Marshal(view)
	if err != nil || !strings.Contains(string(encoded), `"cloud_binding"`) || strings.Contains(string(encoded), `"nativeReviewMetadata"`) || view.CloudBinding.Target != binding.Target || len(view.Migrations) != 1 || view.Migrations[0].AutomaticRollback == nil || *view.Migrations[0].AutomaticRollback || !view.Migrations[0].NoTransaction || len(view.Migrations[0].Statements) != 1 || view.Migrations[0].Statements[0] != plan.SQL {
		t.Fatal("Cloud review omitted exact approval metadata")
	}
	var output bytes.Buffer
	(&printer{w: &output}).planData(view, config.ClickHouseCloudDriver)
	for _, value := range []string{binding.Target.Endpoint, binding.Target.ServiceID, binding.Target.RestoreGeneration, binding.DatabaseUUID, plan.SQL, "operator assertions"} {
		if !strings.Contains(output.String(), value) {
			t.Fatal("human preview omitted Cloud binding")
		}
	}
	unknown := errors.Join(migrate.ErrDirty, clickhouse.ErrCloudUnresolved)
	codes := errorCodes(unknown)
	if len(codes) < 2 || codes[0] != "dirty" || codes[1] != "clickhouse_cloud_unresolved" || nativeRunData(runJSON{}, unknown) != nil {
		t.Fatalf("unknown outcome implied safe replay: %v", codes)
	}
	before := &rqliteReviewTargetJSON{JournalRevision: 9}
	review := nativeReviewMetadata{Target: before}.afterExecute(true)
	if before.JournalRevision != 9 || review.Target.JournalRevision != 10 {
		t.Fatal("shared review changed rqlite journal-revision semantics")
	}
}

func TestClickHouseCloudMCPRejectsSelfApprovalWithoutDial(t *testing.T) {
	cloudCLICatalog(t)
	cs := connectMCP(t, mcpGlobals(map[string]string{"GOMIGRATE_DRIVER": "clickhouse-cloud", "GOMIGRATE_DSN": "clickhouse://operator:private-password@service.region.clickhouse.cloud:9440/testdb?gomigrate_service=12345678-1234-1234-1234-123456789abc&gomigrate_generation=" + strings.Repeat("a", 64)}))
	for _, tool := range []string{"apply", "rollback"} {
		e, failed := call(t, cs, tool, map[string]any{"confirm": true, "plan_id": strings.Repeat("b", 64)})
		if !failed || e.Error == nil || e.Error.Code != "operator_approval_required" || strings.Contains(e.Error.Message, "private-password") {
			t.Fatalf("Cloud self-approval %s=%+v", tool, e)
		}
	}
}

func cloudCLICatalog(t *testing.T) {
	t.Helper()
	t.Chdir(t.TempDir())
	if err := os.Mkdir("migrations", 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, "migrations/001_accounts.up.sql", cliCloudCreate)
}

func TestClickHouseCloudOfflineCLIAndMCP(t *testing.T) {
	cloudCLICatalog(t)
	write(t, ".gomigrate.yaml", `database:
  driver: clickhouse-cloud
  dsn: clickhouse://${CLOUD_UNUSED_USER}:${CLOUD_UNUSED_PASSWORD}@not-a-server.invalid/testdb
  password: ${CLOUD_UNUSED_PASSWORD}
`)
	var out, stderr bytes.Buffer
	code := Run(t.Context(), "test", []string{"lint"}, &out, &stderr, func(name string) (string, bool) {
		if strings.HasPrefix(name, "CLOUD_UNUSED_") {
			t.Errorf("offline Cloud lint expanded credential %s", name)
		}
		return "", false
	})
	if code != ExitOK || !strings.Contains(out.String(), "offline validation only") || strings.Contains(out.String()+stderr.String(), "CLOUD_UNUSED_") {
		t.Fatalf("offline Cloud lint=%d stdout=%s stderr=%s", code, &out, &stderr)
	}
	outText, code := runCLI(t, nil, "-o", "json", "lint")
	env := decode(t, outText)
	var data struct {
		Findings []json.RawMessage `json:"findings"`
	}
	if err := json.Unmarshal(env.Data, &data); err != nil || code != ExitOK || !env.OK || data.Findings == nil || len(data.Findings) != 0 {
		t.Fatalf("Cloud lint envelope=%d %s error=%v", code, outText, err)
	}
	cs := connectMCP(t, mcpGlobals(nil))
	if env, failed := call(t, cs, "lint", nil); failed || !env.OK {
		t.Fatalf("Cloud MCP lint=%+v", env)
	}
	write(t, "migrations/001_accounts.up.sql", cliClickHouseCreate)
	if env, failed := call(t, cs, "lint", nil); !failed || env.OK || env.Error == nil {
		t.Fatalf("Cloud MCP accepted ON CLUSTER=%+v", env)
	}
	if outText, code := runCLI(t, nil, "-o", "json", "lint", "--fail-on", "never"); code != ExitError || decode(t, outText).OK {
		t.Fatalf("Cloud invalid grammar bypassed fail-on never=%d %s", code, outText)
	}
}

func TestClickHouseCloudLintRejectsUnsupportedOptions(t *testing.T) {
	cloudCLICatalog(t)
	for _, args := range [][]string{
		{"--cluster", "analytics"},
		{"--dsn", "clickhouse://user:private-password@not-a-server.invalid/otherdb"},
		{"--context", "production"},
		{"--placeholder", "value=private-value"},
		{"--github-source", "owner/repo@" + strings.Repeat("a", 40)},
	} {
		args = append([]string{"--driver", "clickhouse-cloud", "-o", "json"}, append(args, "lint")...)
		out, code := runCLI(t, nil, args...)
		if code != ExitError || decode(t, out).OK || strings.Contains(out, "private-") {
			t.Fatalf("unsupported Cloud option accepted=%d %s", code, out)
		}
	}
	if out, code := runCLI(t, nil, "--driver", "clickhouse-cloud", "lint"); code != ExitOK || !strings.Contains(out, "offline validation only") {
		t.Fatalf("Cloud lint without DSN=%d %s", code, out)
	}
}

func TestClickHouseCloudOnlineCommandsFailClosed(t *testing.T) {
	cloudCLICatalog(t)
	for _, command := range [][]string{
		{"up", "--dry-run"}, {"up", "--expect-plan", "reviewed"},
		{"down", "--dry-run"}, {"status"}, {"validate"}, {"bootstrap"},
		{"inspect-claim"}, {"resume"}, {"inspect-ddl", "--entry", "query-0000000001"},
	} {
		args := append([]string{"--driver", "clickhouse-cloud", "--dsn", "clickhouse://user:private-password@127.0.0.1:1/testdb", "-o", "json"}, command...)
		out, code := runCLI(t, nil, args...)
		if code != ExitError || decode(t, out).OK || strings.Contains(out, "private-password") || strings.Contains(out, "connection refused") {
			t.Fatalf("Cloud online command did not fail locally (%v)=%d %s", command, code, out)
		}
	}
	assertCloudCatalogUnchanged(t)
}

func TestClickHouseCloudMCPMalformedSessionsFailClosed(t *testing.T) {
	cloudCLICatalog(t)
	cs := connectMCP(t, mcpGlobals(map[string]string{
		"GOMIGRATE_DRIVER": "clickhouse-cloud",
		"GOMIGRATE_DSN":    "clickhouse://user:private-password@127.0.0.1:1/testdb",
	}))
	for _, tool := range []string{"status", "validate", "plan", "apply", "rollback"} {
		env, failed := call(t, cs, tool, nil)
		if !failed || env.OK || env.Error == nil || strings.Contains(env.Error.Message, "private-password") {
			t.Fatalf("Cloud MCP operation %s=%+v", tool, env)
		}
	}
	assertCloudCatalogUnchanged(t)
}

func TestClickHouseCloudOfflineAuthoring(t *testing.T) {
	t.Run("CLI scaffold", func(t *testing.T) {
		cloudCLICatalog(t)
		out, code := runCLI(t, nil, "--driver", "clickhouse-cloud", "-o", "json", "create", "events")
		if code != ExitOK || !decode(t, out).OK {
			t.Fatalf("Cloud offline scaffold=%d %s", code, out)
		}
		assertCloudAuthoredCatalog(t, decode(t, out).Data)
	})
	t.Run("MCP validates before retaining source", func(t *testing.T) {
		cloudCLICatalog(t)
		cs := connectMCP(t, mcpGlobals(map[string]string{"GOMIGRATE_DRIVER": "clickhouse-cloud"}))
		env, failed := call(t, cs, "create_migration", map[string]any{"name": "invalid", "up": cliClickHouseCreate})
		if !failed || env.OK || env.Error == nil {
			t.Fatalf("Cloud authoring accepted ON CLUSTER=%+v", env)
		}
		assertCloudAuthoredCatalog(t, nil)
		env, failed = call(t, cs, "create_migration", map[string]any{
			"name": "events", "up": strings.ReplaceAll(cliCloudCreate, "accounts", "events"),
			"down": "DROP TABLE testdb.events",
		})
		if failed || !env.OK {
			t.Fatalf("Cloud valid offline authoring=%+v", env)
		}
		assertCloudAuthoredCatalog(t, env.Data)
		if env, failed := call(t, cs, "lint", nil); failed || !env.OK {
			t.Fatalf("Cloud authored catalog did not lint=%+v", env)
		}
	})
}

func assertCloudAuthoredCatalog(t *testing.T, result json.RawMessage) {
	t.Helper()
	expected := map[string]bool{"001_accounts.up.sql": true}
	if result != nil {
		var data struct {
			Version string   `json:"version"`
			Files   []string `json:"files"`
		}
		if err := json.Unmarshal(result, &data); err != nil || len(data.Version) != len(timestampFmt) || len(data.Files) != 1 {
			t.Fatalf("invalid Cloud authoring result: %s error=%v", result, err)
		}
		name := data.Version + "_events.sql"
		if filepath.Clean(data.Files[0]) != filepath.Join("migrations", name) {
			t.Fatalf("unexpected authored SQL path: %s", data.Files[0])
		}
		body, err := os.ReadFile(data.Files[0])
		if err != nil || !strings.HasPrefix(string(body), "-- +migrate Up\n") || !strings.Contains(string(body), "-- +migrate Down\n") {
			t.Fatalf("invalid Cloud authored SQL: error=%v", err)
		}
		expected[name] = true
	}
	entries, err := os.ReadDir("migrations")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.Name() == createLockName && entry.Type().IsRegular() {
			continue
		}
		if !entry.Type().IsRegular() || !expected[entry.Name()] {
			t.Fatalf("unexpected entry after Cloud authoring: %s", entry.Name())
		}
		delete(expected, entry.Name())
	}
	if len(expected) != 0 {
		t.Fatalf("missing Cloud catalog files: %v", expected)
	}
	data, err := os.ReadFile("migrations/001_accounts.up.sql")
	if err != nil || string(data) != cliCloudCreate {
		t.Fatalf("Cloud authoring changed existing migration: error=%v", err)
	}
}

func assertCloudCatalogUnchanged(t *testing.T) {
	t.Helper()
	names, err := os.ReadDir("migrations")
	if err != nil || len(names) != 1 || names[0].Name() != "001_accounts.up.sql" {
		t.Fatalf("Cloud operation wrote catalog files: %v error=%v", names, err)
	}
	data, err := os.ReadFile("migrations/001_accounts.up.sql")
	if err != nil || string(data) != cliCloudCreate {
		t.Fatalf("Cloud operation changed catalog: error=%v", err)
	}
}
