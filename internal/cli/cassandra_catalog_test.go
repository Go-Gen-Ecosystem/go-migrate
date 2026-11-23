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

	"github.com/go-gen-ecosystem/go-migrate/internal/config"
)

const cliCassandraTable = "CREATE TABLE events (id uuid PRIMARY KEY, title text)"

func cassandraCLICatalog(t *testing.T) {
	t.Helper()
	t.Chdir(t.TempDir())
	if err := os.MkdirAll("migrations/nested", 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, "migrations/nested/001_events.up.cql", cliCassandraTable)
	write(t, "migrations/nested/001_events.down.cql", "DROP TABLE events")
}

func TestCassandraOfflineCLIAndMCPUseNativeCatalog(t *testing.T) {
	cassandraCLICatalog(t)
	for _, args := range [][]string{
		{"--driver", "cassandra", "lint"},
		{"--dsn", "cassandra://user:private-password@not-a-server.invalid/keyspace", "lint"},
	} {
		out, code := runCLI(t, nil, args...)
		if code != ExitOK || !strings.Contains(out, "offline structural validation only") || strings.Contains(out, "private-password") {
			t.Fatalf("Cassandra offline lint=%d %s", code, out)
		}
	}
	out, code := runCLI(t, nil, "--driver", "cassandra", "-o", "json", "lint")
	env := decode(t, out)
	var data struct {
		Findings []json.RawMessage `json:"findings"`
	}
	if err := json.Unmarshal(env.Data, &data); err != nil || code != ExitOK || !env.OK || data.Findings == nil || len(data.Findings) != 0 {
		t.Fatalf("Cassandra lint envelope=%d %s error=%v", code, out, err)
	}
	cs := connectMCP(t, mcpGlobals(map[string]string{"GOMIGRATE_DRIVER": "cassandra"}))
	before := mongoCatalogSnapshot(t)
	if env, failed := call(t, cs, "lint", nil); failed || !env.OK {
		t.Fatalf("Cassandra MCP lint=%+v", env)
	}
	if !reflect.DeepEqual(before, mongoCatalogSnapshot(t)) {
		t.Fatal("offline CQL validation changed source files")
	}
	write(t, "migrations/nested/001_events.up.cql", "INSERT INTO events (id,title) VALUES (uuid(),'private-payload')")
	if env, failed := call(t, cs, "lint", nil); !failed || env.OK || env.Error == nil || strings.Contains(env.Error.Message, "private-payload") {
		t.Fatalf("Cassandra MCP accepted DML or leaked source: %+v", env)
	}
	if out, code := runCLI(t, nil, "--driver", "cassandra", "-o", "json", "lint", "--fail-on", "never"); code != ExitError || decode(t, out).OK || strings.Contains(out, "private-payload") {
		t.Fatalf("invalid CQL bypassed threshold=%d %s", code, out)
	}
}

func TestCassandraOfflineNeverExpandsCredentialsOrInfersFileLanguage(t *testing.T) {
	cassandraCLICatalog(t)
	write(t, ".gomigrate.yaml", `database:
  driver: cassandra
  dsn: cassandra://${CASSANDRA_UNUSED_USER}:${CASSANDRA_UNUSED_PASSWORD}@not-a-server.invalid/keyspace
  name: ${CASSANDRA_UNUSED_KEYSPACE}
  password: ${CASSANDRA_UNUSED_PASSWORD}
`)
	var out, stderr bytes.Buffer
	code := Run(t.Context(), "test", []string{"lint"}, &out, &stderr, func(key string) (string, bool) {
		if strings.HasPrefix(key, "CASSANDRA_UNUSED_") {
			t.Fatalf("offline lint looked up credential %s", key)
		}
		return "", false
	})
	if code != ExitOK || !strings.Contains(out.String(), "Cassandra CQL catalog is valid") || strings.Contains(out.String()+stderr.String(), "CASSANDRA_UNUSED_") {
		t.Fatalf("credential-free Cassandra lint=%d %s %s", code, &out, &stderr)
	}
	if out, _ := runCLI(t, nil, "--driver", "sqlite", "lint"); strings.Contains(out, "Cassandra CQL catalog is valid") {
		t.Fatal("CQL extension overrode explicit SQL driver")
	}
}

func TestCassandraRejectsUnusedOptionsAndSQLContamination(t *testing.T) {
	cassandraCLICatalog(t)
	for _, extra := range [][]string{
		{"--cluster", "private-selector"}, {"--table", "unused"}, {"--context", "production"},
		{"--label", "production"}, {"--placeholder", "value=private-value"}, {"--baseline-on-migrate", "1"},
		{"--github-source", "owner/repo@" + strings.Repeat("a", 40)},
	} {
		args := append([]string{"--driver", "cassandra", "-o", "json"}, extra...)
		out, code := runCLI(t, nil, append(args, "lint")...)
		if code != ExitError || decode(t, out).OK || strings.Contains(out, "private-value") || strings.Contains(out, "private-selector") {
			t.Fatalf("unused CQL option %s accepted/leaked=%d %s", extra[0], code, out)
		}
	}
	write(t, "migrations/002_sql.up.sql", "CREATE TABLE unrelated(id INTEGER)")
	if out, code := runCLI(t, nil, "--driver", "cassandra", "-o", "json", "lint"); code != ExitError || decode(t, out).OK {
		t.Fatalf("CQL catalog accepted SQL=%d %s", code, out)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	cfg := config.Default()
	cfg.Database.Driver = config.CassandraDriver
	if _, err := mcpGlobals(nil).lintMigrations(ctx, cfg); !errors.Is(err, context.Canceled) {
		t.Fatalf("CQL lint lost cancellation: %v", err)
	}
}

func TestCassandraSessionsAndScaffoldingUnavailableWithoutWrites(t *testing.T) {
	cassandraCLICatalog(t)
	before := mongoCatalogSnapshot(t)
	for _, command := range [][]string{
		{"up", "--dry-run"}, {"up", "--expect-plan", "reviewed"}, {"down", "--dry-run"},
		{"status"}, {"validate"}, {"bootstrap"}, {"inspect-claim"}, {"resume"},
		{"cancel-claim", "--token", strings.Repeat("a", 32)}, {"create", "invalid_sql"},
		{"init", "--init-driver", "cassandra"},
	} {
		args := append([]string{"--driver", "cassandra", "-o", "json"}, command...)
		out, code := runCLI(t, nil, args...)
		if code != ExitError || decode(t, out).OK || !strings.Contains(out, "unavailable") {
			t.Fatalf("unsupported Cassandra command %v=%d %s", command, code, out)
		}
	}
	cs := connectMCP(t, mcpGlobals(map[string]string{"GOMIGRATE_DRIVER": "cassandra"}))
	for _, tool := range []string{"plan", "status", "validate", "apply", "rollback", "create_migration"} {
		args := map[string]any{}
		if tool == "create_migration" {
			args = map[string]any{"name": "invalid_sql", "up": cliCassandraTable}
		}
		env, failed := call(t, cs, tool, args)
		if !failed || env.OK || env.Error == nil || !strings.Contains(env.Error.Message, "unavailable") {
			t.Fatalf("Cassandra MCP online/scaffold %s=%+v", tool, env)
		}
	}
	if !reflect.DeepEqual(before, mongoCatalogSnapshot(t)) {
		t.Fatal("unsupported Cassandra operation changed files")
	}
	if _, err := os.Stat(config.DefaultPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unsupported init wrote config: %v", err)
	}
}
