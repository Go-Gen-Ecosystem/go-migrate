// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package redshift

import (
	"errors"
	"strings"
	"testing"

	migrate "github.com/go-gen-ecosystem/go-migrate"
)

func TestCurrentPlanIsTargetBoundAndExecutesWithoutWrites(t *testing.T) {
	w, db, _ := testRunner(t)
	r, err := NewRunner(db, testTarget(), &Catalog{})
	if err != nil {
		t.Fatal(err)
	}
	p, err := r.Plan(t.Context(), migrate.Up)
	if err != nil || !validDigest(p.ID) || p.Version != "" || p.SQL != "" {
		t.Fatalf("no-op preview: %+v %v", p, err)
	}
	before := w.ddl
	result, err := r.Execute(t.Context(), migrate.Up, p.ID)
	if err != nil || result.ID != p.ID || result.Revision != 0 || w.ddl != before {
		t.Fatalf("approved no-op wrote or failed: %+v %v", result, err)
	}
	if _, found, err := r.Receipt(t.Context(), p.ID); err != nil || found {
		t.Fatalf("no-op invented receipt: %t %v", found, err)
	}
	b, err := r.InspectBinding(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	next := b.Target
	next.RestoreGeneration = strings.Repeat("b", 64)
	if _, err = r.Rebind(t.Context(), b, next); err != nil {
		t.Fatal(err)
	}
	fresh, err := NewRunner(db, next, &Catalog{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = fresh.Execute(t.Context(), migrate.Up, p.ID); !errors.Is(err, migrate.ErrPlanChanged) || w.ddl != before {
		t.Fatalf("foreign no-op accepted: %v", err)
	}
	if _, err = r.Execute(t.Context(), migrate.Up, p.ID); !errors.Is(err, ErrApprovalTarget) {
		t.Fatalf("old-generation no-op accepted: %v", err)
	}
}
