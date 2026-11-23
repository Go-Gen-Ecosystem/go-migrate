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

const cliNeo4jSchema = "CREATE RANGE INDEX person_email FOR (p:Person) ON (p.email)"

func neo4jCLICatalog(t *testing.T) {
	t.Helper()
	t.Chdir(t.TempDir())
	if err := os.MkdirAll("migrations/nested", 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, "migrations/nested/001_person_email.up.cypher", cliNeo4jSchema)
	write(t, "migrations/nested/001_person_email.down.cypher", "DROP INDEX person_email")
}

func TestNeo4jOfflineCLIAndMCPCatalog(t *testing.T) {
	neo4jCLICatalog(t)
	for _, args := range [][]string{
		{"--driver", "neo4j", "lint"},
		{"--dsn", "neo4j+s://user:private-password@not-a-server.invalid", "lint"},
		{"--dsn", "bolt://user:private-password@not-a-server.invalid", "lint"},
	} {
		out, code := runCLI(t, nil, args...)
		if code != ExitOK || !strings.Contains(out, "offline structural validation only") || strings.Contains(out, "private-password") {
			t.Fatalf("Neo4j offline CLI=%d %s", code, out)
		}
	}
	out, code := runCLI(t, nil, "--driver", "neo4j", "-o", "json", "lint")
	env := decode(t, out)
	var data struct {
		Findings []json.RawMessage `json:"findings"`
	}
	if err := json.Unmarshal(env.Data, &data); err != nil || code != ExitOK || !env.OK || data.Findings == nil || len(data.Findings) != 0 {
		t.Fatalf("Neo4j findings envelope=%d %s error=%v", code, out, err)
	}
	cs := connectMCP(t, mcpGlobals(map[string]string{"GOMIGRATE_DRIVER": "neo4j"}))
	before := mongoCatalogSnapshot(t)
	if env, failed := call(t, cs, "lint", nil); failed || !env.OK {
		t.Fatalf("Neo4j MCP lint=%+v", env)
	}
	if !reflect.DeepEqual(before, mongoCatalogSnapshot(t)) {
		t.Fatal("Neo4j offline lint changed catalog files")
	}
	write(t, "migrations/nested/001_person_email.up.cypher", "CREATE (n:PrivateNode {secret: 'private-payload'})")
	if env, failed := call(t, cs, "lint", nil); !failed || env.OK || env.Error == nil || strings.Contains(env.Error.Message, "private-payload") {
		t.Fatalf("Neo4j MCP accepted unsupported command or leaked payload=%+v", env)
	}
	if out, code := runCLI(t, nil, "--driver", "neo4j", "-o", "json", "lint", "--fail-on", "never"); code != ExitError || decode(t, out).OK || strings.Contains(out, "private-payload") {
		t.Fatalf("Neo4j structural failure bypassed threshold=%d %s", code, out)
	}
}

func TestNeo4jOfflineDoesNotExpandCredentialsOrInferFromFiles(t *testing.T) {
	neo4jCLICatalog(t)
	write(t, ".gomigrate.yaml", `database:
  driver: neo4j
  dsn: neo4j://${NEO4J_UNUSED_USER}:${NEO4J_UNUSED_PASSWORD}@not-a-server.invalid
  name: ${NEO4J_UNUSED_DATABASE}
  password: ${NEO4J_UNUSED_PASSWORD}
`)
	var out, stderr bytes.Buffer
	code := Run(t.Context(), "test", []string{"lint"}, &out, &stderr, func(name string) (string, bool) {
		if strings.HasPrefix(name, "NEO4J_UNUSED_") {
			t.Errorf("offline Neo4j lint expanded connection field %s", name)
		}
		return "", false
	})
	if code != ExitOK || !strings.Contains(out.String(), "Neo4j schema catalog is valid") || strings.Contains(out.String()+stderr.String(), "NEO4J_UNUSED_") {
		t.Fatalf("credential-free Neo4j lint=%d stdout=%s stderr=%s", code, &out, &stderr)
	}
	if out, _ := runCLI(t, nil, "--driver", "sqlite", "lint"); strings.Contains(out, "Neo4j schema catalog is valid") {
		t.Fatal("Cypher file extension overrode explicit SQL driver")
	}
}

func TestNeo4jRejectsUnusedOptionsAndSQLSources(t *testing.T) {
	neo4jCLICatalog(t)
	for _, extra := range [][]string{
		{"--cluster", "analytics"}, {"--table", "unused"}, {"--context", "production"},
		{"--label", "production"}, {"--placeholder", "value=private-value"},
		{"--github-source", "owner/repo@" + strings.Repeat("a", 40)},
	} {
		args := append([]string{"--driver", "neo4j", "-o", "json"}, extra...)
		out, code := runCLI(t, nil, append(args, "lint")...)
		if code != ExitError || decode(t, out).OK || strings.Contains(out, "private-value") {
			t.Fatalf("unused Neo4j selector accepted=%d %s", code, out)
		}
	}
	write(t, "migrations/002_sql.up.sql", "CREATE TABLE private_sql (id INTEGER)")
	if out, code := runCLI(t, nil, "--driver", "neo4j", "-o", "json", "lint"); code != ExitError || decode(t, out).OK {
		t.Fatalf("Neo4j accepted SQL contamination=%d %s", code, out)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	cfg := config.Default()
	cfg.Database.Driver = config.Neo4jDriver
	if _, err := mcpGlobals(nil).lintMigrations(ctx, cfg); !errors.Is(err, context.Canceled) {
		t.Fatalf("Neo4j lint lost cancellation: %v", err)
	}
}

func TestNeo4jSessionsAndSQLScaffoldingUnavailable(t *testing.T) {
	neo4jCLICatalog(t)
	before := mongoCatalogSnapshot(t)
	for _, command := range [][]string{
		{"up", "--dry-run"}, {"up", "--expect-plan", "reviewed"}, {"down", "--dry-run"},
		{"status"}, {"validate"}, {"bootstrap"}, {"create", "invalid_sql"},
	} {
		args := append([]string{"--driver", "neo4j", "--dsn", "bolt://user:private-password@127.0.0.1:1", "-o", "json"}, command...)
		out, code := runCLI(t, nil, args...)
		if code != ExitError || decode(t, out).OK || !strings.Contains(out, "unavailable") || strings.Contains(out, "private-password") {
			t.Fatalf("Neo4j unsupported command %v=%d %s", command, code, out)
		}
	}
	cs := connectMCP(t, mcpGlobals(map[string]string{"GOMIGRATE_DRIVER": "neo4j", "GOMIGRATE_DSN": "bolt://127.0.0.1:1"}))
	for _, tool := range []string{"plan", "status", "validate", "apply", "rollback", "create_migration"} {
		args := map[string]any{}
		if tool == "create_migration" {
			args = map[string]any{"name": "invalid_sql", "up": cliNeo4jSchema}
		}
		env, failed := call(t, cs, tool, args)
		if !failed || env.OK || env.Error == nil || !strings.Contains(env.Error.Message, "unavailable") {
			t.Fatalf("Neo4j unsupported MCP %s=%+v", tool, env)
		}
	}
	if !reflect.DeepEqual(before, mongoCatalogSnapshot(t)) {
		t.Fatal("Neo4j refused operation changed catalog files")
	}
}
