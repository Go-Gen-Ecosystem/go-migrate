// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/testfixture"
	native "github.com/go-gen-ecosystem/go-migrate/yugabytedb"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const ysqlCLITable = "CLIEvents"

type ysqlCLIFixture struct {
	db     *sql.DB
	schema string
	owner  string
	env    map[string]string
}

func ysqlCLIQuote(name string) string { return `"` + strings.ReplaceAll(name, `"`, `""`) + `"` }

func ysqlCLIOpen(t *testing.T) ysqlCLIFixture {
	t.Helper()
	shared := testfixture.YugabyteSchema(t, "GMCLI_", ysqlCLITable)
	f := ysqlCLIFixture{db: shared.DB, schema: shared.Schema, owner: shared.Owner}
	u, err := url.Parse(os.Getenv("GOMIGRATE_TEST_YUGABYTE_DSN"))
	if err != nil || u.Host == "" || u.Opaque != "" || u.Fragment != "" {
		t.Fatal("CLI fixture requires the verified YugabyteDB URL form")
	}
	u.Scheme = "yugabytedb"
	query := u.Query()
	query.Set("gomigrate_schema", f.schema)
	u.RawQuery = query.Encode()
	f.env = map[string]string{"GOMIGRATE_DRIVER": "yugabytedb", "GOMIGRATE_DSN": u.String(), "GOMIGRATE_DIR": "migrations"}
	return f
}
func ysqlCLIFiles(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	t.Logf("owner=%s temporary source directory=%s; termination=testing cleanup", t.Name(), dir)
	t.Chdir(dir)
	if err := os.Mkdir("migrations", 0o700); err != nil {
		t.Fatal("create private native source directory")
	}
	write(t, "migrations/1_events.up.sql", `CREATE TABLE "CLIEvents" (id INTEGER PRIMARY KEY, "Title" TEXT, active BOOLEAN)`)
	write(t, "migrations/1_events.down.sql", `DROP TABLE "CLIEvents"`)
}

func ysqlCLIRun(t *testing.T, env map[string]string, args ...string) (testEnvelope, int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	var stdout, stderr bytes.Buffer
	code := Run(ctx, "native-fixture", slices.Concat([]string{"-o", "json", "--dir", "migrations"}, args), &stdout, &stderr, envFunc(env))
	dsn := env["GOMIGRATE_DSN"]
	if dsn != "" && (strings.Contains(stdout.String(), dsn) || strings.Contains(stderr.String(), dsn)) {
		t.Fatal("CLI exposed the raw native connection URI")
	}
	if u, err := url.Parse(dsn); err == nil && u.User != nil {
		if password, ok := u.User.Password(); ok && password != "" && (strings.Contains(stdout.String(), password) || strings.Contains(stderr.String(), password)) {
			t.Fatal("CLI exposed the private fixture authentication secret")
		}
	}
	return decode(t, stdout.String()), code
}

func ysqlCLISuccess(t *testing.T, env map[string]string, args ...string) testEnvelope {
	t.Helper()
	e, code := ysqlCLIRun(t, env, args...)
	if code != ExitOK || !e.OK {
		t.Fatalf("native YugabyteDB CLI failed exit=%d error=%+v", code, e.Error)
	}
	return e
}

func (f ysqlCLIFixture) statement(t *testing.T, dir migrate.Direction) string {
	t.Helper()
	catalog, err := native.ParseCatalog(os.DirFS("migrations"))
	if err != nil {
		t.Fatal(err)
	}
	runner, err := native.NewRunner(f.db, f.schema, catalog)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := runner.Plan(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	return plan.SQL
}

func (f ysqlCLIFixture) plan(t *testing.T, dir migrate.Direction) (string, string) {
	t.Helper()
	command := dir.String()
	statement := f.statement(t, dir)
	return neoCLIPreview(t, ysqlCLISuccess(t, f.env, command, "--dry-run"), statement), statement
}

func (f ysqlCLIFixture) oid(t *testing.T, table string) int64 {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var oid int64
	err := f.db.QueryRowContext(ctx, "SELECT c.oid FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname=$1 AND c.relname=$2", f.schema, table).Scan(&oid)
	if errors.Is(err, sql.ErrNoRows) {
		return 0
	}
	if err != nil {
		t.Fatal("independent CLI physical identity query failed")
	}
	return oid
}

func (f ysqlCLIFixture) journal(t *testing.T) [32]byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var value string
	if err := f.db.QueryRowContext(ctx, "SELECT to_jsonb(c)::text FROM "+ysqlCLIQuote(f.schema)+".gomigrate_control AS c").Scan(&value); err != nil {
		t.Fatal("independent actual CLI journal read failed")
	}
	return sha256.Sum256([]byte(value))
}

func (f ysqlCLIFixture) history(t *testing.T, count int, oid int64) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var raw []byte
	if err := f.db.QueryRowContext(ctx, "SELECT payload FROM "+ysqlCLIQuote(f.schema)+".gomigrate_control").Scan(&raw); err != nil {
		t.Fatal("inspect actual published CLI history")
	}
	var payload struct {
		Applied []struct {
			Version, Table, Checksum, Marker string
			Object                           struct{ OID int64 }
		}
		Pending *json.RawMessage
	}
	if json.Unmarshal(raw, &payload) != nil || len(payload.Applied) != count || payload.Pending != nil {
		t.Fatal("actual published history differs from clean CLI result")
	}
	if count == 1 && (payload.Applied[0].Version != "1" || payload.Applied[0].Table != ysqlCLITable || payload.Applied[0].Object.OID != oid) {
		t.Fatal("CLI history lost version or physical object binding")
	}
	if count == 1 {
		catalog, err := native.ParseCatalog(os.DirFS("migrations"))
		if err != nil || payload.Applied[0].Checksum != catalog.Migrations()[0].Checksum {
			t.Fatal("published history lost the reviewed source checksum")
		}
		var marker string
		if err := f.db.QueryRowContext(ctx, "SELECT conname FROM pg_catalog.pg_constraint WHERE conrelid=$1 AND contype='p'", oid).Scan(&marker); err != nil || marker != payload.Applied[0].Marker || !strings.HasPrefix(marker, "gm_own_") {
			t.Fatal("physical primary key lost the reviewed ownership marker")
		}
	}
}

func ysqlCLIMCPPreview(t *testing.T, cs *mcp.ClientSession, tool string, args map[string]any, id, statement string) {
	t.Helper()
	e, failed, result := nativeCHCall(t, cs, tool, args)
	if tool == "plan" {
		if failed || !e.OK {
			t.Fatal("native YugabyteDB MCP plan failed")
		}
	} else if !failed || e.Error == nil || e.Error.Code != "confirmation_required" {
		t.Fatal("native MCP omitted preconfirmation preview")
	}
	if neoCLIPreview(t, e, statement) != id {
		t.Fatal("CLI and MCP disagree on exact approved SQL")
	}
	texts := 0
	for _, content := range result.Content {
		if text, ok := content.(*mcp.TextContent); ok {
			texts++
			if neoCLIPreview(t, decode(t, text.Text), statement) != id {
				t.Fatal("MCP textual preview lost exact native SQL")
			}
		}
	}
	if texts == 0 {
		t.Fatal("MCP omitted portable textual native SQL")
	}
}

const ysqlCLIProcessSwitch = "GOMIGRATE_TEST_YUGABYTE_OPERATOR"

// The existing generic subprocess entrypoint deliberately supplies an empty
// getenv. This entrypoint uses real process environment so no DSN or credential
// needs to appear in arguments, files, or logs.
func TestYugabyteNativeOperatorProcess(t *testing.T) {
	if os.Getenv(ysqlCLIProcessSwitch) != "1" {
		return
	}
	i := slices.Index(os.Args, "--")
	if i < 0 || i+1 >= len(os.Args) {
		t.Fatal("missing native MCP operator arguments")
	}
	os.Exit(Run(t.Context(), "native-fixture", os.Args[i+1:], os.Stdout, os.Stderr, os.LookupEnv))
}

func ysqlCLIMCPProcess(t *testing.T, env map[string]string, grantFlags ...string) *mcp.ClientSession {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal("locate native MCP operator test executable")
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), time.Minute)
	t.Cleanup(cancel)
	args := slices.Concat([]string{"-test.run=^TestYugabyteNativeOperatorProcess$", "--", "mcp"}, grantFlags)
	cmd := exec.CommandContext(ctx, exe, args...)
	cmd.Env = make([]string, 0, len(os.Environ())+len(env)+1)
	for _, value := range os.Environ() {
		if !strings.HasPrefix(value, "GOMIGRATE_") {
			cmd.Env = append(cmd.Env, value)
		}
	}
	for key, value := range env {
		cmd.Env = append(cmd.Env, key+"="+value)
	}
	cmd.Env = append(cmd.Env, ysqlCLIProcessSwitch+"=1")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "cockroach-native-operator"}, nil).Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
	if err != nil {
		t.Fatal("connect actual native MCP operator subprocess")
	}
	t.Logf("project=go-migrate owner=%s MCP operator pid=%d started=%s; DSN only in environment; termination=close stdin and wait", t.Name(), cmd.Process.Pid, time.Now().UTC().Format(time.RFC3339Nano))
	t.Cleanup(func() {
		if err := cs.Close(); err != nil {
			t.Error("close owned native MCP operator subprocess")
		}
		if cmd.ProcessState == nil || !cmd.ProcessState.Exited() || cmd.ProcessState.ExitCode() != 0 {
			t.Error("native MCP operator subprocess did not exit successfully")
		}
	})
	return cs
}

func TestYugabyteNativeCLIWorkflow(t *testing.T) {
	f := ysqlCLIOpen(t)
	ysqlCLIFiles(t)
	if e, code := ysqlCLIRun(t, f.env, "up", "--dry-run"); code != ExitError || e.Error == nil || e.Error.Code != "yugabytedb_control_state" || f.oid(t, "gomigrate_control") != 0 {
		t.Fatalf("uninitialized CLI plan bootstrapped or failed open: exit=%d error=%+v", code, e.Error)
	}
	missing := filepath.Join("missing-native-source", "no-files")
	ysqlCLISuccess(t, f.env, "--dir", missing, "bootstrap")
	controlID := f.oid(t, "gomigrate_control")
	before := f.journal(t)
	up, sqlUp := f.plan(t, migrate.Up)
	again, _ := f.plan(t, migrate.Up)
	if again != up || f.journal(t) != before || f.oid(t, ysqlCLITable) != 0 {
		t.Fatal("read-only CLI prediction changed real state")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	var output, stderr bytes.Buffer
	code := Run(ctx, "native-fixture", []string{"--dir", "migrations", "up", "--sql"}, &output, &stderr, envFunc(f.env))
	cancel()
	if code != ExitOK || !strings.Contains(output.String(), sqlUp) {
		t.Fatal("CLI --sql lost canonical schema-qualified SQL")
	}
	if e, code := ysqlCLIRun(t, f.env, "up"); code != ExitError || e.Error == nil || f.journal(t) != before {
		t.Fatal("CLI accepted missing approval or changed journal")
	}
	write(t, "migrations/1_events.up.sql", `CREATE TABLE "CLIEvents" (id INTEGER PRIMARY KEY, "Title" BYTEA, active BOOLEAN)`)
	if e, code := ysqlCLIRun(t, f.env, "up", "--expect-plan", up); code != ExitError || e.Error == nil || e.Error.Code != "plan_changed" || f.journal(t) != before || f.oid(t, ysqlCLITable) != 0 {
		t.Fatal("CLI accepted approval after reviewed source changed")
	}
	write(t, "migrations/1_events.up.sql", `CREATE TABLE "CLIEvents" (id INTEGER PRIMARY KEY, "Title" TEXT, active BOOLEAN)`)
	ysqlCLISuccess(t, f.env, "up", "--expect-plan", up)
	firstOID := f.oid(t, ysqlCLITable)
	if firstOID == 0 {
		t.Fatal("CLI CREATE produced no physical object")
	}
	f.history(t, 1, firstOID)
	status := ysqlCLISuccess(t, f.env, "status")
	var state struct {
		Current string
		Dirty   bool
	}
	if json.Unmarshal(status.Data, &state) != nil || state.Current != "1" || state.Dirty {
		t.Fatal("CLI status differs from actual clean history")
	}
	ysqlCLISuccess(t, f.env, "validate")
	clean := ysqlCLISuccess(t, f.env, "--dir", missing, "inspect-claim")
	var inspection struct {
		Dirty bool
		Claim *json.RawMessage
	}
	if json.Unmarshal(clean.Data, &inspection) != nil || inspection.Dirty || inspection.Claim != nil {
		t.Fatal("source-free CLI inspection invented an outstanding claim")
	}
	before = f.journal(t)
	if e, code := ysqlCLIRun(t, f.env, "--dir", missing, "resume", "--token", strings.Repeat("e", 32)); code != ExitError || e.Error == nil || e.Error.Code != "plan_changed" || f.journal(t) != before {
		t.Fatal("stale operator token changed clean state")
	}
	down, _ := f.plan(t, migrate.Down)
	ysqlCLISuccess(t, f.env, "down", "--expect-plan", down)
	if f.oid(t, ysqlCLITable) != 0 || f.oid(t, "gomigrate_control") != controlID {
		t.Fatal("CLI DROP missed application or replaced journal")
	}
	f.history(t, 0, 0)
	fresh, _ := f.plan(t, migrate.Up)
	if fresh == up {
		t.Fatal("CLI approvals suffered an Up/Down ABA")
	}
	before = f.journal(t)
	if e, code := ysqlCLIRun(t, f.env, "up", "--expect-plan", up); code != ExitError || e.Error == nil || e.Error.Code != "plan_changed" || f.journal(t) != before {
		t.Fatal("CLI accepted pre-ABA approval")
	}
	// Explicit driver with the PostgreSQL URL alias is also a native route.
	alias := make(map[string]string, len(f.env))
	for key, value := range f.env {
		alias[key] = value
	}
	alias["GOMIGRATE_DSN"] = strings.Replace(f.env["GOMIGRATE_DSN"], "yugabytedb://", "postgresql://", 1)
	ysqlCLISuccess(t, alias, "up", "--expect-plan", fresh)
	secondOID := f.oid(t, ysqlCLITable)
	if secondOID == 0 || secondOID == firstOID {
		t.Fatal("fresh CLI execution did not publish a distinct physical incarnation")
	}
	f.history(t, 1, secondOID)
	// Validation is a read-only physical drift check, not just a checksum read.
	ctx, cancel = context.WithTimeout(t.Context(), 15*time.Second)
	_, err := f.db.ExecContext(ctx, "ALTER TABLE "+ysqlCLIQuote(f.schema)+`."CLIEvents" ADD COLUMN fixture_note TEXT`)
	cancel()
	if err != nil {
		t.Fatal("alter only owned CLI table for validation drift proof")
	}
	before = f.journal(t)
	if e, code := ysqlCLIRun(t, f.env, "validate"); code != ExitError || e.Error == nil || f.journal(t) != before || f.oid(t, ysqlCLITable) != secondOID {
		t.Fatal("native validation ignored definition drift or changed journal")
	}
}

func TestYugabyteNativeMCPOperatorRoundTrip(t *testing.T) {
	a := ysqlCLIOpen(t)
	b := ysqlCLIOpen(t)
	ysqlCLIFiles(t)
	for _, f := range []ysqlCLIFixture{a, b} {
		ysqlCLISuccess(t, f.env, "--dir", "missing-source", "bootstrap")
	}
	ga, gb := mcpGlobals(a.env), mcpGlobals(b.env)
	preview := connectMCP(t, ga)
	neoCLINoOperatorTools(t, preview)
	up, sqlUp := a.plan(t, migrate.Up)
	ysqlCLIMCPPreview(t, preview, "plan", nil, up, sqlUp)
	ysqlCLIMCPPreview(t, preview, "apply", nil, up, sqlUp)
	beforeA, beforeB := a.journal(t), b.journal(t)
	nativeCHApprovalError(t, preview, "apply", approvalArgs(up), "operator_approval_required")
	self := approvalArgs(up)
	self["approve_apply"] = up
	if e, failed, _ := nativeCHCall(t, preview, "apply", self); !failed || e.OK {
		t.Fatal("MCP client granted itself native execution")
	}
	nativeCHApprovalError(t, connectMCP(t, ga, newMCPGrant("rollback", up, false)), "apply", approvalArgs(up), "operator_approval_required")
	nativeCHApprovalError(t, connectMCP(t, ga, newMCPGrant("apply", up, false)), "apply", approvalArgs(strings.Repeat("b", 64)), "operator_approval_required")
	cross := connectMCP(t, gb, newMCPGrant("apply", up, false))
	nativeCHApprovalError(t, cross, "apply", approvalArgs(up), "plan_changed")
	nativeCHApprovalError(t, cross, "apply", approvalArgs(up), "operator_approval_required")
	if a.journal(t) != beforeA || b.journal(t) != beforeB || a.oid(t, ysqlCLITable) != 0 || b.oid(t, ysqlCLITable) != 0 {
		t.Fatal("unapproved or cross-target MCP mutated actual state")
	}
	operator := ysqlCLIMCPProcess(t, a.env, "--approve-apply", up)
	ysqlCLIMCPPreview(t, operator, "apply", nil, up, sqlUp)
	if e, failed, _ := nativeCHCall(t, operator, "apply", approvalArgs(up)); failed || !e.OK {
		t.Fatal("actual operator startup grant could not apply native migration")
	}
	nativeCHApprovalError(t, operator, "apply", approvalArgs(up), "operator_approval_required")
	nativeCHApprovalError(t, connectMCP(t, ga, newMCPGrant("apply", up, false)), "apply", approvalArgs(up), "plan_changed")
	appOID := a.oid(t, ysqlCLITable)
	a.history(t, 1, appOID)
	for _, tool := range []string{"status", "validate"} {
		if e, failed, _ := nativeCHCall(t, preview, tool, nil); failed || !e.OK {
			t.Fatal("native MCP readback failed")
		}
	}
	bUp, _ := b.plan(t, migrate.Up)
	ysqlCLISuccess(t, b.env, "up", "--expect-plan", bUp)
	bOID := b.oid(t, ysqlCLITable)
	b.history(t, 1, bOID)
	beforeB = b.journal(t)
	down, sqlDown := a.plan(t, migrate.Down)
	ysqlCLIMCPPreview(t, preview, "plan", map[string]any{"direction": "down", "steps": 1}, down, sqlDown)
	ysqlCLIMCPPreview(t, preview, "rollback", map[string]any{"steps": 1}, down, sqlDown)
	nativeCHApprovalError(t, preview, "rollback", approvalArgs(down), "operator_approval_required")
	nativeCHApprovalError(t, connectMCP(t, gb, newMCPGrant("rollback", down, false)), "rollback", approvalArgs(down), "plan_changed")
	if b.journal(t) != beforeB || b.oid(t, ysqlCLITable) != bOID {
		t.Fatal("cross-target rollback modified matching destination history")
	}
	rollback := ysqlCLIMCPProcess(t, a.env, "--approve-rollback", down)
	if e, failed, _ := nativeCHCall(t, rollback, "rollback", approvalArgs(down)); failed || !e.OK {
		t.Fatal("independently approved operator rollback failed")
	}
	nativeCHApprovalError(t, rollback, "rollback", approvalArgs(down), "operator_approval_required")
	nativeCHApprovalError(t, connectMCP(t, ga, newMCPGrant("rollback", down, false)), "rollback", approvalArgs(down), "plan_changed")
	if a.oid(t, ysqlCLITable) != 0 || b.oid(t, ysqlCLITable) != bOID || b.journal(t) != beforeB {
		t.Fatal("operator roundtrip altered the wrong physical destination")
	}
	a.history(t, 0, 0)
}

// This real pgx connector loses only the acknowledgement of the exact reviewed
// application DDL. The persisted claim is then recovered through the public CLI.
type ysqlCLIReplyFault struct {
	driver.Connector
	statement string
	attempts  atomic.Int32
}
type ysqlCLIStdlibConn = stdlib.Conn
type ysqlCLIFaultConn struct {
	*ysqlCLIStdlibConn
	fault *ysqlCLIReplyFault
}

func (f *ysqlCLIReplyFault) Connect(ctx context.Context) (driver.Conn, error) {
	raw, err := f.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &ysqlCLIFaultConn{raw.(*stdlib.Conn), f}, nil
}
func (c *ysqlCLIFaultConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if query != c.fault.statement {
		return c.ysqlCLIStdlibConn.ExecContext(ctx, query, args)
	}
	c.fault.attempts.Add(1)
	result, err := c.ysqlCLIStdlibConn.ExecContext(ctx, query, args)
	if err != nil {
		return result, err
	}
	return nil, io.ErrUnexpectedEOF
}
func TestYugabyteNativeCLISourceFreeDirtyRecovery(t *testing.T) {
	f := ysqlCLIOpen(t)
	ysqlCLIFiles(t)
	missing := "missing-operator-catalog"
	ysqlCLISuccess(t, f.env, "--dir", missing, "bootstrap")
	catalog, err := native.ParseCatalog(os.DirFS("migrations"))
	if err != nil {
		t.Fatal(err)
	}
	direct, err := native.NewRunner(f.db, f.schema, catalog)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := direct.Plan(t.Context(), migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	previewID, statement := f.plan(t, migrate.Up)
	if statement != plan.SQL {
		t.Fatal("CLI and public runner disagree on reviewed DDL")
	}
	reserved, err := f.db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var cfg *pgx.ConnConfig
	err = reserved.Raw(func(raw any) error { cfg = raw.(*stdlib.Conn).Conn().Config().Copy(); return nil })
	closeErr := reserved.Close()
	if err != nil || closeErr != nil || cfg == nil {
		t.Fatal("copy registered native connection configuration")
	}
	fault := &ysqlCLIReplyFault{Connector: stdlib.GetConnector(*cfg), statement: statement}
	pool := sql.OpenDB(fault)
	t.Cleanup(func() {
		if err := pool.Close(); err != nil {
			t.Error(err)
		}
	})
	runner, err := native.NewRunner(pool, f.schema, catalog)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = runner.Execute(t.Context(), migrate.Up, plan.ID); !errors.Is(err, migrate.ErrDirty) || !errors.Is(err, migrate.ErrCommitOutcomeUnknown) {
		t.Fatalf("lost native reply failed to preserve claim: %v", err)
	}
	oid := f.oid(t, ysqlCLITable)
	if oid == 0 {
		t.Fatal("real application DDL did not commit")
	}
	if _, err := f.db.ExecContext(t.Context(), "INSERT INTO "+ysqlCLIQuote(f.schema)+`."CLIEvents" (id,"Title",active) VALUES (7,'recovered data',true)`); err != nil {
		t.Fatal("write independently acknowledged application data before recovery")
	}
	before := f.journal(t)
	inspection := ysqlCLISuccess(t, f.env, "--dir", missing, "inspect-claim")
	var inspected struct {
		Dirty bool `json:"dirty"`
		Claim *struct {
			Token       string `json:"token"`
			PlanID      string `json:"plan_id"`
			SQL         string `json:"sql"`
			Marker      string `json:"marker"`
			CanResume   bool   `json:"can_resume"`
			ObservedOID int64  `json:"observed_oid"`
		} `json:"claim"`
	}
	if json.Unmarshal(inspection.Data, &inspected) != nil || !inspected.Dirty || inspected.Claim == nil || inspected.Claim.PlanID != plan.ID || inspected.Claim.SQL != statement || !inspected.Claim.CanResume || inspected.Claim.ObservedOID != oid || inspected.Claim.Marker != plan.Marker {
		t.Fatal("source-free CLI inspection lost committed claim evidence")
	}
	token := inspected.Claim.Token
	for _, args := range [][]string{{"up", "--expect-plan", previewID}, {"--dir", missing, "resume", "--token", strings.Repeat("e", 32)}} {
		if e, code := ysqlCLIRun(t, f.env, args...); code != ExitError || e.Error == nil || f.journal(t) != before {
			t.Fatal("pending claim accepted redispatch or wrong recovery token")
		}
	}
	for i := 0; i < 2; i++ {
		result := ysqlCLISuccess(t, f.env, "--dir", missing, "resume", "--token", token)
		var receipt map[string]bool
		if json.Unmarshal(result.Data, &receipt) != nil || !receipt["resumed"] {
			t.Fatal("source-free token recovery omitted its receipt")
		}
		if _, globalClean := receipt["dirty"]; globalClean {
			t.Fatal("token receipt claimed global cleanliness")
		}
	}
	f.history(t, 1, oid)
	clean := ysqlCLISuccess(t, f.env, "--dir", missing, "inspect-claim")
	var state struct {
		Dirty bool             `json:"dirty"`
		Claim *json.RawMessage `json:"claim"`
	}
	if json.Unmarshal(clean.Data, &state) != nil || state.Dirty || state.Claim != nil || f.oid(t, ysqlCLITable) != oid || fault.attempts.Load() != 1 {
		t.Fatal("CLI recovery replayed DDL or left a pending claim")
	}
	var revision int64
	if err := f.db.QueryRowContext(t.Context(), "SELECT revision FROM "+ysqlCLIQuote(f.schema)+".gomigrate_control").Scan(&revision); err != nil || revision != 2 {
		t.Fatal("idempotent recovery published history more than once")
	}
	var title string
	if err := f.db.QueryRowContext(t.Context(), "SELECT \"Title\" FROM "+ysqlCLIQuote(f.schema)+`."CLIEvents" WHERE id=7`).Scan(&title); err != nil || title != "recovered data" {
		t.Fatal("source-free recovery changed independently acknowledged application data")
	}
	ysqlCLISuccess(t, f.env, "validate")
}
