// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestFirebirdOfflineProfileFromInitThroughMCP(t *testing.T) {
	t.Chdir(t.TempDir())
	if out, code := runCLI(t, nil, "init", "--init-driver", "firebird"); code != ExitOK || !strings.Contains(out, "version_description.up.sql") {
		t.Fatalf("native init = %d %s", code, out)
	}
	write(t, "migrations/1_events.sql", "-- +migrate Up\nRECREATE TABLE events (id INTEGER PRIMARY KEY);\n-- +migrate Down\nDROP TABLE events;")
	write(t, "migrations/2_other.sql", "-- +migrate DBMS postgres\nDROP TABLE unrelated;")
	write(t, ".gomigrate.yaml", "database:\n  dsn: firebird://${FB_TEST_USER}:${FB_TEST_PASSWORD}@unused.invalid/example\nmigrations:\n  dir: migrations\n")
	out, code := runCLI(t, nil, "-o", "json", "lint", "--fail-on", "warning")
	if code != ExitLint {
		t.Fatalf("lint = %d %s", code, out)
	}
	assertFirebirdFinding(t, decode(t, out))
	cs := connectMCP(t, mcpGlobals(nil))
	env, failed := call(t, cs, "lint", nil)
	if failed {
		t.Fatalf("MCP lint = %+v", env.Error)
	}
	assertFirebirdFinding(t, env)
	write(t, ".gomigrate.yaml", "database:\n  driver: firebird\n  dsn: firebird://unused.invalid/example\nmigrations:\n  dir: migrations\n")
	if env, failed := call(t, cs, "plan", nil); !failed || env.Error == nil || env.Error.Code != "bad_file_name" {
		t.Fatalf("MCP online plan = %+v", env.Error)
	}
	out, code = runCLI(t, nil, "--driver", "postgres", "--dsn", "firebird://private-marker@127.0.0.1:1/example", "-o", "json", "up", "--dry-run")
	if code != ExitError || decode(t, out).Error.Code != "invalid_argument" || strings.Contains(out, "private-marker") {
		t.Fatalf("conflicting online selector = %d %s", code, out)
	}
	write(t, "migrations/1_events.sql", "SET TERM ^ ;\n")
	env, failed = call(t, cs, "lint", nil)
	if !failed || env.Error == nil || env.Error.Code != "firebird_isql_terminator" {
		t.Fatalf("MCP accepted an isql client command: %+v", env)
	}
}

func assertFirebirdFinding(t *testing.T, env testEnvelope) {
	t.Helper()
	var result findingsJSON
	if err := json.Unmarshal(env.Data, &result); err != nil || !env.OK {
		t.Fatalf("invalid findings: %+v %v", env, err)
	}
	found := false
	for _, f := range result.Findings {
		if f.Source != "1_events.sql" {
			t.Fatalf("included foreign migration: %+v", f)
		}
		found = found || f.Rule == "firebird-recreate-table" && f.Statement == 1
	}
	if !found {
		t.Fatalf("missing RECREATE TABLE finding: %+v", result)
	}
}
