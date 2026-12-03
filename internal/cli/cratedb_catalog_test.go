// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"bytes"
	"os"
	"strings"
	"testing"

	"github.com/go-gen-ecosystem/go-migrate/internal/config"
)

func TestCrateDBOfflineCatalogThroughCLIAndMCP(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.Mkdir("migrations", 0700); err != nil {
		t.Fatal(err)
	}
	write(t, "migrations/1_events.up.sql", "CREATE TABLE events (id INTEGER PRIMARY KEY, message TEXT)")
	write(t, "migrations/1_events.down.sql", "DROP TABLE events")
	write(t, config.DefaultPath, "database:\n  dsn: cratedb://${UNUSED_USER}:${UNUSED_PASSWORD}@private.invalid/doc\nmigrations:\n  dir: migrations\n")
	var out, stderr bytes.Buffer
	code := Run(t.Context(), "test", []string{"lint"}, &out, &stderr, func(key string) (string, bool) {
		if strings.HasPrefix(key, "UNUSED_") {
			t.Fatalf("offline CrateDB opened credentials: %q", key)
		}
		return "", false
	})
	if code != ExitOK || !strings.Contains(out.String(), "offline structural validation only") {
		t.Fatalf("lint returned %d: %s %s", code, &out, &stderr)
	}
	if text, code := runCLI(t, nil, "--driver", " CrateDB ", "lint"); code != ExitOK || !strings.Contains(text, "CrateDB table catalog is valid") {
		t.Fatalf("explicit case-insensitive profile did not select the native catalog: %d %s", code, text)
	}
	client := connectMCP(t, mcpGlobals(map[string]string{config.EnvDriver: config.CrateDBDriver}))
	if env, failed := call(t, client, "lint", nil); failed || !env.OK {
		t.Fatalf("MCP lint rejected valid catalog: %+v", env)
	}
	write(t, "migrations/1_events.down.sql", "DROP TABLE other")
	if env, failed := call(t, client, "lint", nil); !failed || env.OK {
		t.Fatalf("MCP accepted a mismatched rollback: %+v", env)
	}
	if out, code := runCLI(t, nil, "-o", "json", "--driver", "cratedb", "lint"); code == ExitOK || !strings.Contains(out, "rollback must drop") {
		t.Fatalf("CLI did not diagnose a mismatched rollback: %d %s", code, out)
	}
}

func TestCrateDBRejectsInvalidRoutesAndSQLScaffolding(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, args := range [][]string{
		{"--dsn", "cratedb://private-password@127.0.0.1/doc", "bootstrap"},
		{"--driver", "postgres", "--dsn", "cratedb://private-password@127.0.0.1/doc", "status"},
		{"--driver", "cratedb", "--dsn", "postgres://private-password@127.0.0.1/doc", "bootstrap"},
		{"--driver", "cratedb", "create", "demo"},
		{"--driver", "cratedb", "--cluster", "ignored", "lint"},
		{"--driver", "cratedb", "--baseline-on-migrate", "1", "lint"},
	} {
		out, code := runCLI(t, nil, append([]string{"-o", "json"}, args...)...)
		env := decode(t, out)
		if code != ExitError || env.Error == nil || env.Error.Code != "invalid_argument" || strings.Contains(out, "private-password") {
			t.Fatalf("invalid route or unsupported option: %d %s", code, out)
		}
	}
	if entries, err := os.ReadDir("."); err != nil || len(entries) != 0 {
		t.Fatal("refused operation created files")
	}
}

func TestCrateDBInitProducesNativeStarter(t *testing.T) {
	t.Chdir(t.TempDir())
	out, code := runCLI(t, nil, "init", "--init-driver", "cratedb")
	if code != ExitOK || !strings.Contains(out, "bootstrap") {
		t.Fatalf("native init: %d %s", code, out)
	}
	cfg, err := os.ReadFile(config.DefaultPath)
	if err != nil || !strings.Contains(string(cfg), "cratedb://localhost:5432/doc?gomigrate_schema=app&sslmode=verify-full") {
		t.Fatalf("native starter configuration: %s %v", cfg, err)
	}
}
