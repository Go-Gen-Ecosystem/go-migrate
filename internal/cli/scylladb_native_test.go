// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	gocql "github.com/apache/cassandra-gocql-driver/v2"
	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/testfixture"
	native "github.com/go-gen-ecosystem/go-migrate/scylladb"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func scyllaNativeOpen(t *testing.T) cassandraNativeFixture {
	t.Helper()
	addresses, err := testfixture.CassandraAddresses(os.Getenv("GOMIGRATE_TEST_SCYLLA_HOSTS"), os.Getenv("GOMIGRATE_TEST_SCYLLA_DISPOSABLE"))
	if err != nil {
		t.Fatal(err)
	}
	if addresses == nil {
		t.Skip("owned two-node ScyllaDB fixture not configured")
	}
	return nativeCQLFixture(t, addresses)
}

func scyllaNativeWait(t *testing.T, f cassandraNativeFixture) {
	t.Helper()
	testfixture.WaitCQLSchemaAgreement(t, t.Context(), f.nodes, f.hostIDs)
}

func scyllaNativeKeyspace(t *testing.T, f cassandraNativeFixture) (string, map[string]string) {
	t.Helper()
	name := testfixture.ScyllaKeyspace(t, f.nodes, f.hostIDs, "gm_cli_scy_", 2, false, "gomigrate_history", cassandraNativeTable)
	scyllaNativeWait(t, f)
	return name, map[string]string{"GOMIGRATE_DRIVER": "scylladb", "GOMIGRATE_DSN": "scylladb://" + f.addresses[0] + "/" + name, "GOMIGRATE_DIR": "migrations"}
}

func scyllaNativeFiles(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	t.Logf("project=go-migrate owner=%s source=%s; termination=testing cleanup", t.Name(), dir)
	t.Chdir(dir)
	cassandraNativeFiles(t)
}

func scyllaNativeSuccess(t *testing.T, env map[string]string, args ...string) testEnvelope {
	t.Helper()
	e, code := cassandraNativeRun(t, env, args...)
	if code != ExitOK || !e.OK {
		t.Fatalf("native Scylla CLI %s exit=%d error=%+v", args[0], code, e.Error)
	}
	return e
}

func scyllaNativePlan(t *testing.T, e testEnvelope, keyspace string, direction migrate.Direction) cassandraNativePreview {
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

func scyllaNativeMCPProcess(t *testing.T, env map[string]string, grants ...string) *mcp.ClientSession {
	t.Helper()
	t.Logf("project=go-migrate owner=%s resource=SDK stdio operator child for owned Scylla target; termination=close client and wait; no service startup", t.Name())
	return cassandraNativeMCPProcess(t, env, grants...)
}

func TestScyllaNativeCLIWorkflow(t *testing.T) {
	f := scyllaNativeOpen(t)
	scyllaNativeFiles(t)
	keyspace, env := scyllaNativeKeyspace(t, f)
	if e, code := cassandraNativeRun(t, env, "up", "--dry-run"); code != ExitError || e.Error == nil || e.Error.Code != "approval_target_unavailable" {
		t.Fatalf("uninitialized prediction exit=%d error=%+v", code, e.Error)
	}
	for _, node := range f.nodes {
		var name string
		if err := node.Query("SELECT table_name FROM system_schema.tables WHERE keyspace_name=? AND table_name='gomigrate_history'", keyspace).ScanContext(t.Context(), &name); !errors.Is(err, gocql.ErrNotFound) {
			t.Fatal("read-only Scylla preview bootstrapped journal")
		}
	}
	missing := "known-missing-scylla-source"
	scyllaNativeSuccess(t, env, "--dir", missing, "bootstrap")
	scyllaNativeWait(t, f)
	scyllaNativeSuccess(t, env, "lint")
	before := f.journal(t, keyspace, 0)
	up := scyllaNativePlan(t, scyllaNativeSuccess(t, env, "up", "--dry-run"), keyspace, migrate.Up)
	again := scyllaNativePlan(t, scyllaNativeSuccess(t, env, "up", "--dry-run"), keyspace, migrate.Up)
	if up != again || f.journal(t, keyspace, 0) != before {
		t.Fatal("Scylla prediction changed journal or approval")
	}
	f.app(t, keyspace, gocql.UUID{}, false)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	var stdout, stderr bytes.Buffer
	code := Run(ctx, "native-fixture", []string{"--dir", "migrations", "up", "--sql"}, &stdout, &stderr, envFunc(env))
	cancel()
	if code != ExitOK || !strings.Contains(stdout.String(), up.CQL) {
		t.Fatal("Scylla SQL preview lost exact CQL")
	}
	if e, code := cassandraNativeRun(t, env, "up"); code != ExitError || e.Error == nil || f.journal(t, keyspace, 0) != before {
		t.Fatal("Scylla CLI accepted missing approval or changed history")
	}
	scyllaNativeSuccess(t, env, "up", "--expect-plan", up.ID)
	scyllaNativeWait(t, f)
	f.app(t, keyspace, up.TableID, true)
	before = f.journal(t, keyspace, 2)
	status := scyllaNativeSuccess(t, env, "status")
	var state struct {
		Current string
		Dirty   bool
	}
	if json.Unmarshal(status.Data, &state) != nil || state.Current != "1" || state.Dirty {
		t.Fatal("Scylla status differs from committed history")
	}
	scyllaNativeSuccess(t, env, "validate")
	clean := scyllaNativeSuccess(t, env, "--dir", missing, "inspect-claim")
	var claim struct {
		Dirty bool
		Claim *json.RawMessage
	}
	if json.Unmarshal(clean.Data, &claim) != nil || claim.Dirty || claim.Claim != nil {
		t.Fatal("source-free clean inspection invented claim")
	}
	scyllaNativeSuccess(t, env, "--dir", missing, "resume")
	if f.journal(t, keyspace, 2) != before {
		t.Fatal("clean source-free resume changed history")
	}
	if e, code := cassandraNativeRun(t, env, "up", "--expect-plan", up.ID); code != ExitError || e.Error == nil || e.Error.Code != "plan_changed" {
		t.Fatal("Scylla CLI accepted stale Up")
	}
	down := scyllaNativePlan(t, scyllaNativeSuccess(t, env, "down", "--dry-run"), keyspace, migrate.Down)
	scyllaNativeSuccess(t, env, "down", "--expect-plan", down.ID)
	scyllaNativeWait(t, f)
	f.app(t, keyspace, gocql.UUID{}, false)
	f.journal(t, keyspace, 4)
	if e, code := cassandraNativeRun(t, env, "down", "--expect-plan", down.ID); code != ExitError || e.Error == nil || e.Error.Code != "plan_changed" {
		t.Fatal("Scylla CLI accepted stale Down")
	}
	fresh := scyllaNativePlan(t, scyllaNativeSuccess(t, env, "up", "--dry-run"), keyspace, migrate.Up)
	if fresh.ID == up.ID {
		t.Fatal("Scylla CLI Up/Down approval ABA")
	}
}

func TestScyllaNativeMCPOperatorRoundTrip(t *testing.T) {
	f := scyllaNativeOpen(t)
	scyllaNativeFiles(t)
	a, envA := scyllaNativeKeyspace(t, f)
	b, envB := scyllaNativeKeyspace(t, f)
	for _, env := range []map[string]string{envA, envB} {
		scyllaNativeSuccess(t, env, "--dir", "missing-source", "bootstrap")
		scyllaNativeWait(t, f)
	}
	ga, gb := mcpGlobals(envA), mcpGlobals(envB)
	preview := connectMCP(t, ga)
	neoCLINoOperatorTools(t, preview)
	up := scyllaNativePlan(t, scyllaNativeSuccess(t, envA, "up", "--dry-run"), a, migrate.Up)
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
		t.Fatal("unapproved/cross-keyspace MCP changed history")
	}
	f.app(t, a, gocql.UUID{}, false)
	f.app(t, b, gocql.UUID{}, false)
	approved := scyllaNativeMCPProcess(t, envA, "--approve-apply", up.ID)
	cassandraNativeMCPPreview(t, approved, "apply", nil, up)
	if e, failed, _ := nativeCHCall(t, approved, "apply", approvalArgs(up.ID)); failed || !e.OK {
		t.Fatalf("Scylla operator startup apply: %+v", e.Error)
	}
	scyllaNativeWait(t, f)
	f.app(t, a, up.TableID, true)
	f.journal(t, a, 2)
	nativeCHApprovalError(t, approved, "apply", approvalArgs(up.ID), "operator_approval_required")
	nativeCHApprovalError(t, connectMCP(t, ga, newMCPGrant("apply", up.ID, false)), "apply", approvalArgs(up.ID), "plan_changed")
	for _, tool := range []string{"status", "validate"} {
		if e, failed, _ := nativeCHCall(t, preview, tool, nil); failed || !e.OK {
			t.Fatal("Scylla MCP readback failed")
		}
	}
	scyllaNativeSuccess(t, envA, "status")
	bUp := scyllaNativePlan(t, scyllaNativeSuccess(t, envB, "up", "--dry-run"), b, migrate.Up)
	scyllaNativeSuccess(t, envB, "up", "--expect-plan", bUp.ID)
	scyllaNativeWait(t, f)
	f.app(t, b, bUp.TableID, true)
	beforeB = f.journal(t, b, 2)
	down := scyllaNativePlan(t, scyllaNativeSuccess(t, envA, "down", "--dry-run"), a, migrate.Down)
	cassandraNativeMCPPreview(t, preview, "plan", map[string]any{"direction": "down", "steps": 1}, down)
	cassandraNativeMCPPreview(t, preview, "rollback", map[string]any{"steps": 1}, down)
	nativeCHApprovalError(t, preview, "rollback", approvalArgs(down.ID), "operator_approval_required")
	nativeCHApprovalError(t, connectMCP(t, gb, newMCPGrant("rollback", down.ID, false)), "rollback", approvalArgs(down.ID), "plan_changed")
	if f.journal(t, b, 2) != beforeB {
		t.Fatal("cross-keyspace rollback changed matching history")
	}
	f.app(t, b, bUp.TableID, true)
	rollback := scyllaNativeMCPProcess(t, envA, "--approve-rollback", down.ID)
	if e, failed, _ := nativeCHCall(t, rollback, "rollback", approvalArgs(down.ID)); failed || !e.OK {
		t.Fatalf("Scylla operator startup rollback: %+v", e.Error)
	}
	scyllaNativeWait(t, f)
	nativeCHApprovalError(t, rollback, "rollback", approvalArgs(down.ID), "operator_approval_required")
	nativeCHApprovalError(t, connectMCP(t, ga, newMCPGrant("rollback", down.ID, false)), "rollback", approvalArgs(down.ID), "plan_changed")
	f.app(t, a, gocql.UUID{}, false)
	f.journal(t, a, 4)
	f.app(t, b, bUp.TableID, true)
	if f.journal(t, b, 2) != beforeB {
		t.Fatal("authorized Scylla roundtrip touched other target")
	}
}

func TestScyllaNativeCLISourceFreeRecovery(t *testing.T) {
	f := scyllaNativeOpen(t)
	scyllaNativeFiles(t)
	keyspace, env := scyllaNativeKeyspace(t, f)
	scyllaNativeSuccess(t, env, "--dir", "missing-source", "bootstrap")
	scyllaNativeWait(t, f)
	catalog, err := native.ParseCatalog(os.DirFS("migrations"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	var original gocql.UUID
	for i, direction := range []migrate.Direction{migrate.Up, migrate.Down} {
		preview := scyllaNativePlan(t, scyllaNativeSuccess(t, env, direction.String(), "--dry-run"), keyspace, direction)
		if direction == migrate.Up {
			original = preview.TableID
		}
		fault := &testfixture.CQLFault{}
		routes, err := testfixture.NewCQLRoutes(f.addresses, fault)
		if err != nil {
			t.Fatal(err)
		}
		session := testfixture.CQLCluster(t, f.addresses, keyspace, routes)
		runner, err := native.NewRunner(session, keyspace, catalog)
		if err != nil {
			t.Fatal(err)
		}
		fault.Arm(preview.CQL)
		_, err = runner.Execute(ctx, direction, preview.ID)
		select {
		case <-fault.Hit():
		default:
			t.Fatal("real successful DDL response not intercepted for CLI recovery precondition")
		}
		if !errors.Is(err, migrate.ErrDirty) || !errors.Is(err, migrate.ErrCommitOutcomeUnknown) || fault.Count() != 1 {
			t.Fatal("CLI recovery precondition is not one unknown real successful DDL")
		}
		scyllaNativeWait(t, f)
		f.app(t, keyspace, preview.TableID, direction == migrate.Up)
		revision := int64(2*i + 1)
		before := f.journal(t, keyspace, revision)
		inspected := scyllaNativeSuccess(t, env, "--dir", "missing-source", "inspect-claim")
		var data struct {
			Dirty bool
			Claim *struct {
				Token, Version, Direction, Table string
				BeforeID                         string `json:"before_id"`
				ExpectedID                       string `json:"expected_id"`
			}
		}
		if json.Unmarshal(inspected.Data, &data) != nil || !data.Dirty || data.Claim == nil || len(data.Claim.Token) != 32 || data.Claim.Version != "1" || data.Claim.Direction != direction.String() || data.Claim.Table != cassandraNativeTable || f.journal(t, keyspace, revision) != before {
			t.Fatal("source-free CLI inspection lost exact claim or changed history")
		}
		if direction == migrate.Up && data.Claim.ExpectedID != preview.TableID.String() {
			t.Fatal("CLI claim lost exact approved CREATE UUID")
		}
		if direction == migrate.Down && data.Claim.BeforeID != original.String() {
			t.Fatal("CLI claim lost exact original DROP UUID")
		}
		scyllaNativeSuccess(t, env, "--dir", "missing-source", "resume")
		scyllaNativeWait(t, f)
		f.journal(t, keyspace, revision+1)
		f.app(t, keyspace, preview.TableID, direction == migrate.Up)
		clean := scyllaNativeSuccess(t, env, "--dir", "missing-source", "inspect-claim")
		var final struct {
			Dirty bool
			Claim *json.RawMessage
		}
		if json.Unmarshal(clean.Data, &final) != nil || final.Dirty || final.Claim != nil {
			t.Fatal("source-free CLI recovery retained claim")
		}
		if fault.Count() != 1 {
			t.Fatal("original faulted session replayed DDL")
		}
	}
	// A distinct transport loss before the complete QUERY leaves only a claim.
	// Source-free CLI recovery must preserve it while both members prove absence.
	preview := scyllaNativePlan(t, scyllaNativeSuccess(t, env, "up", "--dry-run"), keyspace, migrate.Up)
	fault := &testfixture.CQLFault{}
	routes, err := testfixture.NewCQLRoutes(f.addresses, fault)
	if err != nil {
		t.Fatal(err)
	}
	session := testfixture.CQLCluster(t, f.addresses, keyspace, routes)
	runner, err := native.NewRunner(session, keyspace, catalog)
	if err != nil {
		t.Fatal(err)
	}
	fault.ArmBeforeWrite(preview.CQL)
	_, err = runner.Execute(ctx, migrate.Up, preview.ID)
	select {
	case <-fault.Hit():
	default:
		t.Fatal("claimed-only precondition did not withhold actual QUERY")
	}
	if !errors.Is(err, migrate.ErrDirty) || !errors.Is(err, migrate.ErrCommitOutcomeUnknown) {
		t.Fatal("claimed-only recovery precondition failed")
	}
	scyllaNativeWait(t, f)
	f.app(t, keyspace, gocql.UUID{}, false)
	before := f.journal(t, keyspace, 5)
	if e, code := cassandraNativeRun(t, env, "--dir", "missing-source", "resume"); code != ExitError || e.Error == nil || e.Error.Code != "dirty" {
		t.Fatal("source-free CLI accepted insufficient CREATE evidence")
	}
	if f.journal(t, keyspace, 5) != before || fault.Count() != 1 {
		t.Fatal("refused CLI recovery changed claimed-only state")
	}
	f.app(t, keyspace, gocql.UUID{}, false)
}
