// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/config"
	engine "modernc.org/ql"
)

func qlCLISources(t *testing.T) string {
	t.Helper()
	t.Logf("project=go-migrate owner=%s resource=planned private QL source/database directory and in-process MCP transports; termination=close each native runner and MCP transport, testing directory cleanup", t.Name())
	dir := t.TempDir()
	t.Logf("project=go-migrate owner=%s resource=%s; termination=testing cleanup", t.Name(), dir)
	t.Chdir(dir)
	if err := os.Mkdir("migrations", 0700); err != nil {
		t.Fatal(err)
	}
	write(t, "migrations/1_events.up.sql", "CREATE TABLE events (eventID int64, message string)")
	write(t, "migrations/1_events.down.sql", "DROP TABLE events")
	return dir
}

func qlCLISuccess(t *testing.T, values map[string]string, args ...string) testEnvelope {
	t.Helper()
	out, code := runCLI(t, values, append(args, "-o", "json")...)
	e := decode(t, out)
	if code != ExitOK || !e.OK || e.Error != nil {
		t.Fatalf("QL CLI %v failed: %s", args, out)
	}
	return e
}

func qlCLIPlan(t *testing.T, e testEnvelope) (string, string) {
	t.Helper()
	var plan struct {
		PlanID        string `json:"plan_id"`
		OwnershipMode string `json:"ownership_mode"`
		Warning       string `json:"warning"`
		Migrations    []struct {
			Statements        []string `json:"statements"`
			AutomaticRollback bool     `json:"automatic_rollback"`
		} `json:"migrations"`
	}
	if err := json.Unmarshal(e.Data, &plan); err != nil || len(plan.PlanID) != 64 || len(plan.Migrations) != 1 || len(plan.Migrations[0].Statements) != 1 || plan.OwnershipMode != "marked" || plan.Warning == "" || !plan.Migrations[0].AutomaticRollback {
		t.Fatalf("QL review omitted scoped SQL/ownership: %s (%v)", e.Data, err)
	}
	return plan.PlanID, plan.Migrations[0].Statements[0]
}

func TestQLNativeCLIAndMCPDefaultWorkflow(t *testing.T) {
	dir := qlCLISources(t)
	values := map[string]string{config.EnvDriver: config.QLDriver, config.EnvDSN: filepath.Join(dir, "native.db")}
	qlCLISuccess(t, values, "lint")
	if out, code := runCLI(t, values, "up", "--dry-run", "-o", "json"); code != ExitError || decode(t, out).Error == nil {
		t.Fatal("missing QL database preview succeeded")
	}
	if _, err := os.Stat(values[config.EnvDSN]); !os.IsNotExist(err) {
		t.Fatalf("QL preview created target: %v", err)
	}
	qlCLISuccess(t, values, "bootstrap")
	id, sql := qlCLIPlan(t, qlCLISuccess(t, values, "up", "--dry-run"))
	if !strings.Contains(sql, "CREATE TABLE") || !strings.Contains(sql, "gomigrate_ql_") {
		t.Fatal("QL preview omitted actual ownership index dispatch")
	}
	if out, code := runCLI(t, values, "up", "-o", "json"); code != ExitError || decode(t, out).Error == nil {
		t.Fatal("unapproved QL apply accepted")
	}
	qlCLISuccess(t, values, "up", "--expect-plan", id)
	receipt := qlCLISuccess(t, values, "receipt", "--plan-id", id)
	var observed struct {
		Found   bool `json:"found"`
		Receipt *struct {
			PlanID string `json:"plan_id"`
		} `json:"receipt"`
	}
	if err := json.Unmarshal(receipt.Data, &observed); err != nil || !observed.Found || observed.Receipt == nil || observed.Receipt.PlanID != id {
		t.Fatalf("QL CLI missing committed receipt: %s", receipt.Data)
	}
	down, _ := qlCLIPlan(t, qlCLISuccess(t, values, "down", "--dry-run"))
	qlCLISuccess(t, values, "down", "--expect-plan", down)
	preview := connectMCP(t, mcpGlobals(values))
	p := getApproval(t, preview, "plan", nil)
	assertApprovalError(t, preview, "apply", approvalArgs(p.PlanID), "operator_approval_required")
	operator := connectMCP(t, mcpGlobals(values), newMCPGrant("apply", p.PlanID, false))
	assertSuccessfulApproval(t, operator, "apply", p.PlanID)
	assertApprovalError(t, operator, "apply", approvalArgs(p.PlanID), "operator_approval_required")
	qlCLISuccess(t, values, "validate")
}

func TestQLInitAndUnsupportedNativeSelectors(t *testing.T) {
	dir := qlCLISources(t)
	if _, err := run(t, nil, "init", "--init-driver", "ql"); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(config.DefaultPath)
	if err != nil || !strings.Contains(string(body), "driver: ql") {
		t.Fatal("QL init omitted native profile")
	}
	if _, err := os.Stat(filepath.Join(dir, "app.db")); !os.IsNotExist(err) {
		t.Fatal("QL init created a database")
	}
	if _, err := run(t, map[string]string{config.EnvDriver: config.QLDriver}, "create", "unsupported"); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatalf("QL scaffolding reached generic SQL: %v", err)
	}
	for _, operation := range []string{"status", "up"} {
		if out, code := runCLI(t, map[string]string{config.EnvDriver: "sqlite", config.EnvDSN: "ql:///private-detail.db"}, operation, "-o", "json"); code != ExitError || decode(t, out).Error == nil || decode(t, out).Error.Code != "invalid_argument" {
			t.Fatal("QL URI reached a foreign SQL driver")
		}
	}
	// A recognized format-2 header must be rejected before the engine can
	// recover or modify its existing WAL. Both files are private test sentinels.
	format2 := make([]byte, 32)
	copy(format2, []byte("\x61\xdbql"))
	filename := filepath.Join(dir, "format2.db")
	wal := engine.WalName(filename)
	if !filepath.IsAbs(wal) || filepath.Dir(wal) != dir {
		t.Fatal("format-2 WAL sentinel escaped its private directory")
	}
	walBytes := []byte("preserve this private format-2 WAL sentinel")
	t.Logf("project=go-migrate owner=%s resources=%s,%s; recognized format-2 header and WAL sentinel; termination=testing directory cleanup", t.Name(), filename, wal)
	if err := os.WriteFile(filename, format2, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(wal, walBytes, 0600); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	values := map[string]string{config.EnvDriver: config.QLDriver, config.EnvDSN: filename}
	for _, args := range [][]string{{"status"}, {"up", "--dry-run"}, {"bootstrap"}} {
		out, code := runCLI(t, values, append(args, "-o", "json")...)
		e := decode(t, out)
		if code != ExitError || e.Error == nil || e.Error.Code != "ql_unsupported_format" || !strings.Contains(e.Error.Message, "file format 1 only") {
			t.Fatalf("format-2 CLI contract: %s", out)
		}
		for path, expected := range map[string][]byte{filename: format2, wal: walBytes} {
			actual, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(actual, expected) {
				t.Fatalf("format-2 refusal changed private file %s: %v", path, err)
			}
		}
		after, err := os.ReadDir(dir)
		if err != nil || len(after) != len(before) {
			t.Fatal("format-2 refusal changed directory inventory")
		}
		for i, entry := range before {
			if after[i].Name() != entry.Name() {
				t.Fatal("format-2 refusal created/replaced a sidecar")
			}
		}
	}
	if help, err := run(t, nil, "--help"); err != nil || !strings.Contains(help, "QL file format 1 only") {
		t.Fatal("QL driver help omitted the verified format restriction")
	}
}
