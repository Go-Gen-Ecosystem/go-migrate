// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package firebird

import (
	"errors"
	"strings"
	"testing"
	"testing/fstest"

	migrate "github.com/go-gen-ecosystem/go-migrate"
)

func TestPlanBindsTargetRevisionAndPhysicalIncarnation(t *testing.T) {
	files := fstest.MapFS{
		"1_items.up.sql":   {Data: []byte("CREATE TABLE items (id BIGINT PRIMARY KEY)")},
		"1_items.down.sql": {Data: []byte("DROP TABLE items")},
	}
	catalog, err := ParseCatalog(files)
	if err != nil {
		t.Fatal(err)
	}
	st := journalState{Instance: strings.Repeat("a", 64), Target: strings.Repeat("b", 64)}
	entry, err := nextEntry(catalog, st, migrate.Up)
	if err != nil || entry == nil {
		t.Fatalf("next Up: %v", err)
	}
	up, err := buildPlan(entry, st, migrate.Up, objectState{})
	if err != nil || !validDigest(up.ID) || up.Version != "1" || up.Description != "items" || !up.Reversible {
		t.Fatalf("Up preview: %+v, %v", up, err)
	}
	for _, change := range []func(*journalState){
		func(s *journalState) { s.Target = s.Instance },
		func(s *journalState) { s.Instance = s.Target },
		func(s *journalState) { s.Revision += 2 },
	} {
		other := st
		change(&other)
		changed, err := buildPlan(entry, other, migrate.Up, objectState{})
		if err != nil || changed.ID == up.ID {
			t.Fatalf("approval survived target, bootstrap or revision change: %+v %v", changed, err)
		}
	}
	actual := objectState{Exists: true, Incarnation: strings.Repeat("c", 64), Shape: strings.Repeat("d", 64)}
	if _, err := buildPlan(entry, st, migrate.Up, actual); !errors.Is(err, migrate.ErrPlanChanged) {
		t.Fatalf("existing table would be adopted: %v", err)
	}
	st.Revision = 1
	st.Applied = []Receipt{{Direction: migrate.Up, Revision: 1, Version: up.Version, Checksum: up.Checksum,
		Table: up.Table, PlanID: up.ID, Incarnation: actual.Incarnation, Shape: actual.Shape}}
	if pending, err := nextEntry(catalog, st, migrate.Up); err != nil || pending != nil {
		t.Fatalf("completed table still pending: %v", err)
	}
	downEntry, err := nextEntry(catalog, st, migrate.Down)
	if err != nil {
		t.Fatal(err)
	}
	down, err := buildPlan(downEntry, st, migrate.Down, actual)
	if err != nil || down.ID == up.ID || down.SQL != `DROP TABLE "ITEMS"` {
		t.Fatalf("Down preview: %+v %v", down, err)
	}
	for _, changed := range []objectState{
		{}, {Exists: true, Shape: actual.Shape, Incarnation: st.Instance},
		{Exists: true, Shape: st.Target, Incarnation: actual.Incarnation},
	} {
		if _, err := buildPlan(downEntry, st, migrate.Down, changed); !errors.Is(err, migrate.ErrPlanChanged) {
			t.Fatal("accepted a missing, replaced or altered table")
		}
	}
	st.Applied[0].Checksum = st.Target
	if _, err := nextEntry(catalog, st, migrate.Down); !errors.Is(err, migrate.ErrChecksumMismatch) {
		t.Fatalf("Down accepted changed migration: %v", err)
	}
}
