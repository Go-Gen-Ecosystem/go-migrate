// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package rqlite_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-gen-ecosystem/go-migrate/rqlite"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestCLINativeRestoreApproval(t *testing.T) {
	binary := os.Getenv("GOMIGRATE_TEST_RQLITE_BINARY")
	if binary == "" {
		t.Skip("set GOMIGRATE_TEST_RQLITE_BINARY to the exact CLI executable under test")
	}
	info, err := os.Stat(binary)
	if err != nil || !filepath.IsAbs(binary) || !info.Mode().IsRegular() {
		t.Fatal("native CLI proof requires an existing absolute executable path")
	}
	f := newExclusiveRqliteFixture(t)
	var entropy [32]byte
	if _, err := rand.Read(entropy[:]); err != nil {
		t.Fatal(err)
	}
	token := hex.EncodeToString(entropy[:])
	name := "gm_cli_" + token[:24]
	dir := filepath.Join(os.TempDir(), "go-migrate-rqlite-cli-"+token)
	files := map[string]string{
		"1_owned.up.sql":   "CREATE TABLE " + name + " (id INTEGER PRIMARY KEY, owner TEXT NOT NULL)",
		"1_owned.down.sql": "DROP TABLE " + name,
	}
	t.Logf("project=go-migrate owner=%s run=%s directory=%s objects=gomigrate_target,gomigrate_events,%s; cleanup closes/waits owned subprocesses, verifies bindings/schema/row, restores empty in-memory snapshot and removes exact authored files", t.Name(), token, dir, name)
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal("cannot create exclusive CLI source directory")
	}
	t.Cleanup(func() {
		entries, err := os.ReadDir(dir)
		if err != nil || len(entries) != len(files) {
			t.Error("retained CLI source directory: contents not exclusively owned")
			return
		}
		for _, entry := range entries {
			want, ok := files[entry.Name()]
			data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
			if !ok || entry.Type()&os.ModeSymlink != 0 || err != nil || string(data) != want {
				t.Error("retained CLI source directory: file ownership changed")
				return
			}
		}
		for name := range files {
			if err := os.Remove(filepath.Join(dir, name)); err != nil {
				t.Error("remove exact owned CLI source failed")
				return
			}
		}
		if err := os.Remove(dir); err != nil {
			t.Error("remove empty owned CLI source directory failed")
		}
	})
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o600); err != nil {
			t.Fatal("cannot write owned CLI migration")
		}
	}
	g0 := rqlite.Target{DeploymentID: "stage-a", RestoreGeneration: token}
	gpre := rqlite.Target{DeploymentID: "stage-a", RestoreGeneration: strings.Repeat("a", 64)}
	g1 := rqlite.Target{DeploymentID: "stage-a", RestoreGeneration: strings.Repeat("b", 64)}
	env := func(target rqlite.Target) []string {
		values := make([]string, 0, len(os.Environ())+4)
		for _, value := range os.Environ() {
			if !strings.HasPrefix(value, "GOMIGRATE_") {
				values = append(values, value)
			}
		}
		return append(values, "GOMIGRATE_DRIVER=rqlite", "GOMIGRATE_DSN="+f.endpoint, "GOMIGRATE_RQLITE_DEPLOYMENT_ID="+target.DeploymentID, "GOMIGRATE_RQLITE_RESTORE_GENERATION="+target.RestoreGeneration)
	}
	command := func(ctx context.Context, target rqlite.Target, args ...string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, binary, append([]string{"--dir", dir, "--output", "json", "--rqlite-marked-ownership"}, args...)...)
		cmd.Env, cmd.Dir = env(target), dir
		cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
		cmd.WaitDelay = time.Second
		return cmd
	}
	run := func(target rqlite.Target, args ...string) rqliteCLIEnvelope {
		t.Helper()
		ctx, cancel := context.WithTimeout(f.ctx, 10*time.Second)
		defer cancel()
		cmd := command(ctx, target, args...)
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		if err := cmd.Start(); err != nil {
			t.Fatal("start actual CLI executable failed")
		}
		t.Logf("owned CLI pid=%d started=%s termination=Wait; timeout sends interrupt then forces only this process after one second", cmd.Process.Pid, time.Now().UTC().Format(time.RFC3339Nano))
		err := cmd.Wait()
		var result rqliteCLIEnvelope
		if stdout.Len() > 128<<10 || json.Unmarshal(stdout.Bytes(), &result) != nil || (err == nil) != result.OK {
			t.Fatal("actual CLI returned invalid JSON/exit contract")
		}
		return result
	}
	success := func(target rqlite.Target, args ...string) rqliteCLIEnvelope {
		t.Helper()
		result := run(target, args...)
		if !result.OK || result.Error != nil {
			t.Fatal("actual CLI command failed")
		}
		return result
	}
	connect := func(target rqlite.Target, flags ...string) (*mcp.ClientSession, func()) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), time.Minute)
		t.Cleanup(cancel)
		cmd := command(ctx, target, append([]string{"mcp"}, flags...)...)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		session, err := mcp.NewClient(&mcp.Implementation{Name: "rqlite-native-operator"}, nil).Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
		if err != nil {
			t.Fatal("connect actual CLI MCP stdio subprocess failed")
		}
		t.Logf("owned MCP pid=%d started=%s termination=close stdin then Wait; bounded context interrupts then forces only owned process if necessary", cmd.Process.Pid, time.Now().UTC().Format(time.RFC3339Nano))
		var once sync.Once
		close := func() {
			once.Do(func() {
				if err := session.Close(); err != nil {
					t.Error("close owned MCP process failed")
				}
				if cmd.ProcessState == nil || !cmd.ProcessState.Exited() || cmd.ProcessState.ExitCode() != 0 {
					t.Error("owned MCP process did not exit successfully")
				}
			})
		}
		t.Cleanup(close)
		return session, close
	}
	plan := func(target rqlite.Target, direction string) (string, string) {
		t.Helper()
		result := success(target, direction, "--dry-run")
		var data struct {
			PlanID        string `json:"plan_id"`
			OwnershipMode string `json:"ownership_mode"`
			Target        struct {
				Generation string `json:"restore_generation"`
			} `json:"target"`
			Migrations []struct {
				Statements []string `json:"statements"`
			} `json:"migrations"`
		}
		if json.Unmarshal(result.Data, &data) != nil || len(data.PlanID) != 64 || data.OwnershipMode != "marked" || data.Target.Generation != target.RestoreGeneration || len(data.Migrations) != 1 || len(data.Migrations[0].Statements) != 1 {
			t.Fatal("actual CLI plan omitted reviewed SQL/marked target identity")
		}
		return data.PlanID, data.Migrations[0].Statements[0]
	}
	empty := f.snapshot()
	success(g0, "rqlite-target", "enroll")
	success(g0, "bootstrap")
	client, err := rqlite.NewClient(f.endpoint, f.http)
	if err != nil {
		t.Fatal(err)
	}
	b0, err := client.InspectBinding(f.ctx, g0)
	if err != nil {
		t.Fatal(err)
	}
	owned, controlSchema := b0, f.controlSchema("gomigrate_target", "gomigrate_events")
	ownedSchema, rowInserted := controlSchema, false
	verifyOwned := func() bool {
		if !f.owns(client, owned, ownedSchema) {
			return false
		}
		return !rowInserted || f.ownsRow(name, token)
	}
	t.Cleanup(func() {
		if !verifyOwned() {
			t.Error("retained CLI node: schema/binding/row ownership not verified")
			return
		}
		f.load(empty)
		f.assertEmpty()
	})
	oldID, _ := plan(g0, "up")
	args := func(id string) map[string]any { return map[string]any{"confirm": true, "plan_id": id} }
	preview, closePreview := connect(g0)
	denied, failed := rqliteMCPCall(t, preview, "apply", args(oldID))
	if !failed || denied.Error == nil || denied.Error.Code != "operator_approval_required" {
		t.Fatal("MCP must refuse caller self-approval")
	}
	closePreview()
	stale, closeStale := connect(g0, "--approve-apply", oldID)
	backup0 := f.snapshot()
	bpre, err := client.Rebind(f.ctx, b0, gpre)
	if err != nil {
		t.Fatal(err)
	}
	owned = bpre
	if !verifyOwned() {
		t.Fatal("pre-restore ownership verification failed")
	}
	f.load(backup0)
	owned = b0
	if !verifyOwned() {
		t.Fatal("same-endpoint restore did not reinstate G0")
	}
	b1, err := client.Rebind(f.ctx, b0, g1)
	if err != nil {
		t.Fatal(err)
	}
	owned = b1
	staleResult, failed := rqliteMCPCall(t, stale, "apply", args(oldID))
	if !failed || staleResult.Error == nil || staleResult.Error.Code != "plan_changed" || !slices.Contains(staleResult.Error.Codes, "approval_target_unavailable") {
		t.Fatalf("expected stale grant and target mismatch after rotation, got %+v", staleResult.Error)
	}
	closeStale()
	oldCLI := run(g1, "up", "--expect-plan", oldID)
	if oldCLI.Error == nil || oldCLI.Error.Code != "plan_changed" {
		t.Fatal("fresh CLI must refuse old approved plan ID")
	}
	if !verifyOwned() || len(f.sql(true, "SELECT seq FROM main.gomigrate_events")[0].Values) != 0 {
		t.Fatal("stale CLI/MCP approval changed schema or journal")
	}
	freshID, createSQL := plan(g1, "up")
	if freshID == oldID {
		t.Fatal("restored G1 approval must differ from G0")
	}
	approved, closeApproved := connect(g1, "--approve-apply", freshID)
	applied, failed := rqliteMCPCall(t, approved, "apply", args(freshID))
	if failed || !applied.OK {
		t.Fatal("externally granted fresh G1 MCP apply failed")
	}
	again, failed := rqliteMCPCall(t, approved, "apply", args(freshID))
	if !failed || again.Error == nil || again.Error.Code != "operator_approval_required" {
		t.Fatal("fresh MCP grant must be one-shot")
	}
	closeApproved()
	ownedSchema = f.createdSchema(controlSchema, name, createSQL)
	f.sql(false, []any{"INSERT INTO main." + name + " (id,owner) VALUES (?,?)", 1, token})
	rowInserted = true
	if !verifyOwned() || len(f.sql(true, "SELECT seq FROM main.gomigrate_events")[0].Values) != 1 {
		t.Fatal("fresh MCP apply lacks independent owned row and single journal event")
	}
	receiptResult := success(g1, "receipt", "--plan-id", freshID)
	var receipt struct {
		Found        bool            `json:"found"`
		Inconclusive bool            `json:"inconclusive"`
		PlanID       string          `json:"plan_id"`
		Receipt      json.RawMessage `json:"receipt"`
	}
	if json.Unmarshal(receiptResult.Data, &receipt) != nil || !receipt.Found || receipt.Inconclusive || receipt.PlanID != freshID || len(receipt.Receipt) == 0 {
		t.Fatal("fresh MCP apply lacks CLI-observed durable receipt")
	}
	downID, _ := plan(g1, "down")
	success(g1, "down", "--expect-plan", downID)
	rowInserted = false
	ownedSchema = controlSchema
	if !verifyOwned() || len(f.sql(true, "SELECT seq FROM main.gomigrate_events")[0].Values) != 2 {
		t.Fatal("approved CLI rollback failed to preserve control ownership and remove application table")
	}
	t.Log("actual binary CLI and MCP stdio rejected self/stale approval after same-endpoint restore; fresh one-shot grant, independent row, receipt and approved CLI rollback verified")
}
