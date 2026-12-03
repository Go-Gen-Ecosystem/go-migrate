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

func TestRQLiteCatalogOfflineThroughCLIAndMCP(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.Mkdir("migrations", 0700); err != nil {
		t.Fatal(err)
	}
	write(t, "migrations/1_events.up.sql", "CREATE TABLE Events (id INTEGER PRIMARY KEY, message TEXT)")
	write(t, "migrations/1_events.down.sql", "DROP TABLE \"EVENTS\"")
	write(t, config.DefaultPath, "database:\n  dsn: rqlite://${UNUSED_USER}:${UNUSED_PASSWORD}@private.invalid\nmigrations:\n  dir: migrations\n")
	var stdout, stderr bytes.Buffer
	code := Run(t.Context(), "test", []string{"lint"}, &stdout, &stderr, func(key string) (string, bool) {
		if strings.HasPrefix(key, "UNUSED_") {
			t.Fatalf("offline lint requested a connection credential: %s", key)
		}
		return "", false
	})
	if code != ExitOK || !strings.Contains(stdout.String(), "rqlite table catalog is valid") {
		t.Fatalf("lint=%d %s %s", code, &stdout, &stderr)
	}
	client := connectMCP(t, mcpGlobals(map[string]string{config.EnvDriver: "rqlite"}))
	if e, failed := call(t, client, "lint", nil); failed || !e.OK {
		t.Fatalf("MCP rejected the valid catalog: %+v", e)
	}
	write(t, "migrations/1_events.down.sql", "DROP TABLE different_table")
	if e, failed := call(t, client, "lint", nil); !failed || e.OK {
		t.Fatalf("MCP accepted an unrelated DROP: %+v", e)
	}
}

func TestRQLiteRefusesIncompleteConnectionsAndUnsupportedSourceOptions(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, args := range [][]string{
		{"--driver", " RqLiTe ", "up"},
		{"--dsn", "rqlite://private-credential@127.0.0.1", "status"},
		{"--driver", "sqlite", "--dsn", "rqlite://private-credential@127.0.0.1", "up"},
		{"--driver", "rqlite", "create", "test"},
		{"--driver", "rqlite", "--baseline-on-migrate", "1", "lint"},
		{"--driver", "rqlite", "--cluster", "ignored", "lint"},
	} {
		out, code := runCLI(t, nil, append([]string{"-o", "json"}, args...)...)
		e := decode(t, out)
		if code != ExitError || e.Error == nil || e.Error.Code != "invalid_argument" || strings.Contains(out, "private-credential") {
			t.Fatalf("unsupported request: %d %s", code, out)
		}
	}
	if entries, err := os.ReadDir("."); err != nil || len(entries) != 0 {
		t.Fatal("refused request created files")
	}
}
