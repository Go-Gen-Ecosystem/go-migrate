// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"strings"
	"testing"

	"github.com/go-gen-ecosystem/go-migrate/internal/config"
)

func TestClickHouseInspectReadsOnlyDatabaseConfigAndRedactsErrors(t *testing.T) {
	t.Chdir(t.TempDir())
	write(t, "config.yaml", "database:\n  dsn: clickhouse://user:fixture-private@localhost/db?secure=fixture-private\nmigrations:\n  dir: ${UNUSED_MIGRATIONS_DIR}\n")
	out, code := runCLI(t, nil, "--config", "config.yaml", "-o", "json", "inspect-ddl", "--cluster", "fixture", "--entry", "query-0000000001")
	env := decode(t, out)
	if code != ExitError || env.Error == nil || env.Error.Code != "invalid_argument" || !strings.Contains(env.Error.Message, "ClickHouse connection configuration") {
		t.Fatalf("expected a redacted URI validation error, got %s", out)
	}
	if strings.Contains(out, "fixture-private") || strings.Contains(out, "UNUSED_MIGRATIONS_DIR") {
		t.Fatal("inspection emitted a credential or evaluated an unrelated source setting")
	}
}

func TestNativeDriverInferredAfterExpandingDatabaseURI(t *testing.T) {
	g := mcpGlobals(map[string]string{"TEST_URI": "mongodb://localhost/store"})
	g.configPath = t.TempDir() + "/database.yaml"
	write(t, g.configPath, "database:\n  dsn: ${TEST_URI}\n")
	cfg, err := g.loadConfig(config.ForConnection)
	if err != nil || cfg.Database.Driver != config.MongoDBDriver {
		t.Fatalf("native URI inference: driver=%q err=%v", cfg.Database.Driver, err)
	}
}

func TestInspectDDLRejectsInvalidClusterBeforeConnecting(t *testing.T) {
	out, code := runCLI(t, nil, "--dsn", "clickhouse://localhost:1/default", "-o", "json", "inspect-ddl", "--cluster", "bad cluster", "--entry", "query-0000000001")
	env := decode(t, out)
	if code != ExitError || env.Error == nil || env.Error.Code != "invalid_argument" {
		t.Fatalf("unexpected inspection outcome: %s", out)
	}
}

func TestClickHouseInitProducesAnOfflineLintableConfig(t *testing.T) {
	t.Chdir(t.TempDir())
	out, code := runCLI(t, nil, "-o", "json", "init", "--init-driver", "clickhouse", "--init-dsn", "clickhouse://app:${UNSET_PASSWORD}@node/sales")
	if code != ExitOK {
		t.Fatalf("init: %s", out)
	}
	write(t, "migrations/001_accounts.sql", "CREATE TABLE sales.accounts ON CLUSTER analytics (id UInt64) ENGINE = MergeTree ORDER BY id")
	out, code = runCLI(t, nil, "lint", "-o", "json")
	if code != ExitOK {
		t.Fatalf("offline lint on generated config: %s", out)
	}
	out, code = runCLI(t, nil, "--cluster", "other", "lint", "-o", "json")
	if code == ExitOK {
		t.Fatalf("offline lint ignored the configured deployment cluster: %s", out)
	}
}
