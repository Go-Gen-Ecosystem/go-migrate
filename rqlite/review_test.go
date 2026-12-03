// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package rqlite_test

import (
	"fmt"
	"strings"
	"testing"
	"testing/fstest"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/rqlite"
)

// A restored database can already contain applied tables. Fresh approvals
// must be able to roll those back using their original installation evidence.
func TestReviewedTableAcrossRestoreGeneration(t *testing.T) {
	ctx := t.Context()
	w := newTargetWire(t)
	c := w.client("https://stage.invalid")
	catalog, err := rqlite.ParseCatalog(fstest.MapFS{
		"001_clients.up.sql":   {Data: []byte("CREATE TABLE clients (id TEXT PRIMARY KEY)")},
		"001_clients.down.sql": {Data: []byte("DROP TABLE clients")},
	})
	if err != nil {
		t.Fatal(err)
	}
	newRunner := func(target rqlite.Target) *rqlite.Runner {
		t.Helper()
		r, err := rqlite.NewRunner(c, target, catalog, rqlite.RunnerOptions{MarkedOwnership: true})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	original := targetForTest()
	if _, err := c.Enroll(ctx, original); err != nil {
		t.Fatal(err)
	}
	r := newRunner(original)
	if err := r.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	install, err := r.Plan(ctx, migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Execute(ctx, migrate.Up, install.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := w.db.ExecContext(ctx, "INSERT INTO main.clients VALUES ('sentinel')"); err != nil {
		t.Fatal(err)
	}
	oldDown, err := r.Plan(ctx, migrate.Down)
	if err != nil {
		t.Fatal(err)
	}

	binding, err := c.InspectBinding(ctx, original)
	if err != nil {
		t.Fatal(err)
	}
	next := original
	next.RestoreGeneration = strings.Repeat("b", 64)
	if _, err := c.Rebind(ctx, binding, next); err != nil {
		t.Fatal(err)
	}
	current := newRunner(next)
	if _, err := current.Receipt(ctx, install.ID); err == nil {
		t.Fatal("the new generation certified a receipt from the old generation")
	}
	if _, err := current.Execute(ctx, migrate.Down, oldDown.ID); err == nil {
		t.Fatal("rollback approved before rotation accepted")
	}
	var id string
	if err := w.db.QueryRowContext(ctx, "SELECT id FROM main.clients").Scan(&id); err != nil || id != "sentinel" {
		t.Fatalf("refused rollback changed the installed table: id=%q, err=%v", id, err)
	}
	freshDown, err := current.Plan(ctx, migrate.Down)
	if err != nil || freshDown.ID == oldDown.ID || freshDown.SQL != oldDown.SQL {
		t.Fatalf("fresh rollback review: %+v, %v", freshDown, err)
	}
	if _, err := current.Execute(ctx, migrate.Down, freshDown.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := current.Receipt(ctx, freshDown.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := current.Execute(ctx, migrate.Up, install.ID); err == nil {
		t.Fatal("original CREATE approval usable after DROP restored the initial schema")
	}
	table, err := c.InspectTable(ctx, "clients")
	if err != nil || table.Exists {
		t.Fatalf("original approval replayed: %+v, %v", table, err)
	}
}

func TestJournalPagesUseEncodedByteSize(t *testing.T) {
	const count = 35
	files := fstest.MapFS{}
	for i := 1; i <= count; i++ {
		description := strings.Repeat("🌍", 790)
		if i == 1 {
			// More characters than any other row, but many fewer UTF-8 bytes.
			description = strings.Repeat("a", 830)
		}
		name := fmt.Sprintf("%03d_%s.up.sql", i, description)
		files[name] = &fstest.MapFile{Data: fmt.Appendf(nil, "CREATE TABLE item%d (id INTEGER PRIMARY KEY)", i)}
	}
	catalog, err := rqlite.ParseCatalog(files)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	c := newTargetWire(t).client("https://stage.invalid")
	target := targetForTest()
	if _, err := c.Enroll(ctx, target); err != nil {
		t.Fatal(err)
	}
	r, err := rqlite.NewRunner(c, target, catalog)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	var first string
	for i := range count {
		p, err := r.Plan(ctx, migrate.Up)
		if err != nil {
			t.Fatalf("reading %d historical entries: %v", i, err)
		}
		if _, err := r.Execute(ctx, migrate.Up, p.ID); err != nil {
			t.Fatalf("executing step %d: %v", i+1, err)
		}
		if i == 0 {
			first = p.ID
		}
	}
	if receipt, err := r.Receipt(ctx, first); err != nil || receipt.Version != "1" {
		t.Fatalf("first receipt after paging: %+v, %v", receipt, err)
	}
}
