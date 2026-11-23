// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cqlrunner

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/fstest"

	migrate "github.com/go-gen-ecosystem/go-migrate"
)

// Only physical I/O and the existing journalStore seam are simulated. Plan,
// Execute, claim/recheck/dispatch/await, Status and source-free Resume use the
// same production coordinator as both public native products.
type physicalBackend struct {
	testBackend
	target      Target
	table       Evidence
	dispatched  []string
	dispatch    func(string) error
	beforeTable func()
}

func (b *physicalBackend) Target(context.Context) (Target, error) { return b.target, nil }
func (b *physicalBackend) Table(context.Context, Target, string) (Evidence, error) {
	if b.beforeTable != nil {
		b.beforeTable()
	}
	return b.table, nil
}
func (b *physicalBackend) Dispatch(_ context.Context, _ Target, cql string) error {
	b.dispatched = append(b.dispatched, cql)
	return b.dispatch(cql)
}

func coordinatorFixture(t *testing.T, domain string) (*Runner, *physicalBackend, *memoryJournal) {
	t.Helper()
	c, err := testCatalog(fstest.MapFS{"1_events.up.cql": {Data: []byte("CREATE TABLE events(id uuid PRIMARY KEY)")}, "1_events.down.cql": {Data: []byte("DROP TABLE events")}})
	if err != nil {
		t.Fatal(err)
	}
	b := &physicalBackend{target: Target{Identity: strings.Repeat("a", 64), ControlScope: strings.Repeat("b", 64)}, table: Evidence{Fingerprint: "absent"}}
	r, err := NewRunner(b, "inventory", c, domain)
	if err != nil {
		t.Fatal(err)
	}
	store := &memoryJournal{}
	r.control.store.store = store
	if err = r.Initialize(t.Context()); err != nil {
		t.Fatal(err)
	}
	return r, b, store
}
func installReviewedOutcome(t *testing.T, r *Runner, b *physicalBackend, dir migrate.Direction) (Plan, func(string) error) {
	t.Helper()
	p, err := r.prepare(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	apply := func(cql string) error {
		if cql != p.plan.CQL {
			t.Fatalf("dispatch differs from approved CQL: %s", cql)
		}
		if dir == migrate.Up {
			b.table = Evidence{ID: p.newID, Fingerprint: "created", Matches: func(s Statement) bool { return s.CQL == p.selection.create.CQL }}
		} else {
			b.table = Evidence{Fingerprint: "absent"}
		}
		return nil
	}
	return p.plan, apply
}

func TestCoordinatorSuccessfulLifecycleUsesApprovedDDLAndHistory(t *testing.T) {
	for _, domain := range []string{"cassandra", "scylladb"} {
		t.Run(domain, func(t *testing.T) {
			r, b, store := coordinatorFixture(t, domain)
			for _, dir := range []migrate.Direction{migrate.Up, migrate.Down} {
				plan, apply := installReviewedOutcome(t, r, b, dir)
				b.dispatch = apply
				if got, err := r.Execute(t.Context(), dir, plan.ID); err != nil || got != plan {
					t.Fatalf("execute %s=%+v %v", dir, got, err)
				}
				if claim, err := r.InspectClaim(t.Context()); err != nil || claim != nil {
					t.Fatalf("completed claim=%+v %v", claim, err)
				}
				if dir == migrate.Up {
					noOp, err := r.Plan(t.Context(), migrate.Up)
					if err != nil || noOp.Version != "" {
						t.Fatalf("completed catalog has pending Up: %+v %v", noOp, err)
					}
					writes, dispatches := store.writes, len(b.dispatched)
					if got, err := r.Execute(t.Context(), migrate.Up, noOp.ID); err != nil || got != noOp || store.writes != writes || len(b.dispatched) != dispatches {
						t.Fatalf("approved no-op changed state: %+v %v", got, err)
					}
					if _, err = r.Execute(t.Context(), migrate.Up, plan.ID); !errors.Is(err, migrate.ErrPlanChanged) {
						t.Fatalf("completed Up approval reused: %v", err)
					}
				}
			}
			status, err := r.Status(t.Context())
			if err != nil || status.Dirty || status.Current != "" || status.Pending != 1 {
				t.Fatalf("final status=%+v %v", status, err)
			}
			if len(b.dispatched) != 2 || store.row.Revision != 4 {
				t.Fatalf("dispatches=%d revision=%d", len(b.dispatched), store.row.Revision)
			}
		})
	}
}

func TestCoordinatorLostCreateAndDropRepliesRecoverWithoutDDLReplay(t *testing.T) {
	for _, domain := range []string{"cassandra", "scylladb"} {
		t.Run(domain, func(t *testing.T) {
			r, b, store := coordinatorFixture(t, domain)
			for _, dir := range []migrate.Direction{migrate.Up, migrate.Down} {
				plan, apply := installReviewedOutcome(t, r, b, dir)
				b.dispatch = func(cql string) error {
					if err := apply(cql); err != nil {
						return err
					}
					return errors.New("private server response")
				}
				_, err := r.Execute(t.Context(), dir, plan.ID)
				if !errors.Is(err, migrate.ErrDirty) || !errors.Is(err, migrate.ErrCommitOutcomeUnknown) || strings.Contains(err.Error(), "private") {
					t.Fatalf("unknown outcome not quarantined: %v", err)
				}
				claim, err := r.InspectClaim(t.Context())
				if err != nil || claim == nil || claim.Direction != dir.String() {
					t.Fatalf("claim=%+v %v", claim, err)
				}
				if _, err = r.Plan(t.Context(), migrate.Up); !errors.Is(err, migrate.ErrDirty) {
					t.Fatalf("pending attempt allowed planning: %v", err)
				}
				if _, err = r.Execute(t.Context(), dir, plan.ID); !errors.Is(err, migrate.ErrDirty) {
					t.Fatalf("pending attempt was redispatched: %v", err)
				}
				count := len(b.dispatched)
				recovery, err := NewJournal(b, "inventory")
				if err != nil {
					t.Fatal(err)
				}
				recovery.store.store = store
				if err = recovery.Resume(t.Context()); err != nil {
					t.Fatal(err)
				}
				if err = recovery.Resume(t.Context()); err != nil || len(b.dispatched) != count {
					t.Fatalf("recovery replayed DDL: %v", err)
				}
			}
			if len(b.dispatched) != 2 || store.row.Revision != 4 {
				t.Fatal("lost replies changed dispatch or revision count")
			}
		})
	}
}

func TestCoordinatorClaimDoesNotAuthorizeChangedTargetOrStartingTable(t *testing.T) {
	for _, change := range []string{"target", "table", "fingerprint"} {
		t.Run(change, func(t *testing.T) {
			r, b, store := coordinatorFixture(t, "scylladb")
			plan, err := r.Plan(t.Context(), migrate.Up)
			if err != nil {
				t.Fatal(err)
			}
			// Execute's final table read follows the winning claim. Mutations here must
			// preserve the claim and prevent the first application DDL dispatch.
			b.beforeTable = func() {
				if store.row.Revision == 1 {
					switch change {
					case "target":
						b.target.Identity = strings.Repeat("c", 64)
					case "table":
						b.table.ID = "foreign"
					case "fingerprint":
						b.table.Fingerprint = "changed"
					}
				}
			}
			if change == "target" { // change identity after the initial proof, before its post-claim refresh
				b.beforeTable = func() {
					if store.row.Revision == 0 {
						b.target.Identity = strings.Repeat("c", 64)
					}
				}
			}
			_, err = r.Execute(t.Context(), migrate.Up, plan.ID)
			if !errors.Is(err, migrate.ErrDirty) || !errors.Is(err, migrate.ErrPlanChanged) || len(b.dispatched) != 0 {
				t.Fatalf("changed physical target dispatched: %v", err)
			}
			state, err := decodeJournal(*store.row)
			if err != nil || state.Claim == nil {
				t.Fatalf("claim was lost: %v", err)
			}
		})
	}
}

func TestCoordinatorUnprovedOutcomeKeepsClaimAndNeverAdoptsReplacement(t *testing.T) {
	r, b, store := coordinatorFixture(t, "scylladb")
	plan, _ := installReviewedOutcome(t, r, b, migrate.Up)
	b.dispatch = func(string) error { return errors.New("lost before execution") }
	if _, err := r.Execute(t.Context(), migrate.Up, plan.ID); !errors.Is(err, migrate.ErrCommitOutcomeUnknown) {
		t.Fatal(err)
	}
	for _, e := range []Evidence{{Fingerprint: "absent"}, {ID: "replacement", Fingerprint: "wrong", Matches: func(Statement) bool { return true }}} {
		b.table = e
		if err := r.Resume(t.Context()); !errors.Is(err, migrate.ErrDirty) {
			t.Fatalf("unproved CREATE was completed: %v", err)
		}
	}
	if len(b.dispatched) != 1 || store.row.Revision != 1 {
		t.Fatal("unproved recovery changed state or replayed DDL")
	}
}

func TestProductDomainsSeparateCatalogApprovalAndPhysicalID(t *testing.T) {
	r, b, _ := coordinatorFixture(t, "cassandra")
	other, _, _ := coordinatorFixture(t, "scylladb")
	// Hold every other input, including the unpredictable genesis identity, equal.
	other.control = r.control
	first, err := r.prepare(t.Context(), migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	second, err := other.prepare(t.Context(), migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	if first.plan.ID == second.plan.ID || first.newID == second.newID || r.catalogID == other.catalogID {
		t.Fatal("cross-product approval or table identity collision")
	}
	if len(b.dispatched) != 0 {
		t.Fatal("planning issued application DDL")
	}
}
