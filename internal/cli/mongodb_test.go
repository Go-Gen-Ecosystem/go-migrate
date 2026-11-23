// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/config"
)

const cliMongoCommands = `[{"insert":"items","documents":[{"_id":{"$numberLong":"1"},"name":"ready"}]}]`

func mongoCLIFiles(t *testing.T) {
	t.Helper()
	if err := os.MkdirAll("migrations/nested", 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, "migrations/nested/001_insert_items.up.json", cliMongoCommands)
}

func TestMongoDBNativeLintOffline(t *testing.T) {
	t.Chdir(t.TempDir())
	mongoCLIFiles(t)
	for _, args := range [][]string{
		{"--driver", "mongodb", "lint"},
		{"--driver", "mongodb", "lint", "--fail-on", "never"},
		{"--dsn", "mongodb://fixture-user:fixture-secret@not-a-real-server.invalid/db", "lint"},
		{"--dsn", "mongodb+srv://fixture-user:fixture-secret@not-a-real-server.invalid/db", "lint"},
	} {
		out, code := runCLI(t, nil, args...)
		if code != ExitOK || !strings.Contains(out, "command catalog is valid") || strings.Contains(out, "fixture-secret") {
			t.Fatalf("offline lint=%d %s", code, out)
		}
	}
	out, code := runCLI(t, nil, "--driver", "mongodb", "-o", "json", "lint")
	env := decode(t, out)
	var data struct {
		Findings []json.RawMessage `json:"findings"`
	}
	if err := json.Unmarshal(env.Data, &data); err != nil || code != ExitOK || !env.OK || env.Command != "lint" || data.Findings == nil || len(data.Findings) != 0 {
		t.Fatalf("native JSON lint=%d %s (%v)", code, out, err)
	}
	if out, code := runCLI(t, nil, "--driver", "mongodb", "-o", "github", "lint"); code != ExitOK || strings.Contains(out, "::warning") || strings.Contains(out, "::error") {
		t.Fatalf("native annotations=%d %s", code, out)
	}
	if out, code := runCLI(t, nil, "--driver", "mongodb", "lint", "--fail-on", "invalid"); code != ExitError {
		t.Fatalf("invalid threshold=%d %s", code, out)
	}
}

func TestMongoDBNativeLintNeverExpandsCredentials(t *testing.T) {
	t.Chdir(t.TempDir())
	mongoCLIFiles(t)
	write(t, ".gomigrate.yaml", `database:
  driver: mongodb
  dsn: mongodb://${MONGO_UNUSED_USER}:${MONGO_UNUSED_PASSWORD}@not-a-real-server.invalid/db
  host: ${MONGO_UNUSED_HOST}
  name: ${MONGO_UNUSED_DATABASE}
  user: ${MONGO_UNUSED_USER}
  password: ${MONGO_UNUSED_PASSWORD}
`)
	var out, stderr bytes.Buffer
	lookup := func(name string) (string, bool) {
		if strings.HasPrefix(name, "MONGO_UNUSED_") {
			t.Errorf("offline validation expanded connection field %s", name)
		}
		return "", false
	}
	code := Run(t.Context(), "test", []string{"lint"}, &out, &stderr, lookup)
	if code != ExitOK || !strings.Contains(out.String(), "command catalog is valid") || strings.Contains(out.String()+stderr.String(), "MONGO_UNUSED_") {
		t.Fatalf("credential-free validation=%d stdout=%s stderr=%s", code, &out, &stderr)
	}
}

func TestMongoDBHintDoesNotOverrideExplicitSQLLint(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.Mkdir("migrations", 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, "migrations/1_items.sql", "-- +migrate Up\nCREATE TABLE items(id INTEGER);\n-- +migrate Down\nDROP TABLE items;")
	out, code := runCLI(t, map[string]string{"GOMIGRATE_DSN": "mongodb://fixture-user:fixture-secret@not-a-real-server.invalid/db"}, "--driver", "sqlite", "lint")
	if code != ExitOK || !strings.Contains(out, "No findings.") || strings.Contains(out, "MongoDB") || strings.Contains(out, "fixture-secret") {
		t.Fatalf("SQL lint override=%d %s", code, out)
	}
}

func TestMongoDBNativeLintRejectsBrokenCatalogs(t *testing.T) {
	for _, tc := range []struct{ name, file, body string }{
		{name: "malformed command", file: "001_bad.up.json", body: `[{"insert":"items","documents":`},
		{name: "duplicate fields", file: "001_bad.up.json", body: `[{"insert":"items","insert":"private-command-secret"}]`},
		{name: "SQL contamination", file: "002_wrong.sql", body: "SELECT 1;"},
		{name: "misnamed JSON", file: "bad.json", body: cliMongoCommands},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			mongoCLIFiles(t)
			write(t, "migrations/"+tc.file, tc.body)
			out, code := runCLI(t, nil, "--driver", "mongodb", "-o", "json", "lint", "--fail-on", "never")
			env := decode(t, out)
			if code != ExitError || env.OK || env.Error == nil || !strings.Contains(env.Error.Message, tc.file) || strings.Contains(out, "private-command-secret") {
				t.Fatalf("broken catalog=%d %s", code, out)
			}
		})
	}
}

func TestMongoDBNativeLintRejectsSQLSourcesAndFilters(t *testing.T) {
	t.Chdir(t.TempDir())
	mongoCLIFiles(t)
	for _, args := range [][]string{
		{"--github-source", "acme/catalog@" + cliGitHubCommit},
		{"--github-enterprise-source", "acme/catalog@" + cliGitHubCommit},
		{"--gitlab-source", "acme/catalog@" + cliGitHubCommit},
		{"--bitbucket-source", "acme/catalog@" + cliGitHubCommit},
		{"--s3-source", "s3://fixture-bucket/manifest.json#" + strings.Repeat("a", 64)},
		{"--gcs-source", "gs://fixture-bucket/manifest.json?generation=1#" + strings.Repeat("a", 64)},
		{"--context", "production"}, {"--label", "safe"}, {"--placeholder", "name=items"},
	} {
		args = append([]string{"--driver", "mongodb", "-o", "json"}, args...)
		args = append(args, "lint")
		out, code := runCLI(t, map[string]string{"GOMIGRATE_GHES_URL": "https://enterprise.invalid"}, args...)
		env := decode(t, out)
		if code != ExitError || env.OK || env.Error == nil || env.Error.Code != "invalid_argument" || !strings.Contains(env.Error.Message, "MongoDB command validation") {
			t.Fatalf("SQL-only source/filter=%d %s", code, out)
		}
	}
}

func TestMongoDBNativeMCPLintIsReadOnly(t *testing.T) {
	t.Chdir(t.TempDir())
	mongoCLIFiles(t)
	write(t, ".gomigrate.yaml", "database: {driver: mongodb, dsn: 'mongodb://${MONGO_UNUSED_USER}:${MONGO_UNUSED_PASSWORD}@not-a-real-server.invalid/db'}\n")
	g := mcpGlobals(nil)
	cs := connectMCP(t, g)
	before := mongoCatalogSnapshot(t)
	if env, failed := call(t, cs, "lint", nil); failed || !env.OK {
		t.Fatalf("native MCP lint=%+v", env)
	}
	if env, failed := call(t, cs, "create_migration", map[string]any{"name": "forbidden", "up": "CREATE TABLE wrong(id INT);"}); !failed || env.OK || env.Error == nil || !strings.Contains(env.Error.Message, "MongoDB command creation") {
		t.Fatalf("native MCP SQL create=%+v", env)
	}
	after := mongoCatalogSnapshot(t)
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("native MCP changed catalog contents: before=%v after=%v", before, after)
	}
	write(t, "migrations/002_bad.up.json", `[{"insert":"items","documents":`)
	if env, failed := call(t, cs, "lint", nil); !failed || env.OK || env.Error == nil || !strings.Contains(env.Error.Message, "002_bad.up.json") {
		t.Fatalf("broken native MCP lint=%+v", env)
	}
}

func mongoCatalogSnapshot(t *testing.T) map[string]string {
	t.Helper()
	snapshot := make(map[string]string)
	err := filepath.WalkDir("migrations", func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			snapshot[name+"/"] = ""
			return nil
		}
		data, err := os.ReadFile(name)
		if err != nil {
			return err
		}
		snapshot[name] = string(data)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return snapshot
}

func TestMongoDBNativeCreateAndApprovalRequired(t *testing.T) {
	t.Chdir(t.TempDir())
	mongoCLIFiles(t)
	write(t, ".gomigrate.yaml", `database:
  driver: mongodb
  dsn: mongodb://${MONGO_UNUSED_USER}:${MONGO_UNUSED_PASSWORD}@not-a-real-server.invalid/db
migrations:
  dir: migrations
  placeholders: {unused: '${MONGO_UNUSED_SQL_PLACEHOLDER}'}
`)
	out, code := runCLI(t, nil, "-o", "json", "create", "must_not_write_sql")
	env := decode(t, out)
	if code != ExitError || env.OK || env.Error == nil || !strings.Contains(env.Error.Message, "MongoDB command creation") {
		t.Fatalf("native SQL create=%d %s", code, out)
	}
	entries, err := os.ReadDir("migrations")
	if err != nil || len(entries) != 1 {
		t.Fatalf("native create wrote local SQL or lock files: %v, %d entries", err, len(entries))
	}
	// Native execution requires approval before any database operation.
	if err := os.Remove(".gomigrate.yaml"); err != nil {
		t.Fatal(err)
	}
	out, code = runCLI(t, nil, "--driver", "mongodb", "--dsn", "mongodb://fixture-user:fixture-secret@127.0.0.1:1/unit", "-o", "json", "up")
	env = decode(t, out)
	if code != ExitError || env.OK || env.Error == nil || !strings.Contains(env.Error.Message, "--expect-plan") || strings.Contains(out, "fixture-secret") {
		t.Fatalf("native execution=%d %s", code, out)
	}
}

func TestMongoDBCLIRejectsSQLFlagsAndUnapprovedWrites(t *testing.T) {
	t.Chdir(t.TempDir())
	mongoCLIFiles(t)
	for _, tc := range []struct {
		args []string
		want string
	}{
		{args: []string{"up"}, want: "--expect-plan"},
		{args: []string{"up", "--expect-plan="}, want: "--expect-plan"},
		{args: []string{"up", "--expect-plan", " "}, want: "--expect-plan"},
		{args: []string{"down"}, want: "--expect-plan"},
		{args: []string{"up", "--sql", "--dry-run"}, want: "--sql"},
		{args: []string{"down", "--sql"}, want: "--sql"},
		{args: []string{"down", "--to-tag", "release", "--dry-run"}, want: "--to-tag"},
		{args: []string{"down", "--to-tag=", "--dry-run"}, want: "--to-tag"},
		{args: []string{"redo"}, want: "unsupported"},
		{args: []string{"repair", "1", "--clear-failed"}, want: "unsupported"},
		{args: []string{"mark-applied", "1"}, want: "unsupported"},
		{args: []string{"baseline", "--version", "1"}, want: "unsupported"},
		{args: []string{"tag", "release"}, want: "unsupported"},
	} {
		args := append([]string{"--driver", "mongodb", "--dsn", "mongodb://127.0.0.1:1/unit", "-o", "json"}, tc.args...)
		out, code := runCLI(t, nil, args...)
		env := decode(t, out)
		if code != ExitError || env.OK || env.Error == nil || env.Error.Code != "invalid_argument" || !strings.Contains(env.Error.Message, tc.want) {
			t.Fatalf("native argument guard %v=%d %s", tc.args, code, out)
		}
	}
}

func TestMongoDBInitHasNativeStarterAndSQLBootstrapCannotCreateDB(t *testing.T) {
	t.Chdir(t.TempDir())
	out, code := runCLI(t, nil, "init", "--init-driver", "mongodb")
	if code != ExitOK || !strings.Contains(out, "gomigrate bootstrap") || !strings.Contains(out, "*.up.json") || strings.Contains(out, "gomigrate create") {
		t.Fatalf("native init=%d %s", code, out)
	}
	cfg, err := config.Load(".gomigrate.yaml", true, config.Overrides{}, envFunc(nil), config.ForConnection)
	if err != nil || cfg.Database.Driver != config.MongoDBDriver || cfg.Database.DSN != "mongodb://localhost:27017/app" || cfg.Migrations.Table != "" || cfg.Migrations.LockTimeout != 0 {
		t.Fatalf("native starter=%+v error=%v", cfg, err)
	}
	if err := os.Remove(".gomigrate.yaml"); err != nil {
		t.Fatal(err)
	}
	out, code = runCLI(t, nil, "--driver", "sqlite", "--dsn", "must-not-create.db", "-o", "json", "bootstrap")
	env := decode(t, out)
	if code != ExitError || env.OK || env.Error == nil {
		t.Fatalf("SQL bootstrap=%d %s", code, out)
	}
	if _, err := os.Stat("must-not-create.db"); !os.IsNotExist(err) {
		t.Fatalf("SQL bootstrap opened a database: %v", err)
	}
}

func TestNativeMongoPlanPrinterPreservesCommandStrings(t *testing.T) {
	commands := []string{
		`{"insert":"items","documents":[{"value":{"$numberLong":"9007199254740993"}}]}`,
		`{"createIndexes":"items","indexes":[{"key":{"second":1,"first":-1},"name":"ordered"}]}`,
	}
	data := planJSON{DryRun: true, Direction: "up", PlanID: strings.Repeat("a", 64), Migrations: []migrationJSON{{Version: "1", Description: "native", Source: "1_native.up.json", Commands: commands}}}
	var out bytes.Buffer
	p := printer{w: &out, command: "up"}
	p.planData(data, "mongodb")
	if p.err != nil || !strings.Contains(out.String(), commands[0]+"\n") || !strings.Contains(out.String(), commands[1]+"\n") || strings.Index(out.String(), commands[0]) >= strings.Index(out.String(), commands[1]) {
		t.Fatalf("native text plan=%s error=%v", &out, p.err)
	}
	out.Reset()
	p.json = true
	p.planData(data, "mongodb")
	env := decode(t, out.String())
	var decoded struct {
		Migrations []struct {
			Commands []string `json:"commands"`
		} `json:"migrations"`
	}
	if err := json.Unmarshal(env.Data, &decoded); err != nil || !env.OK || len(decoded.Migrations) != 1 || !reflect.DeepEqual(decoded.Migrations[0].Commands, commands) {
		t.Fatalf("native JSON plan=%s error=%v", &out, err)
	}
}

func TestNativeMongoUnknownCommitOmitsAppliedData(t *testing.T) {
	data := runJSON{Direction: "up", Applied: []migrationJSON{}}
	err := errors.Join(migrate.ErrCommitOutcomeUnknown, errors.New("transport fixture failure"))
	wrapped := withData(err, nativeRunData(data, err))
	env := errEnvelope("up", wrapped)
	var out bytes.Buffer
	if encodeErr := encode(&out, env); encodeErr != nil {
		t.Fatal(encodeErr)
	}
	var raw map[string]json.RawMessage
	if decodeErr := json.Unmarshal(out.Bytes(), &raw); decodeErr != nil {
		t.Fatal(decodeErr)
	}
	if _, present := raw["data"]; present {
		t.Fatalf("unknown outcome implied an applied result: %s", &out)
	}
	if !errors.Is(wrapped, migrate.ErrCommitOutcomeUnknown) || nativeRunData(data, errors.New("known failure")) == nil {
		t.Fatal("known/unknown outcomes were conflated")
	}
}
