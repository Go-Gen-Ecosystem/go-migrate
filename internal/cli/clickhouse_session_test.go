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
	"strings"
	"testing"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/clickhouse"
	"github.com/go-gen-ecosystem/go-migrate/internal/config"
)

const cliClickHouseCreate = "CREATE TABLE accounts ON CLUSTER analytics (id UInt64) ENGINE = MergeTree ORDER BY id"

func clickHouseSessionConfig(t *testing.T) config.Config {
	t.Helper()
	cfg := config.Default()
	cfg.Database = config.Database{Driver: config.ClickHouseDriver, DSN: "clickhouse://127.0.0.1:1/testdb", Cluster: "analytics"}
	cfg.Migrations.Dir = t.TempDir()
	write(t, filepath.Join(cfg.Migrations.Dir, "001_accounts.up.sql"), cliClickHouseCreate)
	return cfg
}

func TestClickHouseOpenValidatesLocallyAndDerivesControlScope(t *testing.T) {
	for _, control := range []bool{false, true} {
		cfg := clickHouseSessionConfig(t)
		g := mcpGlobals(nil)
		operation := "up"
		if control {
			operation = "resume"
			cfg.Migrations = config.Migrations{Dir: filepath.Join(t.TempDir(), "missing"), Table: "unused", Contexts: []string{"${UNUSED}"}, Placeholders: map[string]string{"unused": "${UNUSED}"}}
			g.source = &selectedSource{}
		}
		s, err := g.openClickHouse(t.Context(), cfg, operation)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := s.Close(); err != nil {
				t.Error(err)
			}
		})
		native, ok := s.native.(*clickHouseSession)
		if !ok || s.dialect != config.ClickHouseDriver || native.db == nil {
			t.Fatal("ClickHouse did not use the native adapter")
		}
		if control && (native.journal == nil || native.runner != nil) || !control && (native.runner == nil || native.journal != nil) {
			t.Fatal("operator recovery consulted or constructed a local catalog")
		}
		if native.db.Stats().OpenConnections != 0 || native.db.Stats().MaxOpenConnections != 1 {
			t.Fatal("native session constructor performed database IO or lost bounded pool default")
		}
	}
}

func TestClickHouseRejectsUnusedSQLSettingsBeforeCatalogIO(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*config.Config, *globals)
	}{
		{name: "remote SQL source", change: func(_ *config.Config, g *globals) { g.source = &selectedSource{} }},
		{name: "history table", change: func(c *config.Config, _ *globals) { c.Migrations.Table = "gomigrate_history" }},
		{name: "lock timeout", change: func(c *config.Config, _ *globals) { c.Migrations.LockTimeout = 1 }},
		{name: "missing migrations", change: func(c *config.Config, _ *globals) { c.Migrations.AllowMissing = true }},
		{name: "out of order", change: func(c *config.Config, _ *globals) { c.Migrations.AllowOutOfOrder = true }},
		{name: "baseline", change: func(c *config.Config, _ *globals) { c.Migrations.BaselineOnMigrate = "1" }},
		{name: "contexts", change: func(c *config.Config, _ *globals) { c.Migrations.Contexts = []string{"prod"} }},
		{name: "labels", change: func(c *config.Config, _ *globals) { c.Migrations.Labels = []string{"safe"} }},
		{name: "placeholders", change: func(c *config.Config, _ *globals) {
			c.Migrations.Placeholders = map[string]string{"secret": "private-value"}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := clickHouseSessionConfig(t)
			cfg.Migrations.Dir = filepath.Join(t.TempDir(), "missing")
			g := mcpGlobals(nil)
			tc.change(&cfg, g)
			_, err := g.openClickHouse(t.Context(), cfg, "up")
			if !errors.Is(err, migrate.ErrInvalidArgument) || !strings.Contains(err.Error(), "ClickHouse catalogs require") || strings.Contains(err.Error(), "private-value") {
				t.Fatalf("unused settings were ignored or read source first: %v", err)
			}
		})
	}
}

func TestClickHouseSessionRequiresExplicitSafeTarget(t *testing.T) {
	for _, tc := range []struct {
		name, operation string
		change          func(*config.Config)
	}{
		{name: "missing cluster", change: func(c *config.Config) { c.Database.Cluster = "" }},
		{name: "missing explicit database", change: func(c *config.Config) { c.Database.DSN = "clickhouse://127.0.0.1:1" }},
		{name: "conflicting database", change: func(c *config.Config) { c.Database.Name = "anotherdb" }},
		{name: "negative pool", change: func(c *config.Config) { c.Database.MaxOpenConns = -1 }},
		{name: "system database", change: func(c *config.Config) { c.Database.DSN = "clickhouse://127.0.0.1:1/system" }},
		{name: "unsupported operation", operation: "repair", change: func(*config.Config) {}},
		{name: "malformed private URI", change: func(c *config.Config) {
			c.Database.DSN = "clickhouse://user:private-password@127.0.0.1:1/testdb?secure=private-value"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := clickHouseSessionConfig(t)
			tc.change(&cfg)
			operation := tc.operation
			if operation == "" {
				operation = "up"
			}
			if _, err := mcpGlobals(nil).openClickHouse(t.Context(), cfg, operation); err == nil || strings.Contains(err.Error(), "private-") {
				t.Fatalf("unsafe target admitted or exposed: %v", err)
			}
		})
	}
	cfg := clickHouseSessionConfig(t)
	cfg.Database.Name = "testdb"
	cfg.Database.DSN = "clickhouse://127.0.0.1:1"
	cfg.Database.MaxOpenConns = 2
	s, err := mcpGlobals(nil).openClickHouse(t.Context(), cfg, "up")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	if s.native.(*clickHouseSession).db.Stats().MaxOpenConnections != 2 {
		t.Fatal("explicit positive pool size ignored")
	}
	if _, err := s.native.run(t.Context(), nativeRequest{Direction: migrate.Up}, ""); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatalf("unapproved run reached database: %v", err)
	}
}

func TestClickHouseSessionRejectsBulkSelectorsBeforeRunner(t *testing.T) {
	for _, req := range []nativeRequest{
		{Direction: migrate.Up, Target: "1"}, {Direction: migrate.Down, Target: "0"},
		{Direction: migrate.Up, Steps: 1}, {Direction: migrate.Down, Steps: 2}, {Direction: migrate.Down, Steps: -1}, {Direction: migrate.Direction(9)},
	} {
		s := &clickHouseSession{}
		if _, err := s.plan(t.Context(), req); !errors.Is(err, migrate.ErrInvalidArgument) || !strings.Contains(err.Error(), "one next") {
			t.Fatalf("invalid plan selector reached runner: %v", err)
		}
		if _, err := s.run(t.Context(), req, "approved"); !errors.Is(err, migrate.ErrInvalidArgument) || !strings.Contains(err.Error(), "one next") {
			t.Fatalf("invalid run selector reached runner: %v", err)
		}
	}
	for _, req := range []nativeRequest{{Direction: migrate.Up}, {Direction: migrate.Down}, {Direction: migrate.Down, Steps: 1}} {
		if err := validateClickHouseRequest(req); err != nil {
			t.Fatal(err)
		}
	}
	plan := clickhouse.Plan{Version: "1", Description: "accounts", Source: "001_accounts.up.sql", Checksum: strings.Repeat("a", 64), SQL: cliClickHouseCreate}
	row := describeClickHousePlan(plan)
	if row.Version != "1" || row.Description != plan.Description || row.Source != plan.Source || row.Checksum != plan.Checksum || !row.NoTransaction {
		t.Fatalf("native display metadata changed: %+v", row)
	}
}

func TestClickHouseOfflineLintAndMCPUseRestrictedCatalog(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.Mkdir("migrations", 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, "migrations/001_accounts.up.sql", cliClickHouseCreate)
	for _, args := range [][]string{
		{"--driver", "clickhouse", "lint"},
		{"--driver", "clickhouse", "--cluster", "analytics", "lint"},
		{"--dsn", "clickhouse://user:private-password@not-a-server.invalid/testdb", "lint"},
	} {
		out, code := runCLI(t, nil, args...)
		if code != ExitOK || !strings.Contains(out, "structurally valid") || strings.Contains(out, "private-password") {
			t.Fatalf("offline structural lint=%d %s", code, out)
		}
	}
	out, code := runCLI(t, nil, "--driver", "clickhouse", "-o", "json", "lint")
	env := decode(t, out)
	var data struct {
		Findings []json.RawMessage `json:"findings"`
	}
	if err := json.Unmarshal(env.Data, &data); err != nil || code != ExitOK || !env.OK || data.Findings == nil || len(data.Findings) != 0 {
		t.Fatalf("native lint envelope=%d %s error=%v", code, out, err)
	}
	g := mcpGlobals(map[string]string{"GOMIGRATE_DRIVER": "clickhouse", "GOMIGRATE_DSN": "${UNUSED_CONNECTION_URI}"})
	cs := connectMCP(t, g)
	if env, failed := call(t, cs, "lint", nil); failed || !env.OK {
		t.Fatalf("native MCP structural lint=%+v", env)
	}
	write(t, "migrations/afterMigrate.sql", cliClickHouseCreate)
	if env, failed := call(t, cs, "lint", nil); !failed || env.OK || env.Error == nil {
		t.Fatalf("native callback bypassed MCP catalog validation=%+v", env)
	}
	if out, code := runCLI(t, nil, "--driver", "clickhouse", "-o", "json", "lint", "--fail-on", "never"); code != ExitError || decode(t, out).OK {
		t.Fatalf("native callback bypassed fail-on never=%d %s", code, out)
	}
}

func TestClickHouseOfflineSelectorsAndCredentials(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.Mkdir("migrations", 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, "migrations/001_accounts.up.sql", strings.Replace(cliClickHouseCreate, "TABLE accounts", "TABLE testdb.accounts", 1))
	write(t, ".gomigrate.yaml", `database:
  driver: clickhouse
  dsn: clickhouse://${CH_UNUSED_USER}:${CH_UNUSED_PASSWORD}@not-a-server.invalid/testdb
  password: ${CH_UNUSED_PASSWORD}
  cluster: analytics
`)
	var out, stderr bytes.Buffer
	code := Run(t.Context(), "test", []string{"lint"}, &out, &stderr, func(name string) (string, bool) {
		if strings.HasPrefix(name, "CH_UNUSED_") {
			t.Errorf("offline validation expanded connection credential %s", name)
		}
		return "", false
	})
	if code != ExitOK || strings.Contains(out.String()+stderr.String(), "CH_UNUSED_") {
		t.Fatalf("credential-free lint=%d stdout=%s stderr=%s", code, &out, &stderr)
	}
	for _, args := range [][]string{{"--cluster", "another"}, {"--dsn", "clickhouse://127.0.0.1:1/otherdb"}, {"--context", "production"}, {"--placeholder", "value=private-data"}} {
		args = append(args, "-o", "json", "lint")
		out, code := runCLI(t, nil, args...)
		if code != ExitError || decode(t, out).OK || strings.Contains(out, "private-data") {
			t.Fatalf("configured target/filter ignored=%d %s", code, out)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	cfg := config.Default()
	cfg.Database.Driver = config.ClickHouseDriver
	if _, err := mcpGlobals(nil).lintMigrations(ctx, cfg); !errors.Is(err, context.Canceled) {
		t.Fatalf("lint lost cancellation=%v", err)
	}
}
