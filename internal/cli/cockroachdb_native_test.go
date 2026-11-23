// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	native "github.com/go-gen-ecosystem/go-migrate/cockroachdb"
	"github.com/go-gen-ecosystem/go-migrate/internal/testfixture"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const crdbCLITable = "CLIEvents"

type crdbCLIFixture struct {
	db     *sql.DB
	schema string
	owner  string
	env    map[string]string
}

func crdbCLIQuote(name string) string { return `"` + strings.ReplaceAll(name, `"`, `""`) + `"` }

func crdbCLIOpen(t *testing.T) crdbCLIFixture {
	t.Helper()
	shared := testfixture.CockroachSchema(t, "GMCLI_", crdbCLITable)
	f := crdbCLIFixture{db: shared.DB, schema: shared.Schema, owner: shared.Owner}
	u, err := url.Parse(os.Getenv("GOMIGRATE_TEST_COCKROACH_DSN"))
	if err != nil || u.Host == "" || u.Opaque != "" || u.Fragment != "" {
		t.Fatal("CLI fixture requires the verified CockroachDB URL form")
	}
	u.Scheme = "cockroachdb"
	query := u.Query()
	query.Set("gomigrate_schema", f.schema)
	u.RawQuery = query.Encode()
	f.env = map[string]string{"GOMIGRATE_DRIVER": "cockroachdb", "GOMIGRATE_DSN": u.String(), "GOMIGRATE_DIR": "migrations"}
	return f
}
func crdbCLIFiles(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	t.Logf("owner=%s temporary source directory=%s; termination=testing cleanup", t.Name(), dir)
	t.Chdir(dir)
	if err := os.Mkdir("migrations", 0o700); err != nil {
		t.Fatal("create private native source directory")
	}
	write(t, "migrations/1_events.up.sql", `CREATE TABLE "CLIEvents" (id INT8 PRIMARY KEY, "Title" STRING, active BOOL)`)
	write(t, "migrations/1_events.down.sql", `DROP TABLE "CLIEvents"`)
}

func crdbCLIRun(t *testing.T, env map[string]string, args ...string) (testEnvelope, int) {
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

func crdbCLISuccess(t *testing.T, env map[string]string, args ...string) testEnvelope {
	t.Helper()
	e, code := crdbCLIRun(t, env, args...)
	if code != ExitOK || !e.OK {
		t.Fatalf("native CockroachDB CLI failed exit=%d error=%+v", code, e.Error)
	}
	return e
}

func (f crdbCLIFixture) statement(t *testing.T, dir migrate.Direction) string {
	t.Helper()
	catalog, err := native.ParseCatalog(os.DirFS("migrations"))
	if err != nil {
		t.Fatal("parse native CLI source")
	}
	statement, err := catalog.Statement("1", dir)
	if err != nil {
		t.Fatal("select native CLI statement")
	}
	text, err := statement.SQL(f.schema)
	if err != nil {
		t.Fatal("compile schema-qualified CLI statement")
	}
	return text
}

func (f crdbCLIFixture) plan(t *testing.T, dir migrate.Direction) (string, string) {
	t.Helper()
	command := dir.String()
	statement := f.statement(t, dir)
	return neoCLIPreview(t, crdbCLISuccess(t, f.env, command, "--dry-run"), statement), statement
}

func (f crdbCLIFixture) oid(t *testing.T, table string) int64 {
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

func (f crdbCLIFixture) journal(t *testing.T) [32]byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var value string
	if err := f.db.QueryRowContext(ctx, "SELECT to_jsonb(c)::STRING FROM "+crdbCLIQuote(f.schema)+".gomigrate_control AS c").Scan(&value); err != nil {
		t.Fatal("independent actual CLI journal read failed")
	}
	return sha256.Sum256([]byte(value))
}

func (f crdbCLIFixture) history(t *testing.T, count int, oid int64) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var raw string
	if err := f.db.QueryRowContext(ctx, "SELECT payload::STRING FROM "+crdbCLIQuote(f.schema)+".gomigrate_control").Scan(&raw); err != nil {
		t.Fatal("inspect actual published CLI history")
	}
	var payload struct {
		Applied []struct {
			Version, Table string
			Object         struct{ OID int64 }
		}
		Pending *json.RawMessage
	}
	if json.Unmarshal([]byte(raw), &payload) != nil || len(payload.Applied) != count || payload.Pending != nil {
		t.Fatal("actual published history differs from clean CLI result")
	}
	if count == 1 && (payload.Applied[0].Version != "1" || payload.Applied[0].Table != crdbCLITable || payload.Applied[0].Object.OID != oid) {
		t.Fatal("CLI history lost version or physical object binding")
	}
}

func crdbCLIMCPPreview(t *testing.T, cs *mcp.ClientSession, tool string, args map[string]any, id, statement string) {
	t.Helper()
	e, failed, result := nativeCHCall(t, cs, tool, args)
	if tool == "plan" {
		if failed || !e.OK {
			t.Fatal("native CockroachDB MCP plan failed")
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

const crdbCLIProcessSwitch = "GOMIGRATE_TEST_COCKROACH_OPERATOR"

// The existing generic subprocess entrypoint deliberately supplies an empty
// getenv. This entrypoint uses real process environment so no DSN or credential
// needs to appear in arguments, files, or logs.
func TestCockroachNativeOperatorProcess(t *testing.T) {
	if os.Getenv(crdbCLIProcessSwitch) != "1" {
		return
	}
	i := slices.Index(os.Args, "--")
	if i < 0 || i+1 >= len(os.Args) {
		t.Fatal("missing native MCP operator arguments")
	}
	os.Exit(Run(t.Context(), "native-fixture", os.Args[i+1:], os.Stdout, os.Stderr, os.LookupEnv))
}

func crdbCLIMCPProcess(t *testing.T, env map[string]string, grantFlags ...string) *mcp.ClientSession {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal("locate native MCP operator test executable")
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), time.Minute)
	t.Cleanup(cancel)
	args := slices.Concat([]string{"-test.run=^TestCockroachNativeOperatorProcess$", "--", "mcp"}, grantFlags)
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
	cmd.Env = append(cmd.Env, crdbCLIProcessSwitch+"=1")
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

func TestCockroachNativeCLIWorkflow(t *testing.T) {
	f := crdbCLIOpen(t)
	crdbCLIFiles(t)
	if e, code := crdbCLIRun(t, f.env, "up", "--dry-run"); code != ExitError || e.Error == nil || e.Error.Code != "approval_target_unavailable" || f.oid(t, "gomigrate_control") != 0 {
		t.Fatal("uninitialized CLI plan bootstrapped or failed open")
	}
	missing := filepath.Join("missing-native-source", "no-files")
	crdbCLISuccess(t, f.env, "--dir", missing, "bootstrap")
	controlID := f.oid(t, "gomigrate_control")
	before := f.journal(t)
	up, sqlUp := f.plan(t, migrate.Up)
	again, _ := f.plan(t, migrate.Up)
	if again != up || f.journal(t) != before || f.oid(t, crdbCLITable) != 0 {
		t.Fatal("read-only CLI prediction changed real state")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	var output, stderr bytes.Buffer
	code := Run(ctx, "native-fixture", []string{"--dir", "migrations", "up", "--sql"}, &output, &stderr, envFunc(f.env))
	cancel()
	if code != ExitOK || !strings.Contains(output.String(), sqlUp) {
		t.Fatal("CLI --sql lost canonical schema-qualified SQL")
	}
	if e, code := crdbCLIRun(t, f.env, "up"); code != ExitError || e.Error == nil || f.journal(t) != before {
		t.Fatal("CLI accepted missing approval or changed journal")
	}
	crdbCLISuccess(t, f.env, "up", "--expect-plan", up)
	firstOID := f.oid(t, crdbCLITable)
	if firstOID == 0 {
		t.Fatal("CLI CREATE produced no physical object")
	}
	f.history(t, 1, firstOID)
	status := crdbCLISuccess(t, f.env, "status")
	var state struct {
		Current string
		Dirty   bool
	}
	if json.Unmarshal(status.Data, &state) != nil || state.Current != "1" || state.Dirty {
		t.Fatal("CLI status differs from actual clean history")
	}
	crdbCLISuccess(t, f.env, "validate")
	clean := crdbCLISuccess(t, f.env, "--dir", missing, "inspect-claim")
	var inspection struct {
		Dirty bool
		Claim *json.RawMessage
	}
	if json.Unmarshal(clean.Data, &inspection) != nil || inspection.Dirty || inspection.Claim != nil {
		t.Fatal("source-free CLI inspection invented an outstanding claim")
	}
	before = f.journal(t)
	if e, code := crdbCLIRun(t, f.env, "--dir", missing, "resume", "--token", strings.Repeat("e", 32)); code != ExitError || e.Error == nil || e.Error.Code != "plan_changed" || f.journal(t) != before {
		t.Fatal("stale operator token changed clean state")
	}
	down, _ := f.plan(t, migrate.Down)
	crdbCLISuccess(t, f.env, "down", "--expect-plan", down)
	if f.oid(t, crdbCLITable) != 0 || f.oid(t, "gomigrate_control") != controlID {
		t.Fatal("CLI DROP missed application or replaced journal")
	}
	f.history(t, 0, 0)
	fresh, _ := f.plan(t, migrate.Up)
	if fresh == up {
		t.Fatal("CLI approvals suffered an Up/Down ABA")
	}
	before = f.journal(t)
	if e, code := crdbCLIRun(t, f.env, "up", "--expect-plan", up); code != ExitError || e.Error == nil || e.Error.Code != "plan_changed" || f.journal(t) != before {
		t.Fatal("CLI accepted pre-ABA approval")
	}
	// Explicit driver with the PostgreSQL URL alias is also a native route.
	alias := make(map[string]string, len(f.env))
	for key, value := range f.env {
		alias[key] = value
	}
	alias["GOMIGRATE_DSN"] = strings.Replace(f.env["GOMIGRATE_DSN"], "cockroachdb://", "postgresql://", 1)
	crdbCLISuccess(t, alias, "up", "--expect-plan", fresh)
	secondOID := f.oid(t, crdbCLITable)
	if secondOID == 0 || secondOID == firstOID {
		t.Fatal("fresh CLI execution did not publish a distinct physical incarnation")
	}
	f.history(t, 1, secondOID)
	// Validation is a read-only physical drift check, not just a checksum read.
	ctx, cancel = context.WithTimeout(t.Context(), 15*time.Second)
	_, err := f.db.ExecContext(ctx, "ALTER TABLE "+crdbCLIQuote(f.schema)+`."CLIEvents" ADD COLUMN fixture_note STRING`)
	cancel()
	if err != nil {
		t.Fatal("alter only owned CLI table for validation drift proof")
	}
	before = f.journal(t)
	if e, code := crdbCLIRun(t, f.env, "validate"); code != ExitError || e.Error == nil || f.journal(t) != before || f.oid(t, crdbCLITable) != secondOID {
		t.Fatal("native validation ignored definition drift or changed journal")
	}
}

func TestCockroachNativeCLISourceFreeDirtyRecovery(t *testing.T) {
	f := crdbCLIOpen(t)
	crdbCLIFiles(t)
	missing := "known-missing-operator-catalog"
	crdbCLISuccess(t, f.env, "--dir", missing, "bootstrap")
	planID, statement := f.plan(t, migrate.Up)
	role := "gmcli_user_" + f.owner
	password := nativeCHToken(t)
	t.Logf("project=go-migrate owner=%s resource=private SQL user %s; password stays in memory/TLS; termination=close CLI pools, verify role OID, revoke exact grants and DROP USER", t.Name(), role)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	var count int
	if err := f.db.QueryRowContext(ctx, "SELECT count(*) FROM pg_catalog.pg_roles WHERE rolname=$1", role).Scan(&count); err != nil || count != 0 {
		t.Fatal("private operator-proof user is not proven absent")
	}
	created := false
	var roleID int64
	t.Cleanup(func() {
		if !created {
			return
		}
		clean, stop := context.WithTimeout(context.Background(), 20*time.Second)
		defer stop()
		var actualID int64
		if err := f.db.QueryRowContext(clean, "SELECT oid FROM pg_catalog.pg_roles WHERE rolname=$1", role).Scan(&actualID); err != nil || actualID != roleID {
			t.Error("private user cleanup refuses changed role identity")
			return
		}
		for _, query := range []string{
			"REVOKE ALL ON TABLE " + crdbCLIQuote(f.schema) + ".gomigrate_control FROM " + crdbCLIQuote(role),
			"REVOKE ALL ON SCHEMA " + crdbCLIQuote(f.schema) + " FROM " + crdbCLIQuote(role),
			"DROP USER " + crdbCLIQuote(role),
		} {
			if _, err := f.db.ExecContext(clean, query); err != nil {
				t.Error("private SQL user cleanup failed; retained for fixture owner")
				return
			}
		}
		if err := f.db.QueryRowContext(clean, "SELECT count(*) FROM pg_catalog.pg_roles WHERE rolname=$1", role).Scan(&count); err != nil || count != 0 {
			t.Error("cannot prove private SQL user absence")
		}
	})
	if _, err := f.db.ExecContext(ctx, "CREATE USER "+crdbCLIQuote(role)+" WITH PASSWORD $1", password); err != nil {
		t.Fatal("create private restricted user")
	}
	created = true
	if err := f.db.QueryRowContext(ctx, "SELECT oid FROM pg_catalog.pg_roles WHERE rolname=$1", role).Scan(&roleID); err != nil || roleID == 0 {
		t.Fatal("record private SQL user physical identity")
	}
	for _, query := range []string{
		"GRANT USAGE ON SCHEMA " + crdbCLIQuote(f.schema) + " TO " + crdbCLIQuote(role),
		"GRANT SELECT, UPDATE ON TABLE " + crdbCLIQuote(f.schema) + ".gomigrate_control TO " + crdbCLIQuote(role),
	} {
		if _, err := f.db.ExecContext(ctx, query); err != nil {
			t.Fatal("grant only journal access to private restricted user")
		}
	}
	u, err := url.Parse(f.env["GOMIGRATE_DSN"])
	if err != nil {
		t.Fatal("prepare restricted TLS authentication")
	}
	u.User = url.UserPassword(role, password)
	q := u.Query()
	q.Del("sslcert")
	q.Del("sslkey")
	u.RawQuery = q.Encode()
	restricted := map[string]string{"GOMIGRATE_DRIVER": "cockroachdb", "GOMIGRATE_DSN": u.String(), "GOMIGRATE_DIR": "migrations"}
	e, code := crdbCLIRun(t, restricted, "up", "--expect-plan", planID)
	if code != ExitError || e.Error == nil || e.Error.Code != "dirty" {
		t.Fatalf("actual permission-denied DDL did not preserve dirty claim: exit=%d error=%+v", code, e.Error)
	}
	var data map[string]json.RawMessage
	if json.Unmarshal(e.Data, &data) == nil {
		if _, exists := data["applied"]; exists {
			t.Fatal("failed native execution advertised applied migrations")
		}
	}
	before := f.journal(t)
	inspection := crdbCLISuccess(t, f.env, "--dir", missing, "inspect-claim")
	var inspected struct {
		Dirty bool `json:"dirty"`
		Claim *struct {
			Token, Phase, Version, Table, SQL, Direction string
			BeforeOID                                    int64 `json:"before_oid"`
			AfterOID                                     int64 `json:"after_oid"`
			ObservedOID                                  int64 `json:"observed_oid"`
			CanResume                                    bool  `json:"can_resume"`
			CanCancel                                    bool  `json:"can_cancel"`
		} `json:"claim"`
	}
	if json.Unmarshal(inspection.Data, &inspected) != nil || !inspected.Dirty || inspected.Claim == nil || len(inspected.Claim.Token) != 32 || inspected.Claim.Phase != "claimed" || inspected.Claim.Version != "1" || inspected.Claim.Table != crdbCLITable || inspected.Claim.SQL != statement || inspected.Claim.Direction != "up" || inspected.Claim.BeforeOID != 0 || inspected.Claim.AfterOID != 0 || inspected.Claim.ObservedOID != 0 || inspected.Claim.CanResume || !inspected.Claim.CanCancel {
		t.Fatal("source-free inspection lost exact token, SQL or unchanged physical evidence")
	}
	var wire struct {
		Claim map[string]json.RawMessage `json:"claim"`
	}
	if json.Unmarshal(inspection.Data, &wire) != nil {
		t.Fatal("decode source-free claim wire representation")
	}
	for _, key := range []string{"before_oid", "after_oid", "observed_oid", "can_resume", "can_cancel"} {
		if _, present := wire.Claim[key]; !present {
			t.Fatal("claim wire omitted an explicit zero or false outcome field")
		}
	}
	token := inspected.Claim.Token
	for _, command := range []string{"resume", "cancel-claim"} {
		if e, code := crdbCLIRun(t, f.env, "--dir", missing, command, "--token", strings.Repeat("e", 32)); code != ExitError || e.Error == nil || e.Error.Code != "plan_changed" || f.journal(t) != before {
			t.Fatal("wrong recovery token changed durable dirty claim")
		}
	}
	if e, code := crdbCLIRun(t, f.env, "--dir", missing, "resume", "--token", token); code != ExitError || e.Error == nil || e.Error.Code != "dirty" || f.journal(t) != before {
		t.Fatal("operator resume certified DDL that failed before commit")
	}
	crdbCLISuccess(t, f.env, "--dir", missing, "cancel-claim", "--token", token)
	if f.oid(t, crdbCLITable) != 0 {
		t.Fatal("cancellation created or replayed failed application DDL")
	}
	f.history(t, 0, 0)
	clean := crdbCLISuccess(t, f.env, "--dir", missing, "inspect-claim")
	inspected.Claim = nil
	if json.Unmarshal(clean.Data, &inspected) != nil || inspected.Dirty || inspected.Claim != nil {
		t.Fatal("exact-token operator cancellation left dirty state")
	}
	freshID, _ := f.plan(t, migrate.Up)
	if freshID == planID {
		t.Fatal("operator cancellation retained obsolete approval")
	}
}

func TestCockroachNativeMCPOperatorRoundTrip(t *testing.T) {
	a := crdbCLIOpen(t)
	b := crdbCLIOpen(t)
	crdbCLIFiles(t)
	for _, f := range []crdbCLIFixture{a, b} {
		crdbCLISuccess(t, f.env, "--dir", "missing-source", "bootstrap")
	}
	ga, gb := mcpGlobals(a.env), mcpGlobals(b.env)
	preview := connectMCP(t, ga)
	neoCLINoOperatorTools(t, preview)
	up, sqlUp := a.plan(t, migrate.Up)
	crdbCLIMCPPreview(t, preview, "plan", nil, up, sqlUp)
	crdbCLIMCPPreview(t, preview, "apply", nil, up, sqlUp)
	beforeA, beforeB := a.journal(t), b.journal(t)
	nativeCHApprovalError(t, preview, "apply", approvalArgs(up), "operator_approval_required")
	nativeCHApprovalError(t, connectMCP(t, ga, newMCPGrant("rollback", up, false)), "apply", approvalArgs(up), "operator_approval_required")
	nativeCHApprovalError(t, connectMCP(t, ga, newMCPGrant("apply", up, false)), "apply", approvalArgs(strings.Repeat("b", 64)), "operator_approval_required")
	cross := connectMCP(t, gb, newMCPGrant("apply", up, false))
	nativeCHApprovalError(t, cross, "apply", approvalArgs(up), "plan_changed")
	nativeCHApprovalError(t, cross, "apply", approvalArgs(up), "operator_approval_required")
	if a.journal(t) != beforeA || b.journal(t) != beforeB || a.oid(t, crdbCLITable) != 0 || b.oid(t, crdbCLITable) != 0 {
		t.Fatal("unapproved or cross-target MCP mutated actual state")
	}
	operator := crdbCLIMCPProcess(t, a.env, "--approve-apply", up)
	crdbCLIMCPPreview(t, operator, "apply", nil, up, sqlUp)
	if e, failed, _ := nativeCHCall(t, operator, "apply", approvalArgs(up)); failed || !e.OK {
		t.Fatal("actual operator startup grant could not apply native migration")
	}
	nativeCHApprovalError(t, operator, "apply", approvalArgs(up), "operator_approval_required")
	nativeCHApprovalError(t, connectMCP(t, ga, newMCPGrant("apply", up, false)), "apply", approvalArgs(up), "plan_changed")
	appOID := a.oid(t, crdbCLITable)
	a.history(t, 1, appOID)
	for _, tool := range []string{"status", "validate"} {
		if e, failed, _ := nativeCHCall(t, preview, tool, nil); failed || !e.OK {
			t.Fatal("native MCP readback failed")
		}
	}
	bUp, _ := b.plan(t, migrate.Up)
	crdbCLISuccess(t, b.env, "up", "--expect-plan", bUp)
	bOID := b.oid(t, crdbCLITable)
	b.history(t, 1, bOID)
	beforeB = b.journal(t)
	down, sqlDown := a.plan(t, migrate.Down)
	crdbCLIMCPPreview(t, preview, "plan", map[string]any{"direction": "down", "steps": 1}, down, sqlDown)
	crdbCLIMCPPreview(t, preview, "rollback", map[string]any{"steps": 1}, down, sqlDown)
	nativeCHApprovalError(t, preview, "rollback", approvalArgs(down), "operator_approval_required")
	nativeCHApprovalError(t, connectMCP(t, gb, newMCPGrant("rollback", down, false)), "rollback", approvalArgs(down), "plan_changed")
	if b.journal(t) != beforeB || b.oid(t, crdbCLITable) != bOID {
		t.Fatal("cross-target rollback modified matching destination history")
	}
	rollback := crdbCLIMCPProcess(t, a.env, "--approve-rollback", down)
	if e, failed, _ := nativeCHCall(t, rollback, "rollback", approvalArgs(down)); failed || !e.OK {
		t.Fatal("independently approved operator rollback failed")
	}
	nativeCHApprovalError(t, rollback, "rollback", approvalArgs(down), "operator_approval_required")
	nativeCHApprovalError(t, connectMCP(t, ga, newMCPGrant("rollback", down, false)), "rollback", approvalArgs(down), "plan_changed")
	if a.oid(t, crdbCLITable) != 0 || b.oid(t, crdbCLITable) != bOID || b.journal(t) != beforeB {
		t.Fatal("operator roundtrip altered the wrong physical destination")
	}
	a.history(t, 0, 0)
}
