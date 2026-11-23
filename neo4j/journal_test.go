// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package neo4j

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"testing"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	bolt "github.com/neo4j/neo4j-go-driver/v6/neo4j"
)

type journalConstructorDriver struct {
	bolt.Driver
	target   url.URL
	sessions int
}

func (d *journalConstructorDriver) Target() url.URL { return d.target }
func (d *journalConstructorDriver) NewSession(context.Context, bolt.SessionConfig) bolt.Session {
	d.sessions++
	return nil
}

func TestNewJournalValidatesWithoutCatalogOrDatabaseIO(t *testing.T) {
	for _, tc := range []struct {
		name, database, address string
		nilDriver               bool
		valid                   bool
	}{
		{name: "valid", database: "neo4j", address: "bolt://localhost:7687", valid: true},
		{name: "nil driver", database: "neo4j", nilDriver: true},
		{name: "empty database", address: "bolt://localhost:7687"},
		{name: "system database", database: "system", address: "bolt://localhost:7687"},
		{name: "control character", database: "neo4j\n", address: "bolt://localhost:7687"},
		{name: "unsupported address", database: "neo4j", address: "http://localhost"},
		{name: "invalid path", database: "neo4j", address: "bolt://localhost/other"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u, err := url.Parse(tc.address)
			if err != nil {
				t.Fatal(err)
			}
			d := &journalConstructorDriver{target: *u}
			var driver bolt.Driver = d
			if tc.nilDriver {
				driver = nil
			}
			journal, err := NewJournal(driver, tc.database)
			if tc.valid {
				if err != nil || journal == nil || journal.control.catalog != nil {
					t.Fatalf("catalog-free constructor=%+v error=%v", journal, err)
				}
			} else if journal != nil || !errors.Is(err, migrate.ErrInvalidArgument) {
				t.Fatalf("invalid config accepted: %+v %v", journal, err)
			}
			if d.sessions != 0 {
				t.Fatal("journal constructor entered a database session")
			}
		})
	}
}

func TestJournalAndRunnerShareControlWithoutMigrationSource(t *testing.T) {
	r, g := runnerFixture(t)
	u, _ := url.Parse("bolt://localhost:7687")
	driver := &journalConstructorDriver{target: *u}
	journal, err := NewJournal(driver, "neo4j")
	if err != nil {
		t.Fatal(err)
	}
	journal.control.graph = g
	if err := journal.Initialize(t.Context()); err != nil {
		t.Fatal(err)
	}
	if claim, err := journal.InspectClaim(t.Context()); err != nil || claim != nil {
		t.Fatalf("fresh journal claim=%+v error=%v", claim, err)
	}
	plan, err := r.Plan(t.Context(), migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	g.failCommit = g.commits + 2
	if _, err := r.Execute(t.Context(), migrate.Up, plan.ID); !errors.Is(err, migrate.ErrCommitOutcomeUnknown) {
		t.Fatal(err)
	}
	claim, err := journal.InspectClaim(t.Context())
	if err != nil || claim == nil || !claim.Ready {
		t.Fatalf("source-free success evidence=%+v error=%v", claim, err)
	}
	if err := journal.Resume(t.Context()); err != nil {
		t.Fatal(err)
	}
	status, err := r.Status(t.Context())
	if err != nil || status.Current != "0" || status.Dirty {
		t.Fatalf("Runner lost recovered journal: %+v %v", status, err)
	}
	_, claim = failedFixtureClaim(t, r, g, migrate.Down)
	if err := journal.CancelClaim(t.Context(), claim.Token); err != nil {
		t.Fatal(err)
	}
	if err := journal.Resume(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := journal.Initialize(t.Context()); err != nil {
		t.Fatal(err)
	}
	status, err = r.Status(t.Context())
	if err != nil || status.Current != "0" || status.Dirty || len(g.statements) != 1 {
		t.Fatalf("source-free cancellation changed Runner history: %+v %v", status, err)
	}
	if journal.control.catalog != nil || driver.sessions != 0 {
		t.Fatal("journal acquired migration source or bypassed shared control graph")
	}
}

func TestJournalInvalidAndCanceledOperationsDoNotReachDriver(t *testing.T) {
	var nilJournal *Journal
	for _, journal := range []*Journal{nilJournal, {}} {
		if err := journal.Initialize(t.Context()); !errors.Is(err, migrate.ErrInvalidArgument) {
			t.Fatal(err)
		}
		if _, err := journal.InspectClaim(t.Context()); !errors.Is(err, migrate.ErrInvalidArgument) {
			t.Fatal(err)
		}
		if err := journal.Resume(t.Context()); !errors.Is(err, migrate.ErrInvalidArgument) {
			t.Fatal(err)
		}
		if err := journal.CancelClaim(t.Context(), strings.Repeat("a", 32)); !errors.Is(err, migrate.ErrInvalidArgument) {
			t.Fatal(err)
		}
	}
	u, _ := url.Parse("bolt://localhost:7687")
	driver := &journalConstructorDriver{target: *u}
	journal, err := NewJournal(driver, "neo4j")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, err := range []error{journal.Initialize(ctx), journal.Resume(ctx), journal.CancelClaim(ctx, strings.Repeat("a", 32))} {
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled journal operation: %v", err)
		}
	}
	if _, err := journal.InspectClaim(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := journal.CancelClaim(t.Context(), "invalid"); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatal(err)
	}
	if driver.sessions != 0 {
		t.Fatal("invalid/canceled operation entered a database session")
	}
}
