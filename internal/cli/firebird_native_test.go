// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	native "github.com/go-gen-ecosystem/go-migrate/firebird"
	"github.com/go-gen-ecosystem/go-migrate/internal/testfixture"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const fbCLITable = "CLIEvents"

type fbCLIFixture struct {
	db  *sql.DB
	env map[string]string
}

func fbCLIOpen(t *testing.T, raw string) fbCLIFixture {
	t.Helper()
	shared := testfixture.FirebirdDatabase(t, raw, fbCLITable, "GOMIGRATE_FB_HISTORY", "GOMIGRATE_FB_CONTROL")
	u, err := url.Parse(shared.DSN)
	if err != nil {
		t.Fatal("normalize verified private Firebird URI")
	}
	q := u.Query()
	q.Set("auth_plugin_name", "Srp256")
	q.Set("auth_plugin_list", "Srp256")
	u.RawQuery = q.Encode()
	return fbCLIFixture{db: shared.DB, env: map[string]string{"GOMIGRATE_DRIVER": "firebird", "GOMIGRATE_DSN": u.String(), "GOMIGRATE_DIR": "migrations"}}
}

func fbCLIFiles(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	t.Logf("project=go-migrate owner=%s source=%s; termination=testing cleanup", t.Name(), dir)
	t.Chdir(dir)
	if err := os.Mkdir("migrations", 0700); err != nil {
		t.Fatal("create private Firebird source")
	}
	write(t, "migrations/1_events.up.sql", `CREATE TABLE "CLIEvents" ("Id" INTEGER PRIMARY KEY,"Flag" BOOLEAN,"Born" DATE)`)
	write(t, "migrations/1_events.down.sql", `DROP TABLE "CLIEvents"`)
}

func (f fbCLIFixture) rows(t *testing.T, query string, args ...any) []string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	tx, err := f.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted, ReadOnly: true})
	if err != nil {
		t.Fatal("independent Firebird observer transaction")
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		t.Fatal("independent Firebird observer query")
	}
	var values []string
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			t.Fatal("scan independent Firebird evidence")
		}
		values = append(values, value)
	}
	readErr, closeErr := rows.Err(), rows.Close()
	if readErr != nil || closeErr != nil {
		t.Fatal("complete independent Firebird evidence")
	}
	if err := tx.Commit(); err != nil {
		t.Fatal("close independent Firebird observation")
	}
	return values
}

func (f fbCLIFixture) object(t *testing.T) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	tx, err := f.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted, ReadOnly: true})
	if err != nil {
		t.Fatal("independent physical object transaction")
	}
	defer func() { _ = tx.Rollback() }()
	var key []byte
	var version int64
	err = tx.QueryRowContext(ctx, `SELECT RDB$DB_KEY,RDB$RECORD_VERSION FROM RDB$RELATIONS WHERE RDB$RELATION_NAME=?`, fbCLITable).Scan(&key, &version)
	if errors.Is(err, sql.ErrNoRows) {
		if err := tx.Commit(); err != nil {
			t.Fatal("complete physical absence read")
		}
		return ""
	}
	if err != nil || len(key) != 8 || version <= 0 {
		t.Fatal("independent physical object witness")
	}
	if err := tx.Commit(); err != nil {
		t.Fatal("complete physical witness read")
	}
	return fmt.Sprintf("%x:%d", key, version)
}

func (f fbCLIFixture) journal(t *testing.T) [32]byte {
	t.Helper()
	values := f.rows(t, `SELECT INSTANCE||':'||TARGET||':'||CAST(REVISION AS VARCHAR(20)) FROM GOMIGRATE_FB_CONTROL`)
	values = append(values, f.rows(t, `SELECT CAST(REVISION AS VARCHAR(20))||':'||PLAN_ID||':'||VERSION_LABEL||':'||CAST(DIRECTION AS VARCHAR(2))||':'||INCARNATION||':'||SHAPE FROM GOMIGRATE_FB_HISTORY ORDER BY REVISION`)...)
	return sha256.Sum256([]byte(strings.Join(values, "\n")))
}

func (f fbCLIFixture) plan(t *testing.T, direction migrate.Direction) (string, string) {
	t.Helper()
	cat, err := native.ParseCatalog(os.DirFS("migrations"))
	if err != nil {
		t.Fatal("parse actual Firebird CLI catalog")
	}
	statement, err := cat.Statement("1", direction)
	if err != nil {
		t.Fatal("select actual Firebird CLI statement")
	}
	text, err := statement.SQL()
	if err != nil {
		t.Fatal("render actual Firebird canonical SQL")
	}
	return neoCLIPreview(t, crdbCLISuccess(t, f.env, direction.String(), "--dry-run"), text), text
}

func (f fbCLIFixture) receipt(t *testing.T, id string, revision int, direction string) {
	t.Helper()
	before := f.journal(t)
	e := crdbCLISuccess(t, f.env, "--dir", "missing-source", "receipt", "--plan-id", id)
	var data struct {
		Found   bool
		Receipt *struct {
			Revision                                      int
			Version, Direction, Table, Incarnation, Shape string
			PlanID                                        string `json:"plan_id"`
		}
	}
	if json.Unmarshal(e.Data, &data) != nil || !data.Found || data.Receipt == nil || data.Receipt.Revision != revision || data.Receipt.Version != "1" || data.Receipt.Direction != direction || data.Receipt.Table != fbCLITable || data.Receipt.PlanID != id || len(data.Receipt.Incarnation) != 64 || len(data.Receipt.Shape) != 64 {
		t.Fatal("source-free CLI receipt differs from committed operation")
	}
	values := f.rows(t, `SELECT CAST(REVISION AS VARCHAR(20))||':'||INCARNATION||':'||SHAPE FROM GOMIGRATE_FB_HISTORY WHERE PLAN_ID=?`, id)
	want := fmt.Sprintf("%d:%s:%s", revision, data.Receipt.Incarnation, data.Receipt.Shape)
	if len(values) != 1 || values[0] != want || f.journal(t) != before {
		t.Fatal("CLI receipt is not immutable independently committed evidence")
	}
}

func TestFirebirdNativeCLIWorkflow(t *testing.T) {
	f := fbCLIOpen(t, os.Getenv("GOMIGRATE_TEST_FIREBIRD_DSN"))
	fbCLIFiles(t)
	if e, code := crdbCLIRun(t, f.env, "up", "--dry-run"); code != ExitError || e.Error == nil || e.Error.Code != "firebird_control_state" || len(f.rows(t, `SELECT TRIM(RDB$RELATION_NAME) FROM RDB$RELATIONS WHERE COALESCE(RDB$SYSTEM_FLAG,0)=0`)) != 0 {
		t.Fatalf("uninitialized CLI preview exit=%d error=%+v", code, e.Error)
	}
	crdbCLISuccess(t, f.env, "--dir", filepath.Join("missing-source", "nothing"), "bootstrap")
	before := f.journal(t)
	up, sqlUp := f.plan(t, migrate.Up)
	if again, _ := f.plan(t, migrate.Up); again != up || f.journal(t) != before || f.object(t) != "" {
		t.Fatal("Firebird CLI preview changed state")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	var stdout, stderr strings.Builder
	code := Run(ctx, "native-fixture", []string{"--dir", "migrations", "up", "--sql"}, &stdout, &stderr, envFunc(f.env))
	cancel()
	if code != ExitOK || !strings.Contains(stdout.String(), sqlUp) {
		t.Fatal("Firebird SQL preview lost canonical statement")
	}
	if e, code := crdbCLIRun(t, f.env, "up"); code != ExitError || e.Error == nil || f.journal(t) != before {
		t.Fatal("Firebird CLI accepted missing approval")
	}
	crdbCLISuccess(t, f.env, "up", "--expect-plan", up)
	first := f.object(t)
	if first == "" {
		t.Fatal("CLI CREATE has no physical witness")
	}
	f.receipt(t, up, 1, "up")
	absent := crdbCLISuccess(t, f.env, "--dir", "missing-source", "receipt", "--plan-id", strings.Repeat("e", 64))
	var absence struct {
		Found   bool
		Receipt *json.RawMessage
	}
	if json.Unmarshal(absent.Data, &absence) != nil || absence.Found || absence.Receipt != nil {
		t.Fatal("source-free receipt route invented an unknown approval")
	}
	status := crdbCLISuccess(t, f.env, "status")
	var state struct {
		Current string
		Dirty   bool
	}
	if json.Unmarshal(status.Data, &state) != nil || state.Current != "1" || state.Dirty {
		t.Fatal("CLI status disagrees with committed history")
	}
	crdbCLISuccess(t, f.env, "validate")
	before = f.journal(t)
	write(t, "migrations/2_incompatible.up.sql", `RECREATE TABLE incompatible (id INTEGER PRIMARY KEY)`)
	write(t, "migrations/2_incompatible.down.sql", `DROP TABLE incompatible`)
	if e, code := crdbCLIRun(t, f.env, "up", "--dry-run"); code != ExitError || e.Error == nil || f.journal(t) != before || f.object(t) != first {
		t.Fatal("CLI accepted incompatible Firebird source or changed target")
	}
	for _, name := range []string{"migrations/2_incompatible.up.sql", "migrations/2_incompatible.down.sql"} {
		if err := os.Remove(name); err != nil {
			t.Fatal("remove only incompatible owned source fixture")
		}
	}
	down, _ := f.plan(t, migrate.Down)
	crdbCLISuccess(t, f.env, "down", "--expect-plan", down)
	if f.object(t) != "" {
		t.Fatal("CLI DROP retained application object")
	}
	f.receipt(t, down, 2, "down")
	f.receipt(t, up, 1, "up")
	fresh, _ := f.plan(t, migrate.Up)
	if fresh == up {
		t.Fatal("Firebird CLI Up/Down approval ABA")
	}
	before = f.journal(t)
	if e, code := crdbCLIRun(t, f.env, "up", "--expect-plan", up); code != ExitError || e.Error == nil || e.Error.Code != "plan_changed" || f.journal(t) != before {
		t.Fatal("stale Firebird CLI approval changed history")
	}
	crdbCLISuccess(t, f.env, "up", "--expect-plan", fresh)
	if second := f.object(t); second == "" || second == first {
		t.Fatal("second CLI CREATE did not change physical incarnation")
	}
	ctx, cancel = context.WithTimeout(t.Context(), 10*time.Second)
	tx, err := f.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		cancel()
		t.Fatal("open owned CLI drift transaction")
	}
	_, err = tx.ExecContext(ctx, `ALTER TABLE "CLIEvents" ADD "Extra" INTEGER`)
	if err == nil {
		err = tx.Commit()
	} else {
		_ = tx.Rollback()
	}
	cancel()
	if err != nil {
		t.Fatal("alter only owned CLI application table")
	}
	before = f.journal(t)
	drifted := f.object(t)
	if e, code := crdbCLIRun(t, f.env, "validate"); code != ExitError || e.Error == nil || f.journal(t) != before || f.object(t) != drifted {
		t.Fatal("CLI validation ignored physical drift or changed history")
	}
}

func fbCLINoOperatorTools(t *testing.T, cs *mcp.ClientSession) {
	t.Helper()
	neoCLINoOperatorTools(t, cs)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	tools, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal("list actual MCP capabilities")
	}
	for _, tool := range tools.Tools {
		if strings.Contains(strings.ToLower(tool.Name), "receipt") {
			t.Fatal("MCP exposed operator receipt route")
		}
	}
}

func TestFirebirdNativeMCPOperatorRoundTrip(t *testing.T) {
	raw := os.Getenv("GOMIGRATE_TEST_FIREBIRD_DSN")
	if raw == "" {
		t.Skip("owned local Firebird fixture not configured")
	}
	second := os.Getenv("GOMIGRATE_TEST_FIREBIRD_SECOND_DSN")
	if second == "" {
		t.Skip("second exclusive Firebird database required for target-bound grants")
	}
	a, b := fbCLIOpen(t, raw), fbCLIOpen(t, second)
	fbCLIFiles(t)
	for _, f := range []fbCLIFixture{a, b} {
		crdbCLISuccess(t, f.env, "--dir", "missing-source", "bootstrap")
	}
	ga, gb := mcpGlobals(a.env), mcpGlobals(b.env)
	preview := connectMCP(t, ga)
	fbCLINoOperatorTools(t, preview)
	up, sqlUp := a.plan(t, migrate.Up)
	crdbCLIMCPPreview(t, preview, "plan", nil, up, sqlUp)
	crdbCLIMCPPreview(t, preview, "apply", nil, up, sqlUp)
	beforeA, beforeB := a.journal(t), b.journal(t)
	fbCLIApprovalError(t, preview, "apply", approvalArgs(up), "operator_approval_required")
	fbCLIApprovalError(t, connectMCP(t, ga, newMCPGrant("rollback", up, false)), "apply", approvalArgs(up), "operator_approval_required")
	fbCLIApprovalError(t, connectMCP(t, ga, newMCPGrant("apply", up, false)), "apply", approvalArgs(strings.Repeat("b", 64)), "operator_approval_required")
	cross := connectMCP(t, gb, newMCPGrant("apply", up, false))
	fbCLIApprovalError(t, cross, "apply", approvalArgs(up), "plan_changed")
	fbCLIApprovalError(t, cross, "apply", approvalArgs(up), "operator_approval_required")
	if a.journal(t) != beforeA || b.journal(t) != beforeB || a.object(t) != "" || b.object(t) != "" {
		t.Fatal("unapproved or wrong-target MCP call changed physical state")
	}
	// The existing operator child entrypoint calls generic Run with real process
	// environment; despite its historical helper name it is driver-independent.
	operator := crdbCLIMCPProcess(t, a.env, "--approve-apply", up)
	if e, failed, _ := nativeCHCall(t, operator, "apply", approvalArgs(up)); failed || !e.OK {
		t.Fatal("operator-granted Firebird MCP apply failed")
	}
	fbCLIApprovalError(t, operator, "apply", approvalArgs(up), "operator_approval_required")
	fbCLIApprovalError(t, connectMCP(t, ga, newMCPGrant("apply", up, false)), "apply", approvalArgs(up), "plan_changed")
	if a.object(t) == "" {
		t.Fatal("MCP apply has no independent physical object")
	}
	a.receipt(t, up, 1, "up")
	for _, tool := range []string{"status", "validate"} {
		if e, failed, _ := nativeCHCall(t, preview, tool, nil); failed || !e.OK {
			t.Fatal("native MCP history readback failed")
		}
	}
	bUp, _ := b.plan(t, migrate.Up)
	crdbCLISuccess(t, b.env, "up", "--expect-plan", bUp)
	b.receipt(t, bUp, 1, "up")
	beforeB = b.journal(t)
	bObject := b.object(t)
	down, sqlDown := a.plan(t, migrate.Down)
	crdbCLIMCPPreview(t, preview, "plan", map[string]any{"direction": "down", "steps": 1}, down, sqlDown)
	fbCLIApprovalError(t, preview, "rollback", approvalArgs(down), "operator_approval_required")
	fbCLIApprovalError(t, connectMCP(t, gb, newMCPGrant("rollback", down, false)), "rollback", approvalArgs(down), "plan_changed")
	if b.journal(t) != beforeB || b.object(t) != bObject {
		t.Fatal("cross-database rollback modified matching history")
	}
	rollback := crdbCLIMCPProcess(t, a.env, "--approve-rollback", down)
	if e, failed, _ := nativeCHCall(t, rollback, "rollback", approvalArgs(down)); failed || !e.OK {
		t.Fatal("operator-granted Firebird rollback failed")
	}
	fbCLIApprovalError(t, rollback, "rollback", approvalArgs(down), "operator_approval_required")
	fbCLIApprovalError(t, connectMCP(t, ga, newMCPGrant("rollback", down, false)), "rollback", approvalArgs(down), "plan_changed")
	if a.object(t) != "" || b.object(t) != bObject || b.journal(t) != beforeB {
		t.Fatal("MCP roundtrip affected wrong physical database")
	}
	a.receipt(t, down, 2, "down")
}

func fbCLIApprovalError(t *testing.T, cs *mcp.ClientSession, tool string, args map[string]any, want string) {
	t.Helper()
	envelope, failed, result := nativeCHCall(t, cs, tool, args)
	encoded, err := json.Marshal(result)
	if err != nil {
		t.Fatal("encode actual MCP error for redaction check")
	}
	for _, name := range []string{"GOMIGRATE_TEST_FIREBIRD_DSN", "GOMIGRATE_TEST_FIREBIRD_SECOND_DSN"} {
		raw := os.Getenv(name)
		if raw == "" {
			continue
		}
		uri := raw
		if !strings.HasPrefix(uri, "firebird://") {
			uri = "firebird://" + uri
		}
		parsed, err := url.Parse(uri)
		if err != nil || parsed.User == nil {
			t.Fatal("parse already-verified private fixture for redaction check")
		}
		password, _ := parsed.User.Password()
		for _, secret := range []string{raw, uri, password, url.QueryEscape(password)} {
			if secret != "" && strings.Contains(string(encoded), secret) {
				t.Fatal("actual MCP error leaked fixture authentication")
			}
		}
	}
	if !failed || envelope.Error == nil || envelope.Error.Code != want {
		t.Fatalf("native %s approval error=%+v want=%s", tool, envelope.Error, want)
	}
}
