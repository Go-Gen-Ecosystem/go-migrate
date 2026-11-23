// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package mongodb

import (
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	migrate "github.com/go-gen-ecosystem/go-migrate"
)

func plannerCatalog(t *testing.T) (*Catalog, fstest.MapFS) {
	t.Helper()
	fsys := fstest.MapFS{
		"001_first.up.json":         {Data: []byte(`[{"insert":"items","documents":[{"_id":1}]}]`)},
		"001_first.down.json":       {Data: []byte(`[{"delete":"items","deletes":[{"q":{"_id":1},"limit":1}]}]`)},
		"nested/2_second.up.json":   {Data: []byte(`[{"insert":"items","documents":[{"_id":2}]}]`)},
		"nested/2_second.down.json": {Data: []byte(`[{"delete":"items","deletes":[{"q":{"_id":2},"limit":1}]}]`)},
		"10_last.up.json":           {Data: []byte(`[{"insert":"items","documents":[{"_id":10}]}]`)},
		"10_last.down.json":         {Data: []byte(`[{"delete":"items","deletes":[{"q":{"_id":10},"limit":1}]},{"delete":"items","deletes":[{"q":{"_id":11},"limit":1}]}]`)},
	}
	c, err := OpenCatalog(fsys)
	if err != nil {
		t.Fatal(err)
	}
	return c, fsys
}

func plannerHistory(c *Catalog, count int) []historyRow {
	rows := make([]historyRow, count)
	for i, migration := range c.Migrations()[:count] {
		rows[i] = historyRow{Version: migration.Version, Checksum: migration.Checksum, Rank: int64(i + 1)}
	}
	return rows
}

func checkedPlan(t *testing.T, c *Catalog, rows []historyRow, req Request) Plan {
	t.Helper()
	plan, err := makePlan(c, "replica-set-id", "application", "control-object-id", 12, rows, req)
	if err != nil {
		t.Fatal(err)
	}
	return plan
}

func TestNativePlannerTargetsAndOrdering(t *testing.T) {
	c, _ := plannerCatalog(t)
	for _, tc := range []struct {
		name  string
		count int
		req   Request
		want  []string
	}{
		{name: "up all", req: Request{Direction: migrate.Up}, want: []string{"1", "2", "10"}},
		{name: "up target canonical", req: Request{Direction: migrate.Up, Target: "0002.0"}, want: []string{"1", "2"}},
		{name: "pending suffix", count: 1, req: Request{Direction: migrate.Up}, want: []string{"2", "10"}},
		{name: "up behind current no-op", count: 2, req: Request{Direction: migrate.Up, Target: "1"}, want: []string{}},
		{name: "down default", count: 3, req: Request{Direction: migrate.Down}, want: []string{"10"}},
		{name: "down steps", count: 3, req: Request{Direction: migrate.Down, Steps: 2}, want: []string{"10", "2"}},
		{name: "down above target", count: 3, req: Request{Direction: migrate.Down, Target: "1"}, want: []string{"10", "2"}},
		{name: "down above zero", count: 3, req: Request{Direction: migrate.Down, Target: "000.0"}, want: []string{"10", "2", "1"}},
		{name: "down target current no-op", count: 3, req: Request{Direction: migrate.Down, Target: "10"}, want: []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan := checkedPlan(t, c, plannerHistory(c, tc.count), tc.req)
			got := make([]string, len(plan.Migrations))
			for i, migration := range plan.Migrations {
				got[i] = migration.Version
			}
			if !reflect.DeepEqual(got, tc.want) || plan.Direction != tc.req.Direction || len(plan.ID) != 64 {
				t.Fatalf("plan=%+v versions=%v, want %v", plan, got, tc.want)
			}
		})
	}
	rows := plannerHistory(c, 3)
	rows[0].Rank, rows[1].Rank, rows[2].Rank = 3, 8, 12
	slices.Reverse(rows)
	original := slices.Clone(rows)
	plan := checkedPlan(t, c, rows, Request{Direction: migrate.Down, Steps: 2})
	if !reflect.DeepEqual(rows, original) || plan.Migrations[0].Version != "10" || plan.Migrations[1].Version != "2" {
		t.Fatalf("history was mutated or ordered by input: rows=%v plan=%+v", rows, plan)
	}
	ordered := slices.Clone(rows)
	slices.Reverse(ordered)
	if other := checkedPlan(t, c, ordered, Request{Direction: migrate.Down, Steps: 2}); other.ID != plan.ID {
		t.Fatal("history query order changed plan identity")
	}
}

func TestNativePlannerFingerprintsTargetStateAndSelector(t *testing.T) {
	c, _ := plannerCatalog(t)
	rows := plannerHistory(c, 3)
	req := Request{Direction: migrate.Down}
	base := checkedPlan(t, c, rows, req)
	for _, tc := range []struct {
		name, deployment, database, target string
		revision                           int64
		rows                               []historyRow
	}{
		{name: "deployment", deployment: "another-replica", database: "application", target: "control-object-id", revision: 12, rows: rows},
		{name: "database", deployment: "replica-set-id", database: "another-db", target: "control-object-id", revision: 12, rows: rows},
		{name: "control identity", deployment: "replica-set-id", database: "application", target: "new-control-object", revision: 12, rows: rows},
		{name: "revision", deployment: "replica-set-id", database: "application", target: "control-object-id", revision: 13, rows: rows},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan, err := makePlan(c, tc.deployment, tc.database, tc.target, tc.revision, tc.rows, req)
			if err != nil || plan.ID == base.ID {
				t.Fatalf("unbound target state plan=%+v err=%v", plan, err)
			}
		})
	}
	changedRanks := slices.Clone(rows)
	changedRanks[2].Rank = 9
	if checkedPlan(t, c, changedRanks, req).ID == base.ID {
		t.Fatal("active rank change did not alter identity")
	}
	if checkedPlan(t, c, rows, Request{Direction: migrate.Down, Steps: 1}).ID != base.ID {
		t.Fatal("default one-step selector was not canonical")
	}
	if checkedPlan(t, c, rows, Request{Direction: migrate.Down, Target: "2"}).ID == base.ID {
		t.Fatal("target and step selectors shared an identity")
	}
	if checkedPlan(t, c, nil, Request{Direction: migrate.Up, Target: "0002.0"}).ID != checkedPlan(t, c, nil, Request{Direction: migrate.Up, Target: "2"}).ID {
		t.Fatal("canonical-equivalent target changed identity")
	}
	if checkedPlan(t, c, nil, Request{Direction: migrate.Up}).ID == checkedPlan(t, c, nil, Request{Direction: migrate.Up, Target: "10"}).ID {
		t.Fatal("all-pending selector was not bound")
	}
	// Both select no commands; active history must still distinguish them.
	if checkedPlan(t, c, rows[:1], Request{Direction: migrate.Up, Target: "1"}).ID == checkedPlan(t, c, rows[:2], Request{Direction: migrate.Up, Target: "1"}).ID {
		t.Fatal("different active histories shared an empty plan identity")
	}
}

func TestNativePlannerBindsActualDownCommandsAndCopiesMetadata(t *testing.T) {
	c, fsys := plannerCatalog(t)
	rows := plannerHistory(c, 3)
	base := checkedPlan(t, c, rows, Request{Direction: migrate.Down})
	fsys["10_last.down.json"] = &fstest.MapFile{Data: []byte(`[{"delete":"items","deletes":[{"q":{"_id":11},"limit":1}]},{"delete":"items","deletes":[{"q":{"_id":10},"limit":1}]}]`)}
	edited, err := OpenCatalog(fsys)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(c.Migrations(), edited.Migrations()) {
		t.Fatal("Down-only edit changed the Up checksum/display catalog")
	}
	if checkedPlan(t, edited, rows, Request{Direction: migrate.Down}).ID == base.ID {
		t.Fatal("Down command order was not bound")
	}
	if checkedPlan(t, edited, nil, Request{Direction: migrate.Up}).ID != checkedPlan(t, c, nil, Request{Direction: migrate.Up}).ID {
		t.Fatal("unselected Down bytes changed Up approval")
	}
	base.Migrations[0].Version = "999"
	base.Migrations[0].Checksum = "modified display copy"
	commands, err := c.Commands("10", migrate.Down)
	if err != nil {
		t.Fatal(err)
	}
	commands[0][4] = 'x'
	if current := checkedPlan(t, c, rows, Request{Direction: migrate.Down}); current.Migrations[0].Version != "10" || current.ID != base.ID {
		t.Fatal("returned metadata/command mutation changed immutable catalog")
	}
}

func TestNativePlannerRejectsUnsafeHistoryAndRequests(t *testing.T) {
	c, _ := plannerCatalog(t)
	good := plannerHistory(c, 3)
	for _, tc := range []struct {
		name string
		rows []historyRow
		req  Request
		want error
	}{
		{name: "invalid direction", req: Request{Direction: migrate.Direction(9)}, want: migrate.ErrInvalidArgument},
		{name: "up steps", req: Request{Steps: 1}, want: migrate.ErrInvalidArgument},
		{name: "negative steps", req: Request{Direction: migrate.Down, Steps: -1}, want: migrate.ErrInvalidArgument},
		{name: "conflicting selector", req: Request{Direction: migrate.Down, Target: "1", Steps: 1}, want: migrate.ErrInvalidArgument},
		{name: "invalid target", req: Request{Target: "latest"}, want: migrate.ErrInvalidVersion},
		{name: "missing target", req: Request{Target: "3"}, want: migrate.ErrVersionNotFound},
		{name: "empty rollback", req: Request{Direction: migrate.Down}, want: migrate.ErrNotEnoughApplied},
		{name: "too many steps", rows: good[:1], req: Request{Direction: migrate.Down, Steps: 2}, want: migrate.ErrNotEnoughApplied},
		{name: "duplicate version", rows: []historyRow{good[0], {Version: "1", Checksum: good[0].Checksum, Rank: 2}}, want: migrate.ErrInvalidArgument},
		{name: "duplicate rank", rows: []historyRow{good[0], {Version: "2", Checksum: good[1].Checksum, Rank: 1}}, want: migrate.ErrInvalidArgument},
		{name: "zero rank", rows: []historyRow{{Version: "1", Checksum: good[0].Checksum}}, want: migrate.ErrInvalidArgument},
		{name: "negative rank", rows: []historyRow{{Version: "1", Checksum: good[0].Checksum, Rank: -1}}, want: migrate.ErrInvalidArgument},
		{name: "invalid version", rows: []historyRow{{Version: "secret-invalid-version", Checksum: good[0].Checksum, Rank: 1}}, want: migrate.ErrInvalidArgument},
		{name: "noncanonical version", rows: []historyRow{{Version: "001", Checksum: good[0].Checksum, Rank: 1}}, want: migrate.ErrInvalidArgument},
		{name: "invalid checksum", rows: []historyRow{{Version: "1", Checksum: "secret-invalid-checksum", Rank: 1}}, want: migrate.ErrInvalidArgument},
		{name: "drift", rows: []historyRow{{Version: "1", Checksum: strings.Repeat("a", 64), Rank: 1}}, want: migrate.ErrChecksumMismatch},
		{name: "missing migration", rows: []historyRow{{Version: "99", Checksum: strings.Repeat("a", 64), Rank: 1}}, want: migrate.ErrMissingMigration},
		{name: "missing earlier version", rows: []historyRow{good[1]}, want: migrate.ErrOutOfOrder},
		{name: "missing middle version", rows: []historyRow{good[0], good[2]}, want: migrate.ErrOutOfOrder},
		{name: "application order differs", rows: []historyRow{{Version: "1", Checksum: good[0].Checksum, Rank: 2}, {Version: "2", Checksum: good[1].Checksum, Rank: 1}}, want: migrate.ErrOutOfOrder},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := makePlan(c, "deployment", "db", "control", 12, tc.rows, tc.req)
			if !errors.Is(err, tc.want) || strings.Contains(err.Error(), "secret-invalid") {
				t.Fatalf("error=%v, want %v", err, tc.want)
			}
		})
	}
	for _, tc := range []struct {
		catalog                      *Catalog
		deployment, database, target string
		revision                     int64
	}{
		{deployment: "deployment", database: "db", target: "control"},
		{catalog: c, database: "db", target: "control"},
		{catalog: c, deployment: "deployment", target: "control"},
		{catalog: c, deployment: "deployment", database: "db"},
		{catalog: c, deployment: "deployment", database: "db", target: "control", revision: -1},
	} {
		if _, err := makePlan(tc.catalog, tc.deployment, tc.database, tc.target, tc.revision, nil, Request{}); !errors.Is(err, migrate.ErrInvalidArgument) {
			t.Fatalf("invalid identity error=%v", err)
		}
	}
}

func TestNativePlannerZeroVersionAndIrreversibility(t *testing.T) {
	c, fsys := plannerCatalog(t)
	delete(fsys, "10_last.down.json")
	irreversible, err := OpenCatalog(fsys)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := makePlan(irreversible, "replica", "db", "control", 3, plannerHistory(irreversible, 3), Request{Direction: migrate.Down}); !errors.Is(err, migrate.ErrIrreversible) {
		t.Fatalf("irreversible error=%v", err)
	}
	if plan := checkedPlan(t, irreversible, plannerHistory(irreversible, 3), Request{Direction: migrate.Down, Target: "10"}); len(plan.Migrations) != 0 {
		t.Fatal("unselected irreversible migration blocked no-op")
	}
	fsys["0_initial.up.json"] = &fstest.MapFile{Data: []byte(`[{"create":"initial"}]`)}
	withZero, err := OpenCatalog(fsys)
	if err != nil {
		t.Fatal(err)
	}
	plan := checkedPlan(t, withZero, plannerHistory(withZero, 2), Request{Direction: migrate.Down, Target: "0"})
	if len(plan.Migrations) != 1 || plan.Migrations[0].Version != "1" {
		t.Fatalf("rollback above 0=%+v", plan)
	}
	if plan := checkedPlan(t, withZero, nil, Request{Target: "00"}); len(plan.Migrations) != 1 || plan.Migrations[0].Version != "0" {
		t.Fatalf("Up to registered 0=%+v", plan)
	}
	if _, err := makePlan(c, "replica", "db", "control", 0, nil, Request{Target: "0"}); !errors.Is(err, migrate.ErrVersionNotFound) {
		t.Fatalf("Up to absent 0 error=%v", err)
	}
}
