// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	gocql "github.com/apache/cassandra-gocql-driver/v2"
	migrate "github.com/go-gen-ecosystem/go-migrate"
	native "github.com/go-gen-ecosystem/go-migrate/cassandra"
	"github.com/go-gen-ecosystem/go-migrate/internal/testfixture"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const cassandraNativeTable = "CLIEvents"

type cassandraNativeFixture struct {
	addresses []string
	nodes     []*gocql.Session
	hostIDs   [2]gocql.UUID
}
type cassandraNativeColumn struct {
	Kind     string
	Position int
	Type     string
}
type cassandraNativePreview struct {
	ID, CQL string
	TableID gocql.UUID
}

func cassandraNativeOpen(t *testing.T) cassandraNativeFixture {
	t.Helper()
	addresses, err := testfixture.CassandraAddresses(os.Getenv("GOMIGRATE_TEST_CASSANDRA_HOSTS"), os.Getenv("GOMIGRATE_TEST_CASSANDRA_DISPOSABLE"))
	if err != nil {
		t.Fatal(err)
	}
	if addresses == nil {
		t.Skip("owned two-node Cassandra fixture not configured")
	}
	return nativeCQLFixture(t, addresses)
}

func nativeCQLFixture(t *testing.T, addresses []string) cassandraNativeFixture {
	t.Helper()
	f := cassandraNativeFixture{addresses: addresses, nodes: make([]*gocql.Session, 0, len(addresses))}
	for _, address := range addresses {
		f.nodes = append(f.nodes, testfixture.CassandraNode(t, address, ""))
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	for i, node := range f.nodes {
		if err := node.Query("SELECT host_id FROM system.local WHERE key='local'").ScanContext(ctx, &f.hostIDs[i]); err != nil || f.hostIDs[i] == (gocql.UUID{}) {
			t.Fatal("read actual Cassandra fixture node identity failed")
		}
	}
	if f.hostIDs[0] == f.hostIDs[1] {
		t.Fatal("Cassandra CLI observers reached the same physical node")
	}
	return f
}

func (f cassandraNativeFixture) keyspace(t *testing.T) (string, map[string]string) {
	t.Helper()
	name := testfixture.CassandraKeyspace(t, f.nodes, f.hostIDs, "gm_cli_cql_", 2, "gomigrate_history", cassandraNativeTable)
	return name, map[string]string{"GOMIGRATE_DRIVER": "cassandra", "GOMIGRATE_DSN": "cassandra://" + f.addresses[0] + "/" + name, "GOMIGRATE_DIR": "migrations"}
}
func cassandraNativeFiles(t *testing.T) {
	t.Helper()
	if err := os.MkdirAll("migrations/nested", 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, "migrations/nested/001_events.up.cql", `CREATE TABLE "CLIEvents" ("Tenant" uuid,"Bucket" int,"EventTime" timestamp,"Sequence" bigint,"Payload" text,PRIMARY KEY (("Tenant","Bucket"),"EventTime","Sequence"))`)
	write(t, "migrations/nested/001_events.down.cql", `DROP TABLE "CLIEvents"`)
}

func cassandraNativeRun(t *testing.T, env map[string]string, args ...string) (testEnvelope, int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	var out, stderr bytes.Buffer
	code := Run(ctx, "native-fixture", slices.Concat([]string{"-o", "json", "--dir", "migrations"}, args), &out, &stderr, envFunc(env))
	return decode(t, out.String()), code
}
func cassandraNativeSuccess(t *testing.T, env map[string]string, args ...string) testEnvelope {
	t.Helper()
	e, code := cassandraNativeRun(t, env, args...)
	if code != ExitOK || !e.OK {
		t.Fatalf("native Cassandra CLI %s failed exit=%d error=%+v", args[0], code, e.Error)
	}
	return e
}
func cassandraNativePlan(t *testing.T, e testEnvelope, keyspace string, direction migrate.Direction) cassandraNativePreview {
	t.Helper()
	catalog, err := native.ParseCatalog(os.DirFS("migrations"))
	if err != nil {
		t.Fatal(err)
	}
	statement, err := catalog.Statement("1", direction)
	if err != nil {
		t.Fatal(err)
	}
	return nativeCQLPreview(t, e, keyspace, cassandraNativeTable, statement.CQL, direction)
}

func nativeCQLPreview(t *testing.T, e testEnvelope, keyspace, table, canonical string, direction migrate.Direction) cassandraNativePreview {
	t.Helper()
	var err error
	var data struct {
		ID         string `json:"plan_id"`
		Migrations []struct {
			Statements []string `json:"statements"`
		} `json:"migrations"`
	}
	if json.Unmarshal(e.Data, &data) != nil || len(data.ID) != 64 || len(data.Migrations) != 1 || len(data.Migrations[0].Statements) != 1 {
		t.Fatal("native CQL preview lost exact statement or plan identity")
	}
	base := strings.Replace(canonical, `"`+table+`"`, `"`+keyspace+`"."`+table+`"`, 1)
	preview := cassandraNativePreview{ID: data.ID, CQL: data.Migrations[0].Statements[0]}
	if direction == migrate.Up {
		body, id, found := strings.Cut(preview.CQL, " WITH ID = ")
		if !found || body != base {
			t.Fatal("native preview differs from qualified canonical catalog")
		}
		preview.TableID, err = gocql.ParseUUID(id)
		if err != nil || preview.TableID.String() != id {
			t.Fatal("native preview lost explicit canonical physical UUID")
		}
	} else if preview.CQL != base {
		t.Fatal("native Down preview differs from exact approved CQL")
	}
	return preview
}

func (f cassandraNativeFixture) journal(t *testing.T, keyspace string, revision int64) [32]byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	var digest [32]byte
	var identity string
	var controlID gocql.UUID
	for i, node := range f.nodes {
		var id gocql.UUID
		var foundIdentity, payload string
		var foundRevision int64
		if node.Query("SELECT id FROM system_schema.tables WHERE keyspace_name=? AND table_name='gomigrate_history'", keyspace).ScanContext(ctx, &id) != nil || id == (gocql.UUID{}) || i > 0 && id != controlID {
			t.Fatal("independent journal physical identity differs")
		}
		controlID = id
		if err := node.Query(`SELECT identity,revision,payload FROM "`+keyspace+`".gomigrate_history WHERE slot='state'`).Consistency(gocql.LocalOne).ScanContext(ctx, &foundIdentity, &foundRevision, &payload); err != nil || foundRevision != revision || len(foundIdentity) != 32 {
			t.Fatal("independent actual journal revision differs")
		}
		hash := sha256.Sum256([]byte(payload))
		if i > 0 && (hash != digest || foundIdentity != identity) {
			t.Fatal("actual journal replicas disagree")
		}
		digest, identity = hash, foundIdentity
	}
	return digest
}

func (f cassandraNativeFixture) app(t *testing.T, keyspace string, expected gocql.UUID, want bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
	defer cancel()
	columnsWant := map[string]cassandraNativeColumn{"Tenant": {"partition_key", 0, "uuid"}, "Bucket": {"partition_key", 1, "int"}, "EventTime": {"clustering", 0, "timestamp"}, "Sequence": {"clustering", 1, "bigint"}, "Payload": {"regular", -1, "text"}}
	if err := testfixture.WaitCassandra(ctx, func(attempt context.Context) error {
		for _, node := range f.nodes {
			var id gocql.UUID
			err := node.Query("SELECT id FROM system_schema.tables WHERE keyspace_name=? AND table_name=?", keyspace, cassandraNativeTable).ScanContext(attempt, &id)
			if !want {
				if !errors.Is(err, gocql.ErrNotFound) {
					return errors.New("unexpected application metadata or unavailable observation")
				}
				var invalid *gocql.RequestErrInvalid
				err = node.Query(`DESCRIBE TABLE "` + keyspace + `"."CLIEvents" WITH INTERNALS`).ExecContext(attempt)
				if !errors.As(err, &invalid) || invalid.Message() != "Table 'CLIEvents' not found in keyspace '"+keyspace+"'" {
					return errors.New("runtime absence not proved")
				}
				continue
			}
			if err != nil || id != expected {
				return errors.New("application physical UUID differs from approval")
			}
			columns := make(map[string]cassandraNativeColumn)
			iter := node.Query("SELECT column_name,kind,position,type FROM system_schema.columns WHERE keyspace_name=? AND table_name=?", keyspace, cassandraNativeTable).IterContext(attempt)
			var name string
			var col cassandraNativeColumn
			for iter.Scan(&name, &col.Kind, &col.Position, &col.Type) {
				columns[name] = col
			}
			if err := iter.Close(); err != nil {
				return err
			}
			if !reflect.DeepEqual(columns, columnsWant) {
				return errors.New("actual mixed-case application shape differs")
			}
			row := make(map[string]any)
			if node.Query(`DESCRIBE TABLE "`+keyspace+`"."CLIEvents" WITH INTERNALS`).MapScanContext(attempt, row) != nil || row["name"] != `"CLIEvents"` || row["type"] != "table" || row["keyspace_name"] != keyspace {
				return errors.New("application runtime descriptor differs")
			}
			text, ok := row["create_statement"].(string)
			if !ok || !strings.Contains(text, id.String()) {
				return errors.New("runtime table UUID differs")
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func cassandraNativeMCPPreview(t *testing.T, cs *mcp.ClientSession, tool string, args map[string]any, want cassandraNativePreview) {
	t.Helper()
	e, failed, res := nativeCHCall(t, cs, tool, args)
	if tool == "plan" {
		if failed || !e.OK {
			t.Fatalf("native Cassandra MCP plan failed: %+v", e.Error)
		}
	} else if !failed || e.Error == nil || e.Error.Code != "confirmation_required" {
		t.Fatal("MCP omitted native pre-confirmation preview")
	}
	if neoCLIPreview(t, e, want.CQL) != want.ID {
		t.Fatal("CLI/MCP approvals differ for same actual target")
	}
	texts := 0
	for _, content := range res.Content {
		if text, ok := content.(*mcp.TextContent); ok {
			texts++
			if neoCLIPreview(t, decode(t, text.Text), want.CQL) != want.ID {
				t.Fatal("MCP text lost portable exact CQL")
			}
		}
	}
	if texts == 0 {
		t.Fatal("MCP omitted portable CQL preview")
	}
}

// Use the existing child entry point, exercising real Cobra startup grant flags
// and real SDK stdio transport without installing or launching another binary.
func cassandraNativeMCPProcess(t *testing.T, env map[string]string, grantFlags ...string) *mcp.ClientSession {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), time.Minute)
	t.Cleanup(cancel)
	args := slices.Concat([]string{"-test.run=^TestMCPOperatorGrantProcess$", "--", "--driver", env["GOMIGRATE_DRIVER"], "--dsn", env["GOMIGRATE_DSN"], "--dir", "migrations", "mcp"}, grantFlags)
	cmd := exec.CommandContext(ctx, exe, args...)
	cmd.Env = append(cmd.Environ(), mcpGrantProcessSwitch+"=1")
	cmd.Stderr = os.Stderr
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "cassandra-native-operator"}, nil).Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
	if err != nil {
		t.Fatal("connect actual native operator MCP process failed")
	}
	t.Logf("project=go-migrate owner=%s MCP operator pid=%d started=%s; real startup grant flags; termination=close stdin and wait", t.Name(), cmd.Process.Pid, time.Now().UTC().Format(time.RFC3339Nano))
	t.Cleanup(func() {
		if err := cs.Close(); err != nil {
			t.Error("close native operator MCP process failed")
		}
		if cmd.ProcessState == nil || !cmd.ProcessState.Exited() {
			t.Errorf("owned MCP operator process %d did not exit", cmd.Process.Pid)
		} else {
			t.Logf("owned MCP operator pid=%d exit=%d", cmd.Process.Pid, cmd.ProcessState.ExitCode())
		}
	})
	return cs
}

func TestCassandraNativeCLIWorkflow(t *testing.T) {
	f := cassandraNativeOpen(t)
	t.Chdir(t.TempDir())
	cassandraNativeFiles(t)
	keyspace, env := f.keyspace(t)
	if e, code := cassandraNativeRun(t, env, "up", "--dry-run"); code != ExitError || e.Error == nil || e.Error.Code != "approval_target_unavailable" {
		t.Fatal("uninitialized native prediction did not fail closed")
	}
	for _, node := range f.nodes {
		var name string
		if err := node.Query("SELECT table_name FROM system_schema.tables WHERE keyspace_name=? AND table_name='gomigrate_history'", keyspace).ScanContext(t.Context(), &name); !errors.Is(err, gocql.ErrNotFound) {
			t.Fatal("read-only prediction bootstrapped native journal")
		}
	}
	missing := "known-missing-cql-source"
	cassandraNativeSuccess(t, env, "--dir", missing, "bootstrap")
	before := f.journal(t, keyspace, 0)
	up := cassandraNativePlan(t, cassandraNativeSuccess(t, env, "up", "--dry-run"), keyspace, migrate.Up)
	again := cassandraNativePlan(t, cassandraNativeSuccess(t, env, "up", "--dry-run"), keyspace, migrate.Up)
	if up != again || f.journal(t, keyspace, 0) != before {
		t.Fatal("prediction changed native journal/approval")
	}
	f.app(t, keyspace, gocql.UUID{}, false)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	var out, stderr bytes.Buffer
	code := Run(ctx, "native-fixture", []string{"--dir", "migrations", "up", "--sql"}, &out, &stderr, envFunc(env))
	cancel()
	if code != ExitOK || !strings.Contains(out.String(), up.CQL) {
		t.Fatal("CLI --sql lost exact reviewed CQL")
	}
	if e, code := cassandraNativeRun(t, env, "up"); code != ExitError || e.Error == nil {
		t.Fatal("native CLI accepted missing expected approval")
	}
	if f.journal(t, keyspace, 0) != before {
		t.Fatal("unapproved execution changed journal")
	}
	cassandraNativeSuccess(t, env, "up", "--expect-plan", up.ID)
	f.app(t, keyspace, up.TableID, true)
	before = f.journal(t, keyspace, 2)
	status := cassandraNativeSuccess(t, env, "status")
	var state struct {
		Current string `json:"current"`
		Dirty   bool   `json:"dirty"`
	}
	if json.Unmarshal(status.Data, &state) != nil || state.Current != "1" || state.Dirty {
		t.Fatal("CLI status lost actual clean applied history")
	}
	cassandraNativeSuccess(t, env, "validate")
	clean := cassandraNativeSuccess(t, env, "--dir", missing, "inspect-claim")
	var claim struct {
		Dirty bool            `json:"dirty"`
		Claim json.RawMessage `json:"claim"`
	}
	if json.Unmarshal(clean.Data, &claim) != nil || claim.Dirty || len(claim.Claim) > 0 && !bytes.Equal(claim.Claim, []byte("null")) {
		t.Fatal("clean source-free inspection returned unresolved claim")
	}
	cassandraNativeSuccess(t, env, "--dir", missing, "resume")
	if f.journal(t, keyspace, 2) != before {
		t.Fatal("clean source-free recovery changed actual history")
	}
	if e, code := cassandraNativeRun(t, env, "up", "--expect-plan", up.ID); code != ExitError || e.Error == nil || e.Error.Code != "plan_changed" {
		t.Fatal("CLI accepted stale native apply approval")
	}
	down := cassandraNativePlan(t, cassandraNativeSuccess(t, env, "down", "--dry-run"), keyspace, migrate.Down)
	cassandraNativeSuccess(t, env, "down", "--expect-plan", down.ID)
	f.app(t, keyspace, gocql.UUID{}, false)
	f.journal(t, keyspace, 4)
}

func TestCassandraNativeMCPOperatorRoundTrip(t *testing.T) {
	f := cassandraNativeOpen(t)
	t.Chdir(t.TempDir())
	cassandraNativeFiles(t)
	a, envA := f.keyspace(t)
	b, envB := f.keyspace(t)
	cassandraNativeSuccess(t, envA, "--dir", "missing-source", "bootstrap")
	cassandraNativeSuccess(t, envB, "--dir", "missing-source", "bootstrap")
	ga, gb := mcpGlobals(envA), mcpGlobals(envB)
	preview := connectMCP(t, ga)
	neoCLINoOperatorTools(t, preview)
	up := cassandraNativePlan(t, cassandraNativeSuccess(t, envA, "up", "--dry-run"), a, migrate.Up)
	cassandraNativeMCPPreview(t, preview, "plan", nil, up)
	cassandraNativeMCPPreview(t, preview, "apply", nil, up)
	beforeA, beforeB := f.journal(t, a, 0), f.journal(t, b, 0)
	nativeCHApprovalError(t, preview, "apply", approvalArgs(up.ID), "operator_approval_required")
	nativeCHApprovalError(t, connectMCP(t, ga, newMCPGrant("rollback", up.ID, false)), "apply", approvalArgs(up.ID), "operator_approval_required")
	nativeCHApprovalError(t, connectMCP(t, ga, newMCPGrant("apply", up.ID, false)), "apply", approvalArgs(strings.Repeat("b", 64)), "operator_approval_required")
	cross := connectMCP(t, gb, newMCPGrant("apply", up.ID, false))
	nativeCHApprovalError(t, cross, "apply", approvalArgs(up.ID), "plan_changed")
	nativeCHApprovalError(t, cross, "apply", approvalArgs(up.ID), "operator_approval_required")
	if f.journal(t, a, 0) != beforeA || f.journal(t, b, 0) != beforeB {
		t.Fatal("unapproved/cross-target MCP mutated real journal")
	}
	f.app(t, a, gocql.UUID{}, false)
	f.app(t, b, gocql.UUID{}, false)
	approved := cassandraNativeMCPProcess(t, envA, "--approve-apply", up.ID)
	cassandraNativeMCPPreview(t, approved, "apply", nil, up)
	if e, failed, _ := nativeCHCall(t, approved, "apply", approvalArgs(up.ID)); failed || !e.OK {
		t.Fatalf("real operator startup apply failed: %+v", e.Error)
	}
	nativeCHApprovalError(t, approved, "apply", approvalArgs(up.ID), "operator_approval_required")
	nativeCHApprovalError(t, connectMCP(t, ga, newMCPGrant("apply", up.ID, false)), "apply", approvalArgs(up.ID), "plan_changed")
	f.app(t, a, up.TableID, true)
	f.journal(t, a, 2)
	for _, tool := range []string{"status", "validate"} {
		if e, failed, _ := nativeCHCall(t, preview, tool, nil); failed || !e.OK {
			t.Fatal("native MCP actual journal readback failed")
		}
	}
	cassandraNativeSuccess(t, envA, "status")
	bUp := cassandraNativePlan(t, cassandraNativeSuccess(t, envB, "up", "--dry-run"), b, migrate.Up)
	cassandraNativeSuccess(t, envB, "up", "--expect-plan", bUp.ID)
	f.app(t, b, bUp.TableID, true)
	beforeB = f.journal(t, b, 2)
	down := cassandraNativePlan(t, cassandraNativeSuccess(t, envA, "down", "--dry-run"), a, migrate.Down)
	cassandraNativeMCPPreview(t, preview, "plan", map[string]any{"direction": "down", "steps": 1}, down)
	cassandraNativeMCPPreview(t, preview, "rollback", map[string]any{"steps": 1}, down)
	nativeCHApprovalError(t, preview, "rollback", approvalArgs(down.ID), "operator_approval_required")
	nativeCHApprovalError(t, connectMCP(t, gb, newMCPGrant("rollback", down.ID, false)), "rollback", approvalArgs(down.ID), "plan_changed")
	if f.journal(t, b, 2) != beforeB {
		t.Fatal("cross-target rollback changed destination history")
	}
	f.app(t, b, bUp.TableID, true)
	rollback := cassandraNativeMCPProcess(t, envA, "--approve-rollback", down.ID)
	if e, failed, _ := nativeCHCall(t, rollback, "rollback", approvalArgs(down.ID)); failed || !e.OK {
		t.Fatalf("real operator startup rollback failed: %+v", e.Error)
	}
	nativeCHApprovalError(t, rollback, "rollback", approvalArgs(down.ID), "operator_approval_required")
	nativeCHApprovalError(t, connectMCP(t, ga, newMCPGrant("rollback", down.ID, false)), "rollback", approvalArgs(down.ID), "plan_changed")
	f.app(t, a, gocql.UUID{}, false)
	f.journal(t, a, 4)
	f.app(t, b, bUp.TableID, true)
	if f.journal(t, b, 2) != beforeB {
		t.Fatal("authorized roundtrip changed other target")
	}
}
