// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cockroachdb

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/nativecatalog"
)

func plannerTestCatalog(t *testing.T) *Catalog {
	t.Helper()
	c, err := ParseCatalog(fstest.MapFS{
		"nested/001_first.up.sql":   {Data: []byte("CREATE TABLE first_table (id UUID PRIMARY KEY, label STRING)")},
		"nested/001_first.down.sql": {Data: []byte("DROP TABLE first_table")},
		"002_second.up.sql":         {Data: []byte("CREATE TABLE second_table (id INT8 PRIMARY KEY)")},
		"002_second.down.sql":       {Data: []byte("DROP TABLE second_table")},
	})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func plannerTestState() storedState {
	return storedState{Target: strings.Repeat("a", 64), Epoch: "12345678-1234-4123-8123-123456789abc", Revision: 7}
}

func plannerTestApplied(entry catalogEntry, oid int64) appliedRecord {
	return appliedRecord{Version: entry.metadata.Version, Checksum: entry.metadata.Checksum, Table: entry.up.Table, Object: objectEvidence{OID: oid, Definition: strings.Repeat("b", 64)}}
}

func plannerTestClaim(t *testing.T, entry catalogEntry, s storedState, dir migrate.Direction) claimRecord {
	t.Helper()
	st := entry.up
	if dir == migrate.Down {
		st = entry.down
	}
	sql, err := st.SQL("public")
	if err != nil {
		t.Fatal(err)
	}
	c := claimRecord{Token: strings.Repeat("c", 32), Target: s.Target, Epoch: s.Epoch, Phase: "claimed", Version: entry.metadata.Version, Checksum: entry.metadata.Checksum, Table: entry.up.Table, SQL: sql, Direction: dir}
	if dir == migrate.Down {
		c.Before = s.Payload.Applied[len(s.Payload.Applied)-1].Object
	}
	return c
}

func TestPlannerOneStepEmptyAndIndependentResults(t *testing.T) {
	c, s := plannerTestCatalog(t), plannerTestState()
	entry, err := selectStep(c, s, migrate.Up)
	if err != nil || entry == nil || entry.metadata.Version != "1" {
		t.Fatalf("first selection: %v", err)
	}
	plan, err := buildPlan(entry, s, migrate.Up, "public", objectEvidence{})
	if err != nil || !plannerHex(plan.ID, 64) || plan.Version != "1" || plan.Table != "first_table" || plan.Source != entry.metadata.Source || !strings.HasPrefix(plan.SQL, `CREATE TABLE "public"."first_table"`) {
		t.Fatalf("first plan=%+v %v", plan, err)
	}
	metadata := c.Migrations()
	s.Payload.Applied = []appliedRecord{plannerTestApplied(c.entries[0], 101)}
	before := slices.Clone(s.Payload.Applied)
	entry, err = selectStep(c, s, migrate.Up)
	if err != nil || entry.metadata.Version != "2" {
		t.Fatalf("next selection: %v", err)
	}
	if _, err := buildPlan(entry, s, migrate.Up, "public", objectEvidence{}); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, s.Payload.Applied) || !reflect.DeepEqual(metadata, c.Migrations()) {
		t.Fatal("planning mutated journal or immutable catalog")
	}
	entry, err = selectStep(c, s, migrate.Down)
	if err != nil || entry.metadata.Version != "1" {
		t.Fatalf("last rollback: %v", err)
	}
	down, err := buildPlan(entry, s, migrate.Down, "public", s.Payload.Applied[0].Object)
	if err != nil || down.SQL != `DROP TABLE "public"."first_table"` {
		t.Fatalf("down=%+v %v", down, err)
	}
	plan.SQL = "caller changed its copy"
	if again, err := buildPlan(&c.entries[0], plannerTestState(), migrate.Up, "public", objectEvidence{}); err != nil || again.SQL == plan.SQL {
		t.Fatal("plan aliases mutable caller data")
	}
	empty, _ := ParseCatalog(fstest.MapFS{})
	entry, err = selectStep(empty, plannerTestState(), migrate.Up)
	if err != nil || entry != nil {
		t.Fatalf("empty Up: %v", err)
	}
	noop, err := buildPlan(entry, plannerTestState(), migrate.Up, "public", objectEvidence{})
	if err != nil || noop.Version != "" || noop.SQL != "" || !plannerHex(noop.ID, 64) {
		t.Fatalf("empty plan=%+v %v", noop, err)
	}
	if _, err := selectStep(empty, plannerTestState(), migrate.Down); !errors.Is(err, migrate.ErrNotEnoughApplied) {
		t.Fatal(err)
	}
}

func TestPlannerFingerprintBindsIdentityRevisionHistoryAndPaths(t *testing.T) {
	c, s := plannerTestCatalog(t), plannerTestState()
	s.Payload.Applied = []appliedRecord{plannerTestApplied(c.entries[0], 101)}
	entry := &c.entries[1]
	base, err := buildPlan(entry, s, migrate.Up, "public", objectEvidence{})
	if err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*storedState){
		func(s *storedState) { s.Target = strings.Repeat("d", 64) },
		func(s *storedState) { s.Epoch = "22345678-1234-4123-8123-123456789abc" },
		func(s *storedState) { s.Revision++ },
		func(s *storedState) { s.Payload.Applied[0].Object.OID++ },
		func(s *storedState) { s.Payload.Applied[0].Object.Definition = strings.Repeat("e", 64) },
		func(s *storedState) {
			s.Payload.ResolvedToken = strings.Repeat("f", 32)
			s.Payload.Resolution = "cancelled"
		},
	} {
		other := s
		other.Payload.Applied = slices.Clone(s.Payload.Applied)
		change(&other)
		plan, err := buildPlan(entry, other, migrate.Up, "public", objectEvidence{})
		if err != nil || plan.ID == base.ID {
			t.Fatalf("changed approval identity not bound: %+v %v", plan, err)
		}
	}
	for _, field := range []string{"schema", "description", "path"} {
		other := *entry
		schema := "public"
		switch field {
		case "schema":
			schema = "Other"
		case "description":
			other.metadata.Description = "changed"
		case "path":
			other.metadata.Source = "moved/002_second.up.sql | moved/002_second.down.sql"
		}
		plan, err := buildPlan(&other, s, migrate.Up, schema, objectEvidence{})
		if err != nil || plan.ID == base.ID {
			t.Fatalf("changed %s did not require approval: %v", field, err)
		}
	}
	again, err := buildPlan(entry, s, migrate.Up, "public", objectEvidence{})
	if err != nil || again.ID != base.ID {
		t.Fatal("unchanged plan is nondeterministic")
	}
	// Reapplying the same source after rollback must never revive an old grant.
	initial, err := buildPlan(&c.entries[0], plannerTestState(), migrate.Up, "public", objectEvidence{})
	if err != nil {
		t.Fatal(err)
	}
	rolledBack := plannerTestState()
	rolledBack.Revision += 3
	reapply, err := buildPlan(&c.entries[0], rolledBack, migrate.Up, "public", objectEvidence{})
	if err != nil || reapply.ID == initial.ID {
		t.Fatal("rollback/reapply ABA revived approval")
	}
}

func TestPlannerDropBindsPhysicalObjectAndHistory(t *testing.T) {
	c, s := plannerTestCatalog(t), plannerTestState()
	s.Payload.Applied = []appliedRecord{plannerTestApplied(c.entries[0], 101)}
	for _, actual := range []objectEvidence{{}, {OID: 102, Definition: s.Payload.Applied[0].Object.Definition}, {OID: 101, Definition: strings.Repeat("e", 64)}, {OID: 101}} {
		if _, err := buildPlan(&c.entries[0], s, migrate.Down, "public", actual); !errors.Is(err, migrate.ErrPlanChanged) {
			t.Fatalf("foreign/changed object accepted: %v", err)
		}
	}
	if _, err := buildPlan(&c.entries[1], s, migrate.Up, "public", s.Payload.Applied[0].Object); !errors.Is(err, migrate.ErrPlanChanged) {
		t.Fatal("Up adopted an existing object")
	}
	for _, tc := range []struct {
		name   string
		change func(*storedState)
		want   error
	}{
		{"missing", func(s *storedState) { s.Payload.Applied[0].Version = "0" }, migrate.ErrMissingMigration},
		{"out of order", func(s *storedState) { s.Payload.Applied[0] = plannerTestApplied(c.entries[1], 102) }, migrate.ErrOutOfOrder},
		{"checksum", func(s *storedState) { s.Payload.Applied[0].Checksum = strings.Repeat("f", 64) }, migrate.ErrChecksumMismatch},
		{"table", func(s *storedState) { s.Payload.Applied[0].Table = "wrong" }, ErrControlState},
		{"object", func(s *storedState) { s.Payload.Applied[0].Object = objectEvidence{} }, ErrControlState},
	} {
		t.Run(tc.name, func(t *testing.T) {
			other := s
			other.Payload.Applied = slices.Clone(s.Payload.Applied)
			tc.change(&other)
			if _, err := selectStep(c, other, migrate.Up); !errors.Is(err, tc.want) {
				t.Fatalf("bad history=%v", err)
			}
		})
	}
	copyCatalog := *c
	copyCatalog.entries = slices.Clone(c.entries)
	copyCatalog.entries[0].metadata.Reversible = false
	if _, err := selectStep(&copyCatalog, s, migrate.Down); !errors.Is(err, migrate.ErrIrreversible) {
		t.Fatal(err)
	}
}

func TestPlannerPayloadPhaseAndIdentityValidation(t *testing.T) {
	c, s := plannerTestCatalog(t), plannerTestState()
	up := plannerTestClaim(t, c.entries[0], s, migrate.Up)
	for _, phase := range []string{"claimed", "executed"} {
		claim := up
		claim.Phase = phase
		if phase == "executed" {
			claim.After = objectEvidence{OID: 101, Definition: strings.Repeat("b", 64)}
		}
		payload := journalPayload{Pending: &claim}
		if err := validatePayload(payload); err != nil {
			t.Fatal(err)
		}
		state := s
		state.Payload = payload
		if _, err := selectStep(c, state, migrate.Up); !errors.Is(err, migrate.ErrDirty) {
			t.Fatal(err)
		}
	}
	for _, change := range []func(*claimRecord){
		func(c *claimRecord) { c.Token = "invalid" }, func(c *claimRecord) { c.Phase = "unknown" }, func(c *claimRecord) { c.Target = "" }, func(c *claimRecord) { c.Epoch = "00000000-0000-0000-0000-000000000000" },
		func(c *claimRecord) { c.Direction = migrate.Direction(99) }, func(c *claimRecord) { c.Version = "001" }, func(c *claimRecord) { c.Checksum = strings.Repeat("d", 64) },
		func(c *claimRecord) { c.SQL += "; DROP TABLE other" }, func(c *claimRecord) { c.SQL = strings.Replace(c.SQL, `"public".`, "", 1) },
		func(c *claimRecord) { c.Before = objectEvidence{OID: 101, Definition: strings.Repeat("b", 64)} }, func(c *claimRecord) { c.After = objectEvidence{OID: 101, Definition: strings.Repeat("b", 64)} },
		func(c *claimRecord) { c.Phase = "executed" }, func(c *claimRecord) { c.Table = "other" },
	} {
		claim := up
		change(&claim)
		if err := validatePayload(journalPayload{Pending: &claim}); !errors.Is(err, ErrControlState) {
			t.Fatalf("malformed intent accepted: %v", err)
		}
	}
	s.Payload.Applied = []appliedRecord{plannerTestApplied(c.entries[0], 101)}
	down := plannerTestClaim(t, c.entries[0], s, migrate.Down)
	for _, phase := range []string{"claimed", "executed"} {
		claim := down
		claim.Phase = phase
		payload := s.Payload
		payload.Pending = &claim
		if err := validatePayload(payload); err != nil {
			t.Fatal(err)
		}
	}
	for _, change := range []func(*claimRecord){func(c *claimRecord) { c.Before.OID++ }, func(c *claimRecord) { c.Version = "2" }, func(c *claimRecord) { c.After = c.Before }} {
		claim := down
		change(&claim)
		payload := s.Payload
		payload.Pending = &claim
		if err := validatePayload(payload); !errors.Is(err, ErrControlState) {
			t.Fatalf("DROP intent detached from stack: %v", err)
		}
	}
	state := s
	state.Payload.Pending = &down
	state.Target = strings.Repeat("e", 64)
	if err := validateStoredState(state); !errors.Is(err, ErrControlState) {
		t.Fatal("copied claim accepted on another physical target")
	}
}

func TestPlannerPayloadCorruptionQuotaAndReceipts(t *testing.T) {
	c, s := plannerTestCatalog(t), plannerTestState()
	row := plannerTestApplied(c.entries[0], 101)
	for _, rows := range [][]appliedRecord{{row, row}, {row, plannerTestApplied(c.entries[1], 101)}, {plannerTestApplied(c.entries[1], 102), row}} {
		if err := validatePayload(journalPayload{Applied: rows}); !errors.Is(err, ErrControlState) {
			t.Fatal("duplicate/unsorted journal accepted")
		}
	}
	for _, change := range []func(*appliedRecord){func(r *appliedRecord) { r.Version = "01" }, func(r *appliedRecord) { r.Object.OID = -1 }, func(r *appliedRecord) { r.Object.Definition = "bad" }, func(r *appliedRecord) { r.Table = "gomigrate_control" }, func(r *appliedRecord) { r.Checksum = strings.Repeat("A", 64) }} {
		bad := row
		change(&bad)
		if err := validatePayload(journalPayload{Applied: []appliedRecord{bad}}); !errors.Is(err, ErrControlState) {
			t.Fatal("corrupt applied record accepted")
		}
	}
	for _, payload := range []journalPayload{{ResolvedToken: strings.Repeat("d", 32)}, {Resolution: "resumed"}, {ResolvedToken: strings.Repeat("d", 32), Resolution: "unknown"}} {
		if err := validatePayload(payload); !errors.Is(err, ErrControlState) {
			t.Fatal("malformed resolution receipt accepted")
		}
	}
	claim := plannerTestClaim(t, c.entries[0], s, migrate.Up)
	if err := validatePayload(journalPayload{ResolvedToken: claim.Token, Resolution: "cancelled", Pending: &claim}); !errors.Is(err, ErrControlState) {
		t.Fatal("resolved token reused by a pending claim")
	}
	if err := validatePayload(journalPayload{ResolvedToken: strings.Repeat("d", 32), Resolution: "resumed", Pending: &claim}); err != nil {
		t.Fatal(err)
	}
	rows := make([]appliedRecord, plannerMaxApplied, plannerMaxApplied+1)
	for i := range rows {
		rows[i] = appliedRecord{Version: fmt.Sprint(i + 1), Checksum: strings.Repeat("a", 64), Table: fmt.Sprintf("table_%d", i), Object: objectEvidence{OID: int64(i + 1), Definition: strings.Repeat("b", 64)}}
	}
	if err := validatePayload(journalPayload{Applied: rows}); err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(journalPayload{Applied: rows})
	if err != nil || len(encoded) >= maxJournalBytes || 512*plannerMaxApplied+2*nativecatalog.MaxFileBytes+4096 >= maxJournalBytes {
		t.Fatal("structural quota no longer reserves enough terminal payload space")
	}
	if err := validatePayload(journalPayload{Applied: append(rows, row)}); !errors.Is(err, ErrControlState) {
		t.Fatal("journal row quota not enforced")
	}
	s.Payload.Applied = rows
	if _, err := buildPlan(&c.entries[1], s, migrate.Up, "public", objectEvidence{}); !errors.Is(err, ErrControlState) {
		t.Fatal("new approval exceeded journal quota")
	}
}

func TestPlannerRejectsInvalidIdentityAndPreservesRecoveryClassification(t *testing.T) {
	c, s := plannerTestCatalog(t), plannerTestState()
	for _, change := range []func(*storedState){
		func(s *storedState) { s.Target = "invalid" },
		func(s *storedState) { s.Epoch = strings.Repeat("0", 32) },
		func(s *storedState) { s.Epoch = "00000000-0000-0000-0000-000000000000" },
		func(s *storedState) { s.Revision = -1 },
	} {
		other := s
		change(&other)
		if _, err := selectStep(c, other, migrate.Up); !errors.Is(err, ErrControlState) {
			t.Fatal("invalid target identity accepted")
		}
		if _, err := buildPlan(&c.entries[0], other, migrate.Up, "public", objectEvidence{}); !errors.Is(err, ErrControlState) {
			t.Fatal("invalid identity approved")
		}
	}
	if _, err := selectStep(c, s, migrate.Direction(99)); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatal(err)
	}
	if _, err := selectStep(nil, s, migrate.Up); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatal(err)
	}
	if _, err := buildPlan(&c.entries[0], s, migrate.Up, "", objectEvidence{}); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatal(err)
	}
	err := errors.Join(pendingClaimError{}, migrate.ErrCommitOutcomeUnknown, ErrControlState)
	if !errors.Is(err, migrate.ErrDirty) || !errors.Is(err, migrate.ErrCommitOutcomeUnknown) || !errors.Is(err, ErrControlState) || strings.Contains(strings.ToLower(err.Error()), "repair") || strings.Contains(strings.ToLower(err.Error()), "mark") {
		t.Fatalf("native recovery classification/guidance lost: %v", err)
	}
}
