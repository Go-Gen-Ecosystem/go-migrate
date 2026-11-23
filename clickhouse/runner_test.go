// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package clickhouse

import (
	"errors"
	"strings"
	"testing"
	"testing/fstest"

	migrate "github.com/go-gen-ecosystem/go-migrate"
)

const sampleCreate = "CREATE TABLE accounts ON CLUSTER analytics (id UInt64, name Nullable(String)) ENGINE = MergeTree ORDER BY id"
const sampleDrop = "DROP TABLE accounts ON CLUSTER analytics SYNC"

func testCatalog(t *testing.T) []migrationFile {
	t.Helper()
	f, err := loadCatalog(fstest.MapFS{
		"01_accounts.up.sql":   {Data: []byte("-- a comment\n" + sampleCreate + ";")},
		"01_accounts.down.sql": {Data: []byte(sampleDrop + ";")},
	}, "testdb", "analytics")
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func TestNativeCatalogBindsActualDatabaseAndCluster(t *testing.T) {
	file := testCatalog(t)[0]
	if file.version != "1" || len(file.checksum) != 64 ||
		file.up != "CREATE TABLE `testdb`.`accounts` ON CLUSTER `analytics` (id UInt64, name Nullable(String)) ENGINE = MergeTree ORDER BY id" ||
		file.down != "DROP TABLE `testdb`.`accounts` ON CLUSTER `analytics` SYNC" {
		t.Fatalf("unexpected compiled migration: %+v", file)
	}
	for _, tc := range []struct{ name, sql string }{
		{"wrong database", "DROP TABLE other.accounts ON CLUSTER analytics"},
		{"wrong cluster", "DROP TABLE accounts ON CLUSTER prod"},
		{"control table", "DROP TABLE testdb.`gomigrate_history` ON CLUSTER analytics"},
		{"multiple statements", sampleCreate + "; DROP TABLE accounts ON CLUSTER analytics"},
		{"quoted keyword", "DROP TABLE `other ON CLUSTER analytics`"},
		{"local only", "DROP TABLE accounts"},
		{"conditional adoption", strings.Replace(sampleCreate, "TABLE ", "TABLE IF NOT EXISTS ", 1)},
		{"unverified mutation", "ALTER TABLE accounts ON CLUSTER analytics UPDATE name = 'x' WHERE id=1"},
		{"remote storage", strings.Replace(sampleCreate, "MergeTree", "KeeperMap('/other')", 1)},
		{"settings", sampleCreate + " SETTINGS log_comment='foreign'"},
		{"file directive", "-- +migrate Context prod\n" + sampleCreate},
		{"expression", strings.Replace(sampleCreate, "name Nullable(String)", "name String DEFAULT currentUser()", 1)},
		{"subquery", sampleCreate + " AS SELECT * FROM other.accounts"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NewRunner(evidenceDB(t), "testdb", "analytics", "/gomigrate/analytics/testdb/history", fstest.MapFS{"1_change.sql": {Data: []byte(tc.sql)}})
			if !errors.Is(err, migrate.ErrInvalidArgument) {
				t.Fatalf("accepted unsupported migration (%v)", err)
			}
		})
	}
}

func TestNativePlanRejectsHistoryDriftAndBindsRollbackSQL(t *testing.T) {
	files := testCatalog(t)
	topo := Topology{cluster: "analytics", targets: []Target{{Host: "n1", NativePort: 9000, Shard: 1, Replica: 1}}}
	state := journalState{Identity: "existing-database"}
	plan := func(fs []migrationFile, s journalState, d migrate.Direction, topology Topology) (Plan, error) {
		return planNext(fs, s, d, "testdb", topologyFingerprint(topology))
	}
	up, err := plan(files, state, migrate.Up, topo)
	if err != nil || up.Version != "1" || !strings.Contains(up.SQL, "`accounts` UUID '") || !strings.HasSuffix(up.SQL, "ORDER BY id") {
		t.Fatalf("empty history: %+v %v", up, err)
	}
	other := Topology{cluster: "analytics", targets: []Target{{Host: "n2", NativePort: 9000, Shard: 1, Replica: 1}}}
	candidate, err := plan(files, state, migrate.Up, other)
	if err != nil || candidate.ID == up.ID {
		t.Fatal("physical membership change reused an approval")
	}
	otherState := state
	otherState.Identity = "different-database"
	candidate, err = plan(files, otherState, migrate.Up, topo)
	if err != nil || candidate.ID == up.ID {
		t.Fatal("new journal identity reused an approval")
	}
	rec := journalRecord{Kind: "claim", Version: "1", Direction: "up", Checksum: files[0].checksum}
	state.Records = []journalRecord{rec}
	state.Revision++
	if _, err := plan(files, state, migrate.Up, topo); !errors.Is(err, migrate.ErrDirty) {
		t.Fatalf("pending claim: %v", err)
	}
	rec.Kind = "complete"
	state.Records = append(state.Records, rec)
	state.Revision++
	down, err := plan(files, state, migrate.Down, topo)
	if err != nil || down.Version != "1" || down.SQL != files[0].down {
		t.Fatalf("rollback: %+v %v", down, err)
	}
	altered := []migrationFile{files[0]}
	altered[0].down += " SYNC"
	candidate, err = plan(altered, state, migrate.Down, topo)
	if err != nil || candidate.ID == down.ID {
		t.Fatal("changed down SQL reused an approval")
	}
	altered[0].checksum = digest("changed")
	if _, err := plan(altered, state, migrate.Down, topo); !errors.Is(err, migrate.ErrChecksumMismatch) {
		t.Fatalf("drift accepted: %v", err)
	}
	if _, err := plan(nil, state, migrate.Up, topo); !errors.Is(err, migrate.ErrMissingMigration) {
		t.Fatalf("missing history accepted: %v", err)
	}
	outOfOrder := append([]migrationFile{{version: "0", checksum: digest("old")}}, files...)
	if _, err := plan(outOfOrder, state, migrate.Up, topo); !errors.Is(err, migrate.ErrOutOfOrder) {
		t.Fatalf("out-of-order history accepted: %v", err)
	}
	none, err := plan(files, state, migrate.Up, topo)
	if err != nil || none.Version != "" || none.SQL != "" || none.ID == up.ID {
		t.Fatal("completed history did not yield a new empty plan")
	}
}

func TestNativeExecutionRequiresApprovalBeforeDatabaseAccess(t *testing.T) {
	r, err := NewRunner(evidenceDB(t), "testdb", "analytics", "/gomigrate/analytics/testdb/history", fstest.MapFS{})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"", "unapproved"} {
		if _, err := r.Execute(t.Context(), migrate.Up, id); !errors.Is(err, migrate.ErrPlanChanged) {
			t.Fatalf("missing approval: %v", err)
		}
	}
	if _, err := r.Plan(t.Context(), migrate.Direction(-1)); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatalf("invalid direction: %v", err)
	}
}

func TestStatusReadsDurableClaimAcrossIngressHosts(t *testing.T) {
	f := newJournalFixture(t)
	j := f.journal(t, 0)
	r, err := NewRunner(f.db(t, 1), "app", "app_cluster", testJournalPath, fstest.MapFS{
		"1_accounts.sql": {Data: []byte(strings.Replace(sampleCreate, "analytics", "app_cluster", 1))},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Initialize(t.Context()); err != nil {
		t.Fatal(err)
	}
	s, err := j.read(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	rec := claimRecord("a")
	rec.Checksum = r.files[0].checksum
	if err := j.append(t.Context(), s.Identity, 1, rec); err != nil {
		t.Fatal(err)
	}
	status, err := r.Status(t.Context())
	if err != nil || !status.Dirty || status.Current != "" || len(status.Migrations) != 1 ||
		status.Migrations[0].State != migrate.StateFailed {
		t.Fatalf("unresolved claim: %+v %v", status, err)
	}
	rec.Kind = "complete"
	if err := j.append(t.Context(), s.Identity, 2, rec); err != nil {
		t.Fatal(err)
	}
	status, err = r.Status(t.Context())
	if err != nil || status.Dirty || status.Current != "1" || status.Pending != 0 ||
		status.Migrations[0].State != migrate.StateApplied || status.Migrations[0].Source != "1_accounts.sql" {
		t.Fatalf("completed claim: %+v %v", status, err)
	}
}

func TestJournalRecoveryWithoutCatalogPreservesClaimAfterTargetChange(t *testing.T) {
	f := newJournalFixture(t)
	j := f.journal(t, 0)
	if err := j.Initialize(t.Context()); err != nil {
		t.Fatal(err)
	}
	fresh := f.journal(t, 1)
	if err := fresh.Resume(t.Context()); err != nil {
		t.Fatalf("clean journal: %v", err)
	}
	state, err := j.read(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	claim := claimRecord("a")
	if err := j.append(t.Context(), state.Identity, 1, claim); err != nil {
		t.Fatal(err)
	}
	f.changedPort = true
	writes := f.writes
	check, err := fresh.InspectClaim(t.Context())
	if !errors.Is(err, migrate.ErrPlanChanged) || check == nil || check.Token != claim.Token ||
		check.DDL.State != Unknown || check.DDL.Reason != "topology_changed" {
		t.Fatalf("expected original claim and changed target: %+v, %v", check, err)
	}
	if err := fresh.Resume(t.Context()); !errors.Is(err, migrate.ErrDirty) || f.writes != writes {
		t.Fatalf("resume after changing target: err=%v writes=%d, want %d", err, f.writes, writes)
	}
}
