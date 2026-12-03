// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package ql

import (
	"context"
	"crypto/sha256"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"testing"
	"testing/fstest"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	native "modernc.org/ql"
)

func TestDiskApprovalRejectsOtherFileAndReplacementTable(t *testing.T) {
	ctx := t.Context()
	c := qlDiskCatalog(t)
	file := qlDiskPath(t)
	r := qlDiskOpen(t, file, c)
	other := qlDiskOpen(t, qlDiskPath(t), c)
	for _, runner := range []*Runner{r, other} {
		if err := runner.Initialize(ctx); err != nil {
			t.Fatal(err)
		}
	}
	up, err := r.Plan(ctx, migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := other.Execute(ctx, migrate.Up, up.ID); !errors.Is(err, migrate.ErrPlanChanged) {
		t.Fatalf("cross-file approval: %v", err)
	}
	if next, err := other.Plan(ctx, migrate.Up); err != nil || next.Version != up.Version || next.ID == up.ID {
		t.Fatalf("destination plan after rejection: %+v, %v", next, err)
	}
	if _, err := r.Execute(ctx, migrate.Up, up.ID); err != nil {
		t.Fatal(err)
	}
	down, err := r.Plan(ctx, migrate.Down)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}

	changed, err := ParseCatalog(fstest.MapFS{
		"1_events.up.sql":   {Data: []byte("CREATE TABLE Events (UserID string NOT NULL)")},
		"1_events.down.sql": {Data: []byte("DROP TABLE Events")},
	})
	if err != nil {
		t.Fatal(err)
	}
	drifted := qlDiskOpen(t, file, changed)
	if err := drifted.Validate(ctx); !errors.Is(err, migrate.ErrChecksumMismatch) {
		t.Fatalf("edited applied migration: %v", err)
	}
	if err := drifted.Close(); err != nil {
		t.Fatal(err)
	}

	qlDiskInspect(t, file, true, "DROP TABLE Events; CREATE TABLE Events (UserID int64 NOT NULL); INSERT INTO Events VALUES (42);")
	reopened := qlDiskOpen(t, file, c)
	if _, err := reopened.Execute(ctx, migrate.Down, down.ID); err == nil {
		t.Fatal("consumed a rollback approval for a replaced table")
	}
	if err := reopened.Close(); err != nil {
		t.Fatal(err)
	}
	rows := qlDiskInspect(t, file, false, "SELECT UserID FROM Events")
	if len(rows) != 1 || len(rows[0]) != 1 || rows[0][0] != int64(42) {
		t.Fatalf("replacement table lost its row: %v", rows)
	}
}

func TestOpenPreservesExistingEmptyFile(t *testing.T) {
	path := qlDiskPath(t)
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	for _, open := range []func() (*Runner, error){
		func() (*Runner, error) { return Open(t.Context(), path, nil) },
		func() (*Runner, error) { return OpenExisting(t.Context(), path, nil) },
	} {
		if r, err := open(); err == nil {
			_ = r.Close()
			t.Fatal("opened an existing empty file")
		}
	}
	info, err := os.Stat(path)
	if err != nil || info.Size() != 0 {
		t.Fatalf("existing empty file changed: %v %v", info, err)
	}
}

func TestDiskJournalDetectsMissingReceiptBeforeRollback(t *testing.T) {
	path, catalog := qlDiskPath(t), qlDiskCatalog(t)
	r := qlDiskOpen(t, path, catalog)
	if err := r.Initialize(t.Context()); err != nil {
		t.Fatal(err)
	}
	plan, err := r.Plan(t.Context(), migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Execute(t.Context(), migrate.Up, plan.ID); err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}

	qlDiskInspect(t, path, true, "DELETE FROM gomigrate_ql_history WHERE revision == 1;")
	reopened := qlDiskOpen(t, path, catalog)
	if _, err := reopened.Plan(t.Context(), migrate.Down); !errors.Is(err, ErrControlState) {
		t.Fatalf("offered a rollback with a missing history row: %v", err)
	}
	if _, found, err := reopened.Receipt(t.Context(), plan.ID); found || !errors.Is(err, ErrControlState) {
		t.Fatalf("receipt from inconsistent history: found=%v err=%v", found, err)
	}
	if err := reopened.Close(); err != nil {
		t.Fatal(err)
	}
	rows := qlDiskInspect(t, path, false, `SELECT Name FROM __Table WHERE Name == "Events";`)
	if len(rows) != 1 {
		t.Fatalf("committed table lost after history damage: %v", rows)
	}
}

func TestDiskMigrateExistingFormatOne(t *testing.T) {
	path := qlDiskPath(t)
	original, err := native.OpenFile(path, &native.Options{CanCreate: true, FileFormat: 1})
	if err != nil {
		t.Fatal(err)
	}
	_, _, writeErr := original.Run(native.NewRWCtx(), "BEGIN TRANSACTION; CREATE TABLE Original (n int64); INSERT INTO Original VALUES (9); COMMIT;")
	if err := errors.Join(writeErr, original.Close()); err != nil {
		t.Fatal(err)
	}
	r := qlDiskOpen(t, path, qlDiskCatalog(t))
	if err := r.Initialize(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []migrate.Direction{migrate.Up, migrate.Down} {
		plan, err := r.Plan(t.Context(), dir)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = r.Execute(t.Context(), dir, plan.ID); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	rows := qlDiskInspect(t, path, false, "SELECT n FROM Original")
	if len(rows) != 1 || len(rows[0]) != 1 || rows[0][0] != int64(9) {
		t.Fatalf("existing QL data after migration and rollback: %v", rows)
	}
}

func TestQLFormatTwoRejectedWithoutChangingDatabaseOrWAL(t *testing.T) {
	path := qlDiskPath(t)
	db, err := native.OpenFile(path, &native.Options{CanCreate: true, FileFormat: 2})
	if err != nil {
		t.Fatal(err)
	}
	_, _, writeErr := db.Run(native.NewRWCtx(), "BEGIN TRANSACTION; CREATE TABLE Original (n int64); INSERT INTO Original VALUES (17); COMMIT;")
	if err := errors.Join(writeErr, db.Close()); err != nil {
		t.Fatal(err)
	}
	snapshot := func() map[string][32]byte {
		t.Helper()
		dir := filepath.Dir(path)
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		out := make(map[string][32]byte, len(entries))
		for _, entry := range entries {
			data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
			if err != nil {
				t.Fatal(err)
			}
			out[entry.Name()] = sha256.Sum256(data)
		}
		return out
	}
	before := snapshot()
	for _, open := range []func(context.Context, string, *Catalog) (*Runner, error){Open, OpenExisting} {
		r, err := open(t.Context(), path, nil)
		if !errors.Is(err, ErrUnsupportedFormat) {
			if r != nil {
				_ = r.Close()
			}
			t.Fatalf("format 2 admission: %v", err)
		}
	}
	if !maps.Equal(before, snapshot()) {
		t.Fatal("rejecting format 2 modified a database file or sidecar")
	}
}

func TestDiskCaseDistinctFilesOrAlternateSpelling(t *testing.T) {
	path := qlDiskPath(t)
	a := qlDiskOpen(t, path, qlDiskCatalog(t))
	if err := a.Initialize(t.Context()); err != nil {
		t.Fatal(err)
	}
	alternate := filepath.Join(filepath.Dir(path), "MIGRATION.QL")
	_, err := os.Stat(alternate)
	if err == nil {
		// This volume folds case. Either refuse the alias or share the
		// original store and exactly the same reviewed target.
		b, openErr := OpenExisting(t.Context(), alternate, qlDiskCatalog(t))
		if openErr != nil {
			return
		}
		defer func() {
			if err := b.Close(); err != nil {
				t.Error(err)
			}
		}()
		first, err := a.Plan(t.Context(), migrate.Up)
		if err != nil {
			t.Fatal(err)
		}
		second, err := b.Plan(t.Context(), migrate.Up)
		if err != nil || first.ID != second.ID {
			t.Fatalf("one file, two targets: %v", err)
		}
		return
	}
	if !os.IsNotExist(err) {
		t.Fatal(err)
	}
	b := qlDiskOpen(t, alternate, qlDiskCatalog(t))
	if err := b.Initialize(t.Context()); err != nil {
		t.Fatal(err)
	}
	first, err := a.Plan(t.Context(), migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Execute(t.Context(), migrate.Up, first.ID); !errors.Is(err, migrate.ErrPlanChanged) {
		t.Fatalf("accepted plan for case-distinct file: %v", err)
	}
}
