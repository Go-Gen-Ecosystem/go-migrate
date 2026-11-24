// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cratedb_test

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/go-gen-ecosystem/go-migrate/cratedb"
)

func TestCrateNativeEvidenceDistinguishesRecreatedTable(t *testing.T) {
	f := newCrateNativeSchema(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	name := f.mixedTable
	inspect := func(want cratedb.ObservationState) cratedb.TableEvidence {
		t.Helper()
		e, err := cratedb.InspectTable(ctx, f.db, f.name, name)
		if err != nil || e.State != want || e.ClusterID == "" || e.NodeID == "" || e.Schema != f.name || e.Table != name {
			t.Fatalf("inspect state=%v wanted=%v error=%v", e.State, want, err)
		}
		return e
	}
	execute := func(sql string) {
		t.Helper()
		if _, err := f.db.ExecContext(ctx, sql); err != nil {
			t.Fatalf("fixture SQL: %v", err)
		}
	}
	missing := inspect(cratedb.Absent)
	if missing.StorageID != "" || missing.Fingerprint != "" {
		t.Fatal("absent table has physical evidence")
	}
	const constraint = "reviewed_key"
	create := "CREATE TABLE " + f.table(name) + ` ("Id" INTEGER NOT NULL, message TEXT, CONSTRAINT "reviewed_key" PRIMARY KEY ("Id"))`
	drop := "DROP TABLE " + f.table(name)
	execute(create)
	first := inspect(cratedb.Present)
	if first.StorageID == "" || first.PrimaryKeyConstraint != constraint || first.Definition.PrimaryKey != "Id" ||
		first.DefinitionFingerprint == "" || first.Fingerprint == "" || first.ClusterID != missing.ClusterID || first.NodeID != missing.NodeID {
		t.Fatal("missing target, physical identity or named primary-key evidence")
	}
	wantColumns := []cratedb.Column{{Name: "Id", Type: "INTEGER", NotNull: true}, {Name: "message", Type: "TEXT"}}
	if !reflect.DeepEqual(first.Definition.Columns, wantColumns) {
		t.Fatalf("observed columns=%+v", first.Definition.Columns)
	}
	execute("INSERT INTO " + f.table(name) + ` ("Id",message) VALUES (1,'first installation')`)
	if next := inspect(cratedb.Present); next.Fingerprint != first.Fingerprint || next.StorageID != first.StorageID {
		t.Fatal("ordinary row writes changed the schema identity")
	}
	execute(drop)
	inspect(cratedb.Absent)
	execute(create)
	second := inspect(cratedb.Present)
	if second.DefinitionFingerprint != first.DefinitionFingerprint || second.PrimaryKeyConstraint != first.PrimaryKeyConstraint ||
		second.StorageID == first.StorageID || second.Fingerprint == first.Fingerprint || second.ClusterID != first.ClusterID {
		t.Fatal("recreating the same DDL and named key must change only installation identity")
	}
	execute(drop)
	execute("CREATE TABLE " + f.table(name) + " (id INTEGER PRIMARY KEY, extra INTEGER DEFAULT 42)")
	unknown, err := cratedb.InspectTable(ctx, f.db, f.name, name)
	if !errors.Is(err, cratedb.ErrEvidence) || unknown.State != cratedb.Unknown {
		t.Fatalf("out-of-profile table was certified: state=%v err=%v", unknown.State, err)
	}
}

func TestCrateNativeEvidenceCannotCertifyHiddenTableAbsent(t *testing.T) {
	f := newCrateNativeSchema(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	role := "gm_reader_" + f.owner
	quoted := crateNativeQuote(role)
	t.Logf("project=go-migrate run=%s owner=%s temporary role=%s; close reader pool and remove exclusively created role at test end", t.Name(), f.owner, role)
	if _, err := f.db.ExecContext(ctx, "CREATE USER "+quoted); err != nil {
		t.Fatalf("create unique fixture reader: %v", err)
	}
	t.Cleanup(func() {
		clean, stop := context.WithTimeout(context.Background(), 15*time.Second)
		defer stop()
		var super bool
		if err := f.db.QueryRowContext(clean, "SELECT superuser FROM sys.users WHERE name=$1", role).Scan(&super); err != nil || super {
			t.Error("cannot revalidate owned restricted fixture reader")
			return
		}
		if _, err := f.db.ExecContext(clean, "DROP USER "+quoted); err != nil {
			t.Errorf("drop owned fixture reader: %v", err)
		}
	})
	// Grant the observer access to cluster metadata while leaving the
	// application schema hidden from its information_schema queries.
	if _, err := f.db.ExecContext(ctx, "GRANT DQL ON SCHEMA sys TO "+quoted); err != nil {
		t.Fatalf("grant fixture metadata visibility: %v", err)
	}
	reader := crateNativePool(t)
	reader.SetMaxOpenConns(1)
	reader.SetMaxIdleConns(1)
	if _, err := reader.ExecContext(ctx, "SET SESSION AUTHORIZATION "+quoted); err != nil {
		t.Fatalf("select restricted reader: %v", err)
	}
	var who string
	var count int
	if err := reader.QueryRowContext(ctx, "SELECT current_user").Scan(&who); err != nil || who != role {
		t.Fatalf("unexpected reader identity: %v", err)
	}
	const lookup = "SELECT count(*) FROM information_schema.tables WHERE table_schema=$1 AND table_name=$2"
	if err := reader.QueryRowContext(ctx, lookup, f.name, "fixture_owner").Scan(&count); err != nil || count != 0 {
		t.Fatalf("native fixture did not hide owner table: count=%d err=%v", count, err)
	}
	if err := f.db.QueryRowContext(ctx, lookup, f.name, "fixture_owner").Scan(&count); err != nil || count != 1 {
		t.Fatalf("native admin did not see owner table: count=%d err=%v", count, err)
	}
	observed, err := cratedb.InspectTable(ctx, reader, f.name, "fixture_owner")
	if !errors.Is(err, cratedb.ErrVisibility) || observed.State != cratedb.Unknown || observed.StorageID != "" {
		t.Fatalf("permission-filtered lookup certified a physical outcome: state=%v err=%v", observed.State, err)
	}
}
