// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cassandra

import (
	"errors"
	"strings"
	"testing"
	"testing/fstest"

	gocql "github.com/apache/cassandra-gocql-driver/v2"
	migrate "github.com/go-gen-ecosystem/go-migrate"
)

func testRunner(t *testing.T, files fstest.MapFS) *Runner {
	t.Helper()
	c, err := ParseCatalog(files)
	if err != nil {
		t.Fatal(err)
	}
	r, err := NewRunner(&gocql.Session{}, "inventory", c)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestExecutionCatalogAcceptsOnlyOwnedTablePairs(t *testing.T) {
	invalid := []fstest.MapFS{
		catalogFixture("DROP TABLE external_data"),
		{"1_x.up.cql": {Data: []byte("CREATE TABLE one(id int PRIMARY KEY)")}, "1_x.down.cql": {Data: []byte("DROP TABLE another")}},
		{"1_x.up.cql": {Data: []byte("CREATE TABLE T(id int PRIMARY KEY)")}, "2_x.up.cql": {Data: []byte("CREATE TABLE t(id text PRIMARY KEY)")}},
	}
	for _, files := range invalid {
		c, err := ParseCatalog(files)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = NewRunner(&gocql.Session{}, "app", c); !errors.Is(err, migrate.ErrInvalidArgument) {
			t.Fatalf("unsafe online catalog accepted: %v", err)
		}
	}
}

func TestPlanBindsExactCQLTargetRevisionSourceAndPhysicalIdentity(t *testing.T) {
	files := catalogFixture("CREATE TABLE Events(id uuid PRIMARY KEY)")
	files["001_events.down.cql"] = &fstest.MapFile{Data: []byte("DROP TABLE events")}
	r := testRunner(t, files)
	state := journalState{Identity: strings.Repeat("a", 32), Revision: 4}
	target := targetSnapshot{Identity: strings.Repeat("b", 64)}
	choice, err := selectMigration(r.catalog, state, migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	preview := func(tgt targetSnapshot, st journalState) prepared {
		t.Helper()
		p, err := r.review(migrate.Up, tgt, st, choice, tableEvidence{})
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	p := preview(target, state)
	if p.plan.ID == "" || p.plan != preview(target, state).plan || p.plan.Source != "001_events.up.cql" || p.newID == "" || !strings.Contains(p.plan.CQL, p.newID) || !strings.Contains(p.plan.CQL, `"inventory"."events"`) {
		t.Fatalf("unstable or incomplete preview: %+v", p.plan)
	}
	variants := []prepared{
		preview(targetSnapshot{Identity: strings.Repeat("c", 64)}, state),
		preview(target, journalState{Identity: state.Identity, Revision: state.Revision + 1}),
		preview(target, journalState{Identity: strings.Repeat("d", 32), Revision: state.Revision}),
	}
	for _, v := range variants {
		if v.plan.ID == p.plan.ID || v.newID == p.newID {
			t.Fatal("approval or physical table ID was reused for a different target or generation")
		}
	}
	// Changing only the Down capability must invalidate the approved Up.
	delete(files, "001_events.down.cql")
	other := testRunner(t, files)
	change, err := other.review(migrate.Up, target, state, choice, tableEvidence{})
	if err != nil || change.plan.ID == p.plan.ID {
		t.Fatalf("changed catalog retained Up approval: %v", err)
	}
	if _, err := r.review(migrate.Up, target, state, choice, tableEvidence{ID: p.newID}); !errors.Is(err, migrate.ErrPlanChanged) {
		t.Fatalf("existing table was adopted: %v", err)
	}
}

func TestSelectVerifiedHistoryAndPhysicalOwnership(t *testing.T) {
	files := catalogFixture("CREATE TABLE events(id uuid PRIMARY KEY)")
	files["001_events.down.cql"] = &fstest.MapFile{Data: []byte("DROP TABLE events")}
	r := testRunner(t, files)
	m := r.catalog.Migrations()[0]
	applied := journalApplied{Version: m.Version, Checksum: m.Checksum}
	state := journalState{Applied: []journalApplied{applied}, Tables: []journalTable{{Name: "events", ID: "24b91a72-f661-4171-90f6-d77d3c680681"}}}
	down, err := selectMigration(r.catalog, state, migrate.Down)
	if err != nil || down.selected.Kind != DropTable || down.beforeID != state.Tables[0].ID {
		t.Fatalf("rollback selected wrong ownership: %+v %v", down, err)
	}
	up, err := selectMigration(r.catalog, state, migrate.Up)
	if err != nil || up.file.Version != "" {
		t.Fatal(up, err)
	}
	for _, tc := range []struct {
		s    journalState
		d    migrate.Direction
		want error
	}{
		{journalState{}, migrate.Down, migrate.ErrNotEnoughApplied},
		{journalState{Applied: []journalApplied{applied}}, migrate.Down, ErrControlState},
		{journalState{Applied: []journalApplied{{Version: m.Version, Checksum: "changed"}}}, migrate.Up, migrate.ErrChecksumMismatch},
		{journalState{Applied: []journalApplied{{Version: "0"}}}, migrate.Up, migrate.ErrMissingMigration},
		{journalState{Applied: []journalApplied{{Version: "2"}}}, migrate.Up, migrate.ErrOutOfOrder},
		{journalState{Claim: &journalClaim{}}, migrate.Up, migrate.ErrDirty},
		{state, migrate.Direction(12), migrate.ErrInvalidArgument},
	} {
		if _, err := selectMigration(r.catalog, tc.s, tc.d); !errors.Is(err, tc.want) {
			t.Fatalf("select error=%v want %v", err, tc.want)
		}
	}
	if err := checkStartingTable(down, tableEvidence{ID: "a-replacement"}); !errors.Is(err, migrate.ErrPlanChanged) {
		t.Fatalf("substituted rollback target: %v", err)
	}
	c := &journalClaim{BeforeID: down.beforeID, Statement: down.selected}
	if !observed(c, tableEvidence{}) || observed(c, tableEvidence{ID: down.beforeID}) {
		t.Fatal("DROP evidence did not distinguish absence from presence")
	}
	c.BeforeID = ""
	if observed(c, tableEvidence{}) {
		t.Fatal("unowned absence confirmed a DROP")
	}
}

func TestRunnerInvalidInputsDoNotDial(t *testing.T) {
	var r *Runner
	if _, err := r.Plan(t.Context(), migrate.Up); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatal(err)
	}
	if _, err := r.Execute(t.Context(), migrate.Up, ""); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatal(err)
	}
	if err := r.Initialize(t.Context()); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatal(err)
	}
	if err := r.Resume(t.Context()); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatal(err)
	}
	if _, err := r.InspectClaim(t.Context()); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatal(err)
	}
	r = testRunner(t, catalogFixture("CREATE TABLE t(k text PRIMARY KEY)"))
	if _, err := r.Plan(t.Context(), migrate.Direction(10)); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatal(err)
	}
}
