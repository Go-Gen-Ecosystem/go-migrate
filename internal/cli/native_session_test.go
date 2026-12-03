// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/cassandra"
	"github.com/go-gen-ecosystem/go-migrate/clickhouse"
	"github.com/go-gen-ecosystem/go-migrate/internal/config"
	"github.com/go-gen-ecosystem/go-migrate/scylladb"
)

func TestNativeSessionsSharePreviewSelectorsAndApprovedExecution(t *testing.T) {
	for _, dialect := range []string{config.MongoDBDriver, config.ClickHouseDriver, config.CockroachDBDriver, config.YugabyteDBDriver, config.CrateDBDriver, config.FirebirdDriver, config.SpannerDriver} {
		t.Run(dialect, func(t *testing.T) {
			fake := &nativeSessionFixture{}
			s := &session{native: fake, dialect: dialect}
			if _, err := planUp(t.Context(), s, "2"); err != nil || fake.request != (nativeRequest{Direction: migrate.Up, Target: "2"}) {
				t.Fatalf("Up selector = %+v, %v", fake.request, err)
			}
			if _, err := planDown(t.Context(), s, migrate.DownTarget{Steps: 2}); err != nil || fake.request != (nativeRequest{Direction: migrate.Down, Steps: 2}) {
				t.Fatalf("Down selector = %+v, %v", fake.request, err)
			}
			before := fake.planned
			if _, err := planDown(t.Context(), s, migrate.DownTarget{Tag: "release"}); !errors.Is(err, migrate.ErrInvalidArgument) || fake.planned != before {
				t.Fatalf("native tag reached backend: %v", err)
			}
			request := nativeRequest{Direction: migrate.Up}
			preview, err := nativePreviewOrRun(t.Context(), s, request, false, "")
			if !errors.Is(err, errConfirmationRequired) || preview.(planJSON).PlanID != "approved" || fake.executed != 0 {
				t.Fatalf("preview = %+v, %v", preview, err)
			}
			before = fake.planned
			result, err := nativePreviewOrRun(t.Context(), s, request, true, "approved")
			if err != nil || result == nil || fake.executed != 1 || fake.expected != "approved" || fake.planned != before {
				t.Fatalf("approved execution replanned or changed approval: %+v %v %+v", result, err, fake)
			}
		})
	}
}

func TestNativeCLISQLPreviewAndRequiredApproval(t *testing.T) {
	for _, dialect := range []string{config.MongoDBDriver, config.ClickHouseDriver, config.CockroachDBDriver, config.YugabyteDBDriver, config.CrateDBDriver, config.FirebirdDriver, config.SpannerDriver} {
		t.Run(dialect, func(t *testing.T) {
			fake := &nativeSessionFixture{}
			s := &session{native: fake, dialect: dialect}
			var output bytes.Buffer
			printer := &printer{w: &output}
			err := runNativeCommand(t.Context(), printer, s, nativeRequest{Direction: migrate.Up}, false, true, "")
			if dialect == config.MongoDBDriver {
				if !errors.Is(err, migrate.ErrInvalidArgument) || fake.planned != 0 {
					t.Fatalf("MongoDB SQL preview accepted: %v", err)
				}
			} else if err != nil || !strings.Contains(output.String(), "CREATE TABLE app.items") || fake.executed != 0 {
				t.Fatalf("exact ClickHouse SQL preview = %s, %v", &output, err)
			}
			if err := runNativeCommand(t.Context(), printer, s, nativeRequest{Direction: migrate.Up}, false, false, ""); !errors.Is(err, migrate.ErrInvalidArgument) || fake.executed != 0 {
				t.Fatalf("execution without reviewed ID reached backend: %v", err)
			}
		})
	}
}

func TestNativeMCPGrantConsumedBeforeOpeningBackend(t *testing.T) {
	for _, dialect := range []string{config.MongoDBDriver, config.ClickHouseDriver, config.Neo4jDriver, config.CassandraDriver, config.ScyllaDBDriver, config.CockroachDBDriver, config.YugabyteDBDriver, config.CrateDBDriver, config.FirebirdDriver, config.SpannerDriver} {
		t.Run(dialect, func(t *testing.T) {
			g := mcpGlobals(map[string]string{config.EnvDriver: dialect, config.EnvDSN: "invalid-private-connection"})
			id := strings.Repeat("a", 64)
			ungranted := connectMCP(t, g)
			for _, action := range []string{"apply", "rollback"} {
				env, failed := call(t, ungranted, action, map[string]any{"confirm": true, "plan_id": id})
				if !failed || env.Error == nil || env.Error.Code != "operator_approval_required" {
					t.Fatalf("ungranted %s reached config/backend: %+v", action, env)
				}
			}
			grant := newMCPGrant("apply", id, false)
			approved := connectMCP(t, g, grant)
			env, failed := call(t, approved, "apply", map[string]any{"confirm": true, "plan_id": id})
			if !failed || env.Error == nil || env.Error.Code == "operator_approval_required" || !grant.used.Load() {
				t.Fatalf("approved attempt did not spend grant before failed open: %+v", env)
			}
			env, failed = call(t, approved, "apply", map[string]any{"confirm": true, "plan_id": id})
			if !failed || env.Error == nil || env.Error.Code != "operator_approval_required" {
				t.Fatalf("failed attempt's grant was reusable: %+v", env)
			}
			listed, err := approved.ListTools(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			for _, tool := range listed.Tools {
				if nativeControlOperation(tool.Name) {
					t.Fatalf("operator-only method exposed to agent: %s", tool.Name)
				}
			}
		})
	}
}

func TestNativeUncertainOutcomesOmitAppliedResults(t *testing.T) {
	for _, cause := range []error{migrate.ErrCommitOutcomeUnknown, migrate.ErrDirty, clickhouse.ErrJournalWriteUnknown} {
		result := nativeRunData(runJSON{Direction: "up", Applied: []migrationJSON{}}, cause)
		_, envelope, _ := respond("apply", result, nativeGrantError(cause))
		encoded, err := json.Marshal(envelope)
		if err != nil || result != nil {
			t.Fatalf("uncertain outcome claimed an applied result: %s, %v", encoded, err)
		}
		assertNoAppliedData(t, encoded)
	}
	if got := nativeGrantError(migrate.ErrApprovalTarget); !errors.Is(got, migrate.ErrPlanChanged) {
		t.Fatalf("lost approved target not invalidated: %v", got)
	}
	for _, cancellation := range []error{context.Canceled, context.DeadlineExceeded} {
		err := nativeGrantError(errors.Join(migrate.ErrApprovalTarget, cancellation))
		if !errors.Is(err, cancellation) || errors.Is(err, migrate.ErrPlanChanged) {
			t.Fatalf("canceled target read changed classification: %v", err)
		}
	}
}

func TestNativeUncertainExecutionCodesSurviveBackendDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		name  string
		err   error
		codes []string
	}{
		{"metadata failure after claim", errors.Join(migrate.ErrDirty, clickhouse.ErrRead), []string{"dirty", "clickhouse_metadata_unavailable"}},
		{"topology failure after claim", errors.Join(migrate.ErrDirty, clickhouse.ErrTopology), []string{"dirty", "clickhouse_topology_unavailable"}},
		{"uncertain journal and read", errors.Join(migrate.ErrDirty, clickhouse.ErrJournalWriteUnknown, clickhouse.ErrRead), []string{"dirty", "clickhouse_journal_write_unknown", "clickhouse_metadata_unavailable"}},
		{"uncertain journal alone", clickhouse.ErrJournalWriteUnknown, []string{"clickhouse_journal_write_unknown"}},
		{"Cassandra ongoing claim", errors.Join(migrate.ErrDirty, cassandra.ErrEvidence), []string{"dirty", "cassandra_schema_unverified"}},
		{"Cassandra uncertain dispatch", errors.Join(migrate.ErrCommitOutcomeUnknown, migrate.ErrDirty, cassandra.ErrTopology), []string{"commit_outcome_unknown", "dirty", "cassandra_topology_unavailable"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := nativeRunData(runJSON{Direction: "up", Applied: []migrationJSON{}}, tc.err)
			cli := errEnvelope("up", withData(tc.err, data))
			_, agent, err := respond("apply", data, nativeGrantError(tc.err))
			if err != nil {
				t.Fatal(err)
			}
			for _, result := range []envelope{cli, agent} {
				if result.OK || result.Data != nil || result.Error == nil || result.Error.Code != tc.codes[0] || !slices.Equal(result.Error.Codes, tc.codes) {
					t.Fatalf("recovery outcome hidden: %+v", result)
				}
				serialized, err := json.Marshal(result)
				if err != nil {
					t.Fatalf("uncertain outcome serialized definitive effects: %s, %v", serialized, err)
				}
				assertNoAppliedData(t, serialized)
			}
		})
	}
	for _, tc := range []struct {
		err   error
		codes []string
	}{
		{clickhouse.ErrRead, []string{"clickhouse_metadata_unavailable"}},
		{clickhouse.ErrTopology, []string{"clickhouse_topology_unavailable"}},
		{cassandra.ErrTopology, []string{"cassandra_topology_unavailable"}},
		{scylladb.ErrTopology, []string{"scylladb_topology_unavailable"}},
		{config.ErrScyllaDBConfig, []string{"invalid_argument"}},
		{errors.Join(migrate.ErrDirty, scylladb.ErrEvidence), []string{"dirty", "scylladb_schema_unverified"}},
		{errors.Join(migrate.ErrPlanChanged, migrate.ErrApprovalTarget, scylladb.ErrControlState), []string{"plan_changed", "approval_target_unavailable", "scylladb_control_state"}},
		{config.ErrCassandraConfig, []string{"invalid_argument"}},
		{errors.Join(migrate.ErrPlanChanged, migrate.ErrApprovalTarget, cassandra.ErrControlState, cassandra.ErrEvidence), []string{"plan_changed", "approval_target_unavailable", "cassandra_control_state", "cassandra_schema_unverified"}},
		{errors.Join(migrate.ErrDirty, errLintBlocked), []string{"lint_blocked"}},
		{errors.Join(migrate.ErrDirty, migrate.ErrInvalidArgument), []string{"dirty", "invalid_argument"}},
		{migrate.ErrCommitOutcomeUnknown, []string{"commit_outcome_unknown"}},
	} {
		if codes := errorCodes(tc.err); !slices.Equal(codes, tc.codes) {
			t.Fatalf("existing outcome classification changed: %v => %v, want %v", tc.err, codes, tc.codes)
		}
	}
}

func assertNoAppliedData(t *testing.T, encoded []byte) {
	t.Helper()
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &envelope); err != nil {
		t.Fatal(err)
	}
	if data, exists := envelope["data"]; exists && string(data) != "null" {
		var result map[string]json.RawMessage
		if err := json.Unmarshal(data, &result); err != nil {
			t.Fatal(err)
		}
		if _, exists := result["applied"]; exists {
			t.Fatalf("uncertain outcome included data.applied: %s", data)
		}
	}
}

type nativeSessionFixture struct {
	request           nativeRequest
	expected          string
	planned, executed int
}

func (f *nativeSessionFixture) plan(_ context.Context, request nativeRequest) (planJSON, error) {
	f.request, f.planned = request, f.planned+1
	return planJSON{PlanID: "approved", Direction: request.Direction.String(), DryRun: true,
		Migrations: []migrationJSON{{Version: "1", Statements: []string{"CREATE TABLE app.items ON CLUSTER app_cluster (id UInt64) ENGINE=MergeTree ORDER BY id"}}}}, nil
}
func (f *nativeSessionFixture) run(_ context.Context, request nativeRequest, expected string) (runJSON, error) {
	f.request, f.expected, f.executed = request, expected, f.executed+1
	return runJSON{Direction: request.Direction.String(), Applied: []migrationJSON{{Version: "1"}}}, nil
}
func (*nativeSessionFixture) status(context.Context) (statusJSON, error) { return statusJSON{}, nil }
func (*nativeSessionFixture) validate(context.Context) error             { return nil }
func (*nativeSessionFixture) bootstrap(context.Context) error            { return nil }
func (*nativeSessionFixture) close() error                               { return nil }

var _ nativeSession = (*nativeSessionFixture)(nil)
