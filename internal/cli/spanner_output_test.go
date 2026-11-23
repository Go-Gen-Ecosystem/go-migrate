// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/config"
	"github.com/go-gen-ecosystem/go-migrate/spanner"
)

func TestSpannerPlanShowsOwnershipBeforeExactDDL(t *testing.T) {
	for _, tc := range []struct {
		mode         spanner.OwnershipMode
		warning, sql string
	}{
		{spanner.Marked, "Review the named ownership CHECK.", "CREATE TABLE Albums (Id INT64, CONSTRAINT gm_example CHECK (Id IS NULL OR Id IS NOT NULL)) PRIMARY KEY (Id)"},
		{spanner.PreserveDDL, "Automatic rollback is disabled for this installation.", "-- source; comment\ncreate table Albums (Id int64) primary key (Id)"},
	} {
		plan := singleSchemaPlan("reviewed", migrate.Up, migrationJSON{Version: "1", Source: "1_albums.up.sql"}, tc.sql)
		plan.OwnershipMode, plan.Warning = string(tc.mode), tc.warning
		var output bytes.Buffer
		p := printer{w: &output, command: "up"}
		p.planData(plan, config.SpannerDriver)
		rendered := output.String()
		if p.err != nil || !strings.Contains(rendered, plan.OwnershipMode) || !strings.Contains(rendered, plan.Warning) ||
			!strings.Contains(rendered, tc.sql+"\n") || strings.Index(rendered, plan.Warning) > strings.Index(rendered, tc.sql) ||
			strings.Contains(rendered, tc.sql+";") {
			t.Fatalf("unsafe or incomplete plan display: %q, %v", rendered, p.err)
		}
		output.Reset()
		p.json = true
		p.planData(plan, config.SpannerDriver)
		var response struct{ Data planJSON }
		if err := json.Unmarshal(output.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		got := response.Data
		if got.OwnershipMode != plan.OwnershipMode || got.Warning != plan.Warning || got.PlanID != plan.PlanID ||
			len(got.Migrations) != 1 || !slices.Equal(got.Migrations[0].Statements, []string{tc.sql}) {
			t.Fatalf("incomplete JSON plan: %+v", got)
		}
	}
	var output bytes.Buffer
	p := printer{w: &output, json: true}
	p.planData(singleSchemaPlan("noop", migrate.Up, migrationJSON{}, ""), config.SpannerDriver)
	if strings.Contains(output.String(), "\"ownership_mode\"") || strings.Contains(output.String(), "\"warning\"") {
		t.Fatal("empty plan advertises schema changes")
	}
}

func TestSpannerErrorsRetainOutcomeAndEvidence(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want []string
	}{
		{spanner.ErrTableEvidence, []string{"spanner_schema_unverified"}},
		{spanner.ErrControlState, []string{"spanner_control_state"}},
		{errors.Join(migrate.ErrPlanChanged, spanner.ErrTableEvidence), []string{"plan_changed", "spanner_schema_unverified"}},
		{errors.Join(migrate.ErrDirty, spanner.ErrOperationUnverified), []string{"dirty", "spanner_operation_unverified"}},
		{errors.Join(migrate.ErrCommitOutcomeUnknown, migrate.ErrDirty, spanner.ErrBackend), []string{"commit_outcome_unknown", "dirty", "spanner_service_unavailable"}},
	} {
		got := errorCodes(tc.err)
		for _, code := range tc.want {
			if !slices.Contains(got, code) {
				t.Errorf("%v: missing code %q in %v", tc.err, code, got)
			}
		}
		if got[0] != tc.want[0] {
			t.Errorf("%v: primary code %q, want %q", tc.err, got[0], tc.want[0])
		}
	}
}

func TestSpannerStatusShowsRollbackPolicyForEachVersion(t *testing.T) {
	allowed, blocked := true, false
	data := statusJSON{Migrations: []migrationJSON{
		{Version: "1", State: "applied", Source: "1_albums.up.sql", AutomaticRollback: &blocked},
		{Version: "2", State: "pending", Source: "2_tracks.up.sql", AutomaticRollback: &allowed},
	}}
	var out bytes.Buffer
	p := printer{w: &out}
	p.statusData(data)
	lines := strings.Split(out.String(), "\n")
	if len(lines) < 3 || !strings.Contains(lines[0], "AUTOMATIC ROLLBACK") ||
		!strings.HasSuffix(lines[1], "false") || !strings.HasSuffix(lines[2], "true") {
		t.Fatal(out.String())
	}
	out.Reset()
	p.json = true
	p.statusData(data)
	if !strings.Contains(out.String(), `"automatic_rollback": false`) || !strings.Contains(out.String(), `"automatic_rollback": true`) {
		t.Fatal(out.String())
	}
}
