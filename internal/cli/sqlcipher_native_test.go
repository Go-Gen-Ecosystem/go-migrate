// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-gen-ecosystem/go-migrate/sqlcipher"
)

func TestSQLCipherNativeCLIAndMCP(t *testing.T) {
	if os.Getenv("GOMIGRATE_TEST_SQLCIPHER_NATIVE") != "1" {
		t.Skip("enable with a SQLCipher-linked CGO build")
	}
	dir := t.TempDir()
	t.Logf("go-migrate/%s owns two encrypted databases and a migration catalog in %s until testing cleanup", t.Name(), dir)
	t.Chdir(dir)
	writeApprovalMigration(t)
	var material [32]byte
	if _, err := rand.Read(material[:]); err != nil {
		t.Fatal(err)
	}
	key := hex.EncodeToString(material[:])
	envFor := func(path string) map[string]string {
		return map[string]string{"GOMIGRATE_DRIVER": "sqlcipher", "GOMIGRATE_DSN": path, "GOMIGRATE_SQLCIPHER_KEY": key}
	}
	type database struct {
		env  map[string]string
		pool *sql.DB
	}
	open := func(name string) database {
		path := filepath.Join(dir, name)
		pool, err := sqlcipher.Open(t.Context(), path, key)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := pool.Close(); err != nil {
				t.Error(err)
			}
		})
		return database{envFor(path), pool}
	}
	a, b := open("a.db"), open("b.db")
	preview := func(db database) string {
		out, code := runCLI(t, db.env, "up", "--dry-run", "-o", "json")
		if code != ExitOK || strings.Contains(out, key) {
			t.Fatal("encrypted CLI preview failed or exposed the key")
		}
		return planID(t, decode(t, out))
	}
	aID, bID := preview(a), preview(b)
	if aID == bID {
		t.Fatal("distinct encrypted files yielded the same approval")
	}
	g := mcpGlobals(a.env)
	cs := connectMCP(t, g)
	if getApproval(t, cs, "plan", nil).PlanID != aID {
		t.Fatal("MCP and CLI disagree about the same encrypted file")
	}
	assertApprovalError(t, cs, "apply", approvalArgs(aID), "operator_approval_required")
	assertApprovalError(t, connectMCP(t, mcpGlobals(b.env), newMCPGrant("apply", aID, false)), "apply", approvalArgs(aID), "plan_changed")
	assertApprovalCount(t, b.pool, "SELECT count(*) FROM sqlite_schema WHERE name IN ('approved_widget','gomigrate_history')", 0)
	granted := connectMCP(t, g, newMCPGrant("apply", aID, false))
	assertSuccessfulApproval(t, granted, "apply", aID)
	assertApprovalError(t, granted, "apply", approvalArgs(aID), "operator_approval_required")
	assertApprovalCount(t, a.pool, "SELECT count(*) FROM sqlite_schema WHERE name='approved_widget'", 1)
	assertApprovalCount(t, a.pool, "SELECT count(*) FROM gomigrate_history", 1)
	down := getApproval(t, cs, "plan", map[string]any{"direction": "down"})
	out, code := runCLI(t, a.env, "down", "--expect-plan", down.PlanID, "-o", "json")
	if code != ExitOK || strings.Contains(out, key) {
		t.Fatal("encrypted CLI rollback failed or exposed the key")
	}
	assertApprovalCount(t, a.pool, "SELECT count(*) FROM sqlite_schema WHERE name='approved_widget'", 0)
	assertApprovalCount(t, a.pool, "SELECT count(*) FROM gomigrate_history", 0)
}
