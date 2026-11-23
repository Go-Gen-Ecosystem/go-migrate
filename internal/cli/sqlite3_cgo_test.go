// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestCLIExplicitSQLite3DriverPreservesTargetApproval(t *testing.T) {
	dir := t.TempDir()
	db := filepath.Join(dir, "catalog.db")
	write(t, filepath.Join(dir, "1_accounts.sql"), "-- +migrate Up\nCREATE TABLE accounts (id INTEGER);\n-- +migrate Down\nDROP TABLE accounts;")
	command := func(driver string, args ...string) (string, int) {
		return runCLI(t, nil, append([]string{"--driver", driver, "--dir", dir, "--dsn", db, "-o", "json"}, args...)...)
	}
	native, code := command("sqlite3-cgo", "up", "--dry-run")
	if !slices.Contains(sql.Drivers(), "sqlite3") {
		if code != ExitError || !strings.Contains(strings.ToLower(native), "cgo") {
			t.Fatalf("unavailable driver: %s", native)
		}
		if _, err := os.Stat(db); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("unavailable driver touched the database: %v", err)
		}
		return
	}
	if code != ExitOK {
		t.Fatal(native)
	}
	id := planID(t, decode(t, native))
	for _, driver := range []string{"sqlite", "sqlite3"} {
		preview, code := command(driver, "up", "--dry-run")
		if code != ExitOK || planID(t, decode(t, preview)) != id {
			t.Fatalf("%s disagreed on the identity of the same SQLite file: %s", driver, preview)
		}
	}
	if result, code := command("sqlite3-cgo", "up", "--expect-plan", id); code != ExitOK {
		t.Fatal(result)
	}
	if result, code := command("sqlite", "down"); code != ExitOK {
		t.Fatal(result)
	}
}
