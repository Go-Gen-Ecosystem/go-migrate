// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	goch "github.com/ClickHouse/clickhouse-go/v2"
	migrate "github.com/go-gen-ecosystem/go-migrate"
	native "github.com/go-gen-ecosystem/go-migrate/clickhouse"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type nativeCHFixture struct {
	nodes                   [2]*sql.DB
	addresses               [2]string
	cluster, user, password string
}

func nativeCHToken(t *testing.T) string {
	t.Helper()
	var token [16]byte
	if _, err := rand.Read(token[:]); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(token[:])
}

func nativeCHLoopback(address string) bool {
	host, port, err := net.SplitHostPort(address)
	ip := net.ParseIP(host)
	return err == nil && port != "" && ip != nil && ip.IsLoopback()
}

func nativeCHClient(t *testing.T, f nativeCHFixture, database string, node int) *sql.DB {
	t.Helper()
	db := goch.OpenDB(&goch.Options{Protocol: goch.Native, Addr: []string{f.addresses[node]}, Auth: goch.Auth{Database: database, Username: f.user, Password: f.password}, DialTimeout: 5 * time.Second,
		DialContext: func(ctx context.Context, address string) (net.Conn, error) {
			if !nativeCHLoopback(address) {
				return nil, errors.New("fixture refuses non-loopback destination")
			}
			return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "tcp", address)
		},
	})
	db.SetMaxOpenConns(2)
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error("close owned ClickHouse CLI client failed")
		}
	})
	return db
}

func nativeCHClients(t *testing.T) nativeCHFixture {
	t.Helper()
	f := nativeCHFixture{addresses: [2]string{os.Getenv("GOMIGRATE_TEST_CLICKHOUSE_NATIVE1"), os.Getenv("GOMIGRATE_TEST_CLICKHOUSE_NATIVE2")}, cluster: os.Getenv("GOMIGRATE_TEST_CLICKHOUSE_CLUSTER"), user: os.Getenv("GOMIGRATE_TEST_CLICKHOUSE_USER"), password: os.Getenv("GOMIGRATE_TEST_CLICKHOUSE_PASSWORD")}
	if f.addresses[0] == "" && f.addresses[1] == "" {
		t.Skip("owned local ClickHouse fixture not configured")
	}
	if os.Getenv("GOMIGRATE_TEST_CLICKHOUSE_DISPOSABLE") != "1" {
		t.Fatal("explicit disposable ClickHouse fixture opt-in required")
	}
	if f.cluster == "" {
		f.cluster = "gomigrate_fixture"
	}
	if f.user == "" {
		f.user = "default"
	}
	if !regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`).MatchString(f.cluster) {
		t.Fatal("invalid fixture cluster")
	}
	var identities [2]string
	for i, address := range f.addresses {
		if !nativeCHLoopback(address) {
			t.Fatal("fixture requires explicit loopback endpoints")
		}
		f.nodes[i] = nativeCHClient(t, f, "default", i)
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		err := f.nodes[i].QueryRowContext(ctx, "SELECT toString(serverUUID())").Scan(&identities[i])
		cancel()
		if err != nil {
			t.Fatal("read local ClickHouse fixture identity failed")
		}
	}
	if identities[0] == identities[1] || f.addresses[0] == f.addresses[1] {
		t.Fatal("two distinct physical fixture nodes required")
	}
	return f
}

func nativeCHDatabase(t *testing.T, f nativeCHFixture) (string, map[string]string) {
	t.Helper()
	name := "gomigrate_cli_ch_" + nativeCHToken(t)
	created := [2]bool{}
	t.Logf("owned database=%s; owner=%s; termination=test cleanup; resource=both physical nodes and canonical Keeper path /gomigrate/%s/%s/history", name, t.Name(), f.cluster, name)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		for i, db := range f.nodes {
			if !created[i] {
				continue
			}
			t.Logf("dropping exclusively owned ClickHouse CLI database=%s node=%d", name, i+1)
			if _, err := db.ExecContext(ctx, "DROP DATABASE `"+name+"` SYNC"); err != nil {
				t.Errorf("owned ClickHouse CLI database cleanup failed node=%d", i+1)
				continue
			}
			var count uint64
			if err := db.QueryRowContext(ctx, "SELECT count() FROM system.databases WHERE name = ?", name).Scan(&count); err != nil || count != 0 {
				t.Errorf("owned ClickHouse CLI database cleanup unconfirmed node=%d", i+1)
			}
		}
	})
	for i, db := range f.nodes {
		var count uint64
		if err := db.QueryRowContext(t.Context(), "SELECT count() FROM system.databases WHERE name = ?", name).Scan(&count); err != nil || count != 0 {
			t.Fatal("cannot establish new fixture database ownership")
		}
		if _, err := db.ExecContext(t.Context(), "CREATE DATABASE `"+name+"` ENGINE = Atomic"); err != nil {
			t.Fatal("create owned fixture database failed")
		}
		created[i] = true
	}
	u := url.URL{Scheme: "clickhouse", Host: f.addresses[0], Path: "/" + name, User: url.UserPassword(f.user, f.password)}
	return name, map[string]string{"GOMIGRATE_DRIVER": "clickhouse", "GOMIGRATE_DSN": u.String(), "GOMIGRATE_CLICKHOUSE_CLUSTER": f.cluster}
}

func nativeCHFiles(t *testing.T, cluster, table string) {
	t.Helper()
	if err := os.MkdirAll("migrations", 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, "migrations/001_table.up.sql", fmt.Sprintf("CREATE TABLE `%s` ON CLUSTER `%s` (id UInt64) ENGINE = MergeTree ORDER BY id", table, cluster))
	write(t, "migrations/001_table.down.sql", fmt.Sprintf("DROP TABLE `%s` ON CLUSTER `%s`", table, cluster))
}

func nativeCHRun(t *testing.T, env map[string]string, args ...string) (testEnvelope, int, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	var out, stderr bytes.Buffer
	flags := []string{"-o", "json", "--cluster", env["GOMIGRATE_CLICKHOUSE_CLUSTER"], "--dsn", env["GOMIGRATE_DSN"], "--dir", "migrations"}
	code := Run(ctx, "native-fixture", slices.Concat(flags, args), &out, &stderr, envFunc(env))
	return decode(t, out.String()), code, out.String() + stderr.String()
}

func nativeCHSuccess(t *testing.T, env map[string]string, args ...string) testEnvelope {
	t.Helper()
	e, code, output := nativeCHRun(t, env, args...)
	if code != ExitOK || !e.OK {
		t.Fatalf("native ClickHouse CLI %s failed: exit=%d output=%s", args[0], code, output)
	}
	return e
}

func nativeCHPlan(t *testing.T, f nativeCHFixture, database string, direction migrate.Direction) native.Plan {
	t.Helper()
	runner, err := native.NewRunner(nativeCHClient(t, f, database, 0), database, f.cluster, "/gomigrate/"+f.cluster+"/"+database+"/history", os.DirFS("migrations"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	plan, err := runner.Plan(ctx, direction)
	if err != nil {
		t.Fatal(err)
	}
	return plan
}

func nativeCHCheckPlan(t *testing.T, e testEnvelope, want native.Plan) string {
	t.Helper()
	var data struct {
		PlanID     string `json:"plan_id"`
		Migrations []struct {
			Statements []string `json:"statements"`
		} `json:"migrations"`
	}
	if err := json.Unmarshal(e.Data, &data); err != nil || data.PlanID != want.ID || len(data.Migrations) != 1 || len(data.Migrations[0].Statements) != 1 || data.Migrations[0].Statements[0] != want.SQL {
		t.Fatalf("native preview lost exact public approved SQL/identity: %s", e.Data)
	}
	return data.PlanID
}

func nativeCHTable(t *testing.T, f nativeCHFixture, database, table string, want uint64) {
	t.Helper()
	for i, db := range f.nodes {
		var count uint64
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		err := db.QueryRowContext(ctx, "SELECT count() FROM system.tables WHERE database = ? AND name = ?", database, table).Scan(&count)
		cancel()
		if err != nil || count != want {
			t.Fatalf("native CLI application state differs node=%d want=%d", i+1, want)
		}
	}
}

func nativeCHQueueCount(t *testing.T, f nativeCHFixture, table string, want uint64) {
	t.Helper()
	var count uint64
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := f.nodes[0].QueryRowContext(ctx, "SELECT uniqExact(entry) FROM system.distributed_ddl_queue WHERE cluster = ? AND query LIKE ?", f.cluster, "%"+table+"%").Scan(&count); err != nil || count != want {
		t.Fatalf("native CLI dispatched unexpected task count=%d want=%d", count, want)
	}
}

func nativeCHCall(t *testing.T, cs *mcp.ClientSession, tool string, args map[string]any) (testEnvelope, bool, *mcp.CallToolResult) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	result, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(result.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	return decode(t, string(raw)), result.IsError, result
}

func nativeCHApprovalError(t *testing.T, cs *mcp.ClientSession, tool string, args map[string]any, want string) {
	t.Helper()
	e, failed, _ := nativeCHCall(t, cs, tool, args)
	if !failed || e.Error == nil || e.Error.Code != want {
		t.Fatalf("native %s approval error=%+v want=%s", tool, e.Error, want)
	}
}

func nativeCHPreview(t *testing.T, cs *mcp.ClientSession, tool string, args map[string]any, want native.Plan) string {
	t.Helper()
	e, failed, result := nativeCHCall(t, cs, tool, args)
	if tool == "plan" {
		if failed || !e.OK {
			t.Fatalf("native MCP plan failed: %+v", e.Error)
		}
	} else if !failed || e.Error == nil || e.Error.Code != "confirmation_required" {
		t.Fatal("native MCP execution omitted unconfirmed preview")
	}
	id := nativeCHCheckPlan(t, e, want)
	texts := 0
	for _, content := range result.Content {
		if text, ok := content.(*mcp.TextContent); ok {
			texts++
			nativeCHCheckPlan(t, decode(t, text.Text), want)
		}
	}
	if texts == 0 {
		t.Fatal("native MCP omitted serialized SQL preview")
	}
	return id
}

func nativeCHNoOperatorTools(t *testing.T, cs *mcp.ClientSession) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	list, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range list.Tools {
		name := strings.ToLower(tool.Name)
		if strings.Contains(name, "bootstrap") || strings.Contains(name, "initializ") || strings.Contains(name, "resume") || strings.Contains(name, "inspect_claim") || strings.Contains(name, "inspect-claim") {
			t.Fatalf("MCP exposed operator-only tool %s", tool.Name)
		}
	}
}

func TestClickHouseNativeMCPRejectsSelfApprovalBeforeOpeningTarget(t *testing.T) {
	env := map[string]string{"GOMIGRATE_DRIVER": "clickhouse", "GOMIGRATE_DSN": "clickhouse://fixture-user:fixture-secret@127.0.0.1:bad-port/private-db", "GOMIGRATE_CLICKHOUSE_CLUSTER": "gomigrate_fixture", "GOMIGRATE_DIR": "absent-fixture-source"}
	cs := connectMCP(t, mcpGlobals(env))
	nativeCHNoOperatorTools(t, cs)
	id := strings.Repeat("a", 64)
	for _, tool := range []string{"apply", "rollback"} {
		e, failed, result := nativeCHCall(t, cs, tool, approvalArgs(id))
		if !failed || e.Error == nil || e.Error.Code != "operator_approval_required" {
			t.Fatalf("self approval reached invalid target: %+v", e.Error)
		}
		raw, err := json.Marshal(result)
		if err != nil {
			t.Fatal(err)
		}
		for _, secret := range []string{"fixture-user", "fixture-secret", "private-db", "bad-port", "absent-fixture-source"} {
			if strings.Contains(string(raw), secret) {
				t.Fatal("self approval rejection leaked target/source details")
			}
		}
	}
}

func TestClickHouseNativeCLIWorkflow(t *testing.T) {
	f := nativeCHClients(t)
	t.Chdir(t.TempDir())
	table := "cli_" + nativeCHToken(t)
	nativeCHFiles(t, f.cluster, table)
	database, env := nativeCHDatabase(t, f)
	if e, code, _ := nativeCHRun(t, env, "up", "--dry-run"); code != ExitError || e.Error == nil || e.Error.Code != "approval_target_unavailable" {
		t.Fatalf("uninitialized native preview=%d %+v", code, e.Error)
	}
	nativeCHTable(t, f, database, "gomigrate_history", 0)
	missingSource := "absent_operator_source_" + nativeCHToken(t)
	if _, err := os.Stat(missingSource); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("cannot prove operator-only migration directory is absent")
	}
	nativeCHSuccess(t, env, "--dir", missingSource, "bootstrap")
	want := nativeCHPlan(t, f, database, migrate.Up)
	id := nativeCHCheckPlan(t, nativeCHSuccess(t, env, "up", "--dry-run"), want)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	var sqlOut, sqlErr bytes.Buffer
	code := Run(ctx, "native-fixture", []string{"--cluster", f.cluster, "--dsn", env["GOMIGRATE_DSN"], "--dir", "migrations", "up", "--sql"}, &sqlOut, &sqlErr, envFunc(env))
	cancel()
	if code != ExitOK || !strings.Contains(sqlOut.String(), want.SQL) {
		t.Fatal("--sql did not render exact approved native SQL")
	}
	nativeCHTable(t, f, database, table, 0)
	nativeCHQueueCount(t, f, table, 0)
	if e, code, _ := nativeCHRun(t, env, "up"); code != ExitError || e.Error == nil {
		t.Fatal("native CLI accepted missing approval")
	}
	nativeCHSuccess(t, env, "up", "--expect-plan", id)
	nativeCHTable(t, f, database, table, 1)
	nativeCHQueueCount(t, f, table, 1)
	beforeReadback := nativeCHPlan(t, f, database, migrate.Down)
	statusEnvelope := nativeCHSuccess(t, env, "status")
	var status struct {
		Current string `json:"current"`
		Dirty   bool   `json:"dirty"`
	}
	if err := json.Unmarshal(statusEnvelope.Data, &status); err != nil || status.Current != want.Version || status.Dirty {
		t.Fatal("native CLI status did not read back the applied clean version")
	}
	nativeCHSuccess(t, env, "validate")
	nativeCHSuccess(t, env, "--dir", missingSource, "inspect-claim")
	nativeCHSuccess(t, env, "--dir", missingSource, "resume")
	if after := nativeCHPlan(t, f, database, migrate.Down); after.ID != beforeReadback.ID {
		t.Fatal("clean operator readback/resume changed native history")
	}
	if e, code, _ := nativeCHRun(t, env, "up", "--expect-plan", id); code != ExitError || e.Error == nil || e.Error.Code != "plan_changed" {
		t.Fatal("native CLI accepted stale apply approval")
	}
	down := nativeCHPlan(t, f, database, migrate.Down)
	nativeCHCheckPlan(t, nativeCHSuccess(t, env, "down", "--dry-run"), down)
	nativeCHSuccess(t, env, "down", "--expect-plan", down.ID)
	nativeCHTable(t, f, database, table, 0)
	nativeCHQueueCount(t, f, table, 2)
	// Reuse only this owned database to establish actual mixed DDL evidence.
	if _, err := f.nodes[1].ExecContext(t.Context(), fmt.Sprintf("CREATE TABLE `%s`.`%s` (id String) ENGINE = MergeTree ORDER BY id", database, table)); err != nil {
		t.Fatal("seed owned node2 conflict for CLI dirty recovery failed")
	}
	partial := nativeCHPlan(t, f, database, migrate.Up)
	failed, code, _ := nativeCHRun(t, env, "up", "--expect-plan", partial.ID)
	if code != ExitError || failed.OK || failed.Error == nil || failed.Error.Code != "dirty" {
		t.Fatalf("partial native CLI execution lost primary dirty outcome: %+v", failed.Error)
	}
	var failureData map[string]json.RawMessage
	if len(failed.Data) != 0 && !bytes.Equal(failed.Data, []byte("null")) {
		if err := json.Unmarshal(failed.Data, &failureData); err != nil {
			t.Fatal(err)
		}
	}
	if _, exists := failureData["applied"]; exists {
		t.Fatal("partial native CLI execution advertised an applied list")
	}
	validation, code, _ := nativeCHRun(t, env, "validate")
	if code != ExitError || validation.Error == nil || validation.Error.Code != "dirty" ||
		!strings.Contains(validation.Error.Message, "outstanding up") || strings.Contains(validation.Error.Message, "--clear-failed") {
		t.Fatalf("validation did not identify the original ClickHouse claim: %+v", validation.Error)
	}
	inspection := nativeCHSuccess(t, env, "--dir", missingSource, "inspect-claim")
	var state struct {
		Dirty bool                `json:"dirty"`
		Claim *native.ClaimStatus `json:"claim"`
	}
	if err := json.Unmarshal(inspection.Data, &state); err != nil || !state.Dirty || state.Claim == nil || state.Claim.Token == "" || state.Claim.Version != partial.Version || state.Claim.DDL.State != native.Failed {
		t.Fatal("source-free CLI inspection did not expose the actual failed durable claim")
	}
	successes, failures := 0, 0
	for _, host := range state.Claim.DDL.Hosts {
		if host.ExceptionCode == nil {
			continue
		}
		if *host.ExceptionCode == 0 {
			successes++
		} else {
			failures++
		}
	}
	if successes != 1 || failures != 1 {
		t.Fatal("CLI claim evidence did not identify one successful and one failed target")
	}
	if e, code, _ := nativeCHRun(t, env, "--dir", missingSource, "resume"); code != ExitError || e.Error == nil || e.Error.Code != "dirty" {
		t.Fatal("source-free CLI resume certified mixed target evidence")
	}
	afterInspection := nativeCHSuccess(t, env, "--dir", missingSource, "inspect-claim")
	var afterState struct {
		Claim *native.ClaimStatus `json:"claim"`
	}
	if err := json.Unmarshal(afterInspection.Data, &afterState); err != nil || afterState.Claim == nil || afterState.Claim.Token != state.Claim.Token || afterState.Claim.DDL.Entry != state.Claim.DDL.Entry {
		t.Fatal("failed CLI resume changed the exact durable claim identity")
	}
	for i, db := range f.nodes {
		var kind string
		if err := db.QueryRowContext(t.Context(), "SELECT type FROM system.columns WHERE database = ? AND table = ? AND name = 'id'", database, table).Scan(&kind); err != nil || kind != []string{"UInt64", "String"}[i] {
			t.Fatal("CLI dirty recovery changed asymmetric application state")
		}
	}
	nativeCHQueueCount(t, f, table, 3)
}

func TestClickHouseNativeMCPOperatorWorkflow(t *testing.T) {
	f := nativeCHClients(t)
	t.Chdir(t.TempDir())
	table := "mcp_" + nativeCHToken(t)
	nativeCHFiles(t, f.cluster, table)
	a, envA := nativeCHDatabase(t, f)
	b, envB := nativeCHDatabase(t, f)
	nativeCHSuccess(t, envA, "bootstrap")
	nativeCHSuccess(t, envB, "bootstrap")
	ga, gb := mcpGlobals(envA), mcpGlobals(envB)
	preview := connectMCP(t, ga)
	nativeCHNoOperatorTools(t, preview)
	want := nativeCHPlan(t, f, a, migrate.Up)
	id := nativeCHPreview(t, preview, "plan", nil, want)
	nativeCHPreview(t, preview, "apply", nil, want)
	nativeCHApprovalError(t, preview, "apply", approvalArgs(id), "operator_approval_required")
	nativeCHApprovalError(t, connectMCP(t, ga, newMCPGrant("rollback", id, false)), "apply", approvalArgs(id), "operator_approval_required")
	nativeCHApprovalError(t, connectMCP(t, ga, newMCPGrant("apply", id, false)), "apply", approvalArgs(strings.Repeat("b", 64)), "operator_approval_required")
	nativeCHTable(t, f, a, table, 0)
	nativeCHQueueCount(t, f, table, 0)
	cross := connectMCP(t, gb, newMCPGrant("apply", id, false))
	nativeCHApprovalError(t, cross, "apply", approvalArgs(id), "plan_changed")
	nativeCHApprovalError(t, cross, "apply", approvalArgs(id), "operator_approval_required")
	nativeCHTable(t, f, b, table, 0)
	approved := connectMCP(t, ga, newMCPGrant("apply", id, false))
	nativeCHPreview(t, approved, "apply", nil, want)
	if e, failed, _ := nativeCHCall(t, approved, "apply", approvalArgs(id)); failed || !e.OK {
		t.Fatalf("operator native apply failed: %+v", e.Error)
	}
	nativeCHApprovalError(t, approved, "apply", approvalArgs(id), "operator_approval_required")
	nativeCHApprovalError(t, connectMCP(t, ga, newMCPGrant("apply", id, false)), "apply", approvalArgs(id), "plan_changed")
	nativeCHTable(t, f, a, table, 1)
	nativeCHQueueCount(t, f, table, 1)
	for _, tool := range []string{"status", "validate"} {
		if e, failed, _ := nativeCHCall(t, preview, tool, nil); failed || !e.OK {
			t.Fatalf("native MCP readback %s failed: %+v", tool, e.Error)
		}
	}
	bUp := nativeCHPlan(t, f, b, migrate.Up)
	nativeCHSuccess(t, envB, "up", "--expect-plan", bUp.ID)
	nativeCHTable(t, f, b, table, 1)
	down := nativeCHPlan(t, f, a, migrate.Down)
	nativeCHPreview(t, preview, "plan", map[string]any{"direction": "down", "steps": 1}, down)
	nativeCHPreview(t, preview, "rollback", map[string]any{"steps": 1}, down)
	nativeCHApprovalError(t, preview, "rollback", approvalArgs(down.ID), "operator_approval_required")
	nativeCHApprovalError(t, connectMCP(t, gb, newMCPGrant("rollback", down.ID, false)), "rollback", approvalArgs(down.ID), "plan_changed")
	nativeCHTable(t, f, b, table, 1)
	nativeCHTable(t, f, a, table, 1)
	rollback := connectMCP(t, ga, newMCPGrant("rollback", down.ID, false))
	if e, failed, _ := nativeCHCall(t, rollback, "rollback", approvalArgs(down.ID)); failed || !e.OK {
		t.Fatalf("operator native rollback failed: %+v", e.Error)
	}
	nativeCHApprovalError(t, rollback, "rollback", approvalArgs(down.ID), "operator_approval_required")
	nativeCHApprovalError(t, connectMCP(t, ga, newMCPGrant("rollback", down.ID, false)), "rollback", approvalArgs(down.ID), "plan_changed")
	nativeCHTable(t, f, a, table, 0)
	nativeCHTable(t, f, b, table, 1)
	nativeCHQueueCount(t, f, table, 3)
}
