// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cockroachdb

import (
	"context"
	"database/sql"
	"fmt"

	migrate "github.com/go-gen-ecosystem/go-migrate"
)

// Validate verifies applied source checksums and the physical table identities
// and definitions in a single serializable snapshot. It also checks that the
// next table to create is absent. It never reserves a revision.
func (r *Runner) Validate(ctx context.Context) error {
	if r == nil || r.catalog == nil || ctx == nil {
		return migrate.ErrInvalidArgument
	}
	return r.store.transaction(ctx, func(tx *sql.Tx) error {
		st, err := r.store.load(ctx, tx, false)
		if err != nil {
			return err
		}
		next, err := selectStep(r.catalog, st, migrate.Up)
		if err != nil {
			return err
		}
		for _, row := range st.Payload.Applied {
			if err := r.checkTable(ctx, tx, row.Table, row.Object); err != nil {
				return err
			}
		}
		if next != nil {
			return r.checkTable(ctx, tx, next.up.Table, objectEvidence{})
		}
		return nil
	})
}

func (r *Runner) checkTable(ctx context.Context, tx *sql.Tx, name string, expected objectEvidence) error {
	actual, err := r.store.object(ctx, tx, name)
	if err != nil {
		return err
	}
	if actual != expected {
		return fmt.Errorf("table %q differs from its expected migration state: %w", name, migrate.ErrPlanChanged)
	}
	return nil
}

// Status compares the local catalog with one committed journal snapshot.
// An outstanding claim remains failed until an operator resolves it. Use
// InspectClaim to determine which recovery action the database permits.
func (r *Runner) Status(ctx context.Context) (migrate.Status, error) {
	if r == nil || r.catalog == nil || ctx == nil {
		return migrate.Status{}, migrate.ErrInvalidArgument
	}
	var state storedState
	err := r.store.transaction(ctx, func(tx *sql.Tx) error {
		var err error
		state, err = r.store.load(ctx, tx, false)
		return err
	})
	if err != nil {
		return migrate.Status{}, err
	}
	return r.catalog.status(state.Payload)
}

func (c *Catalog) status(p journalPayload) (migrate.Status, error) {
	if err := c.verifyApplied(p.Applied); err != nil {
		return migrate.Status{}, err
	}
	n := len(p.Applied)
	claim := p.Pending
	if claim != nil && claim.Direction == migrate.Up {
		if err := c.verifyEntry(n, claim.Version, claim.Checksum, claim.Table); err != nil {
			return migrate.Status{}, err
		}
	}
	status := migrate.Status{Dirty: claim != nil, Migrations: make([]migrate.Info, len(c.entries))}
	if n > 0 {
		status.Current = p.Applied[n-1].Version
	}
	for i, entry := range c.entries {
		info := migrate.Info{Migration: entry.metadata}
		switch {
		case claim != nil && entry.metadata.Version == claim.Version:
			info.State = migrate.StateFailed
		case i < n:
			info.State = migrate.StateApplied
		default:
			info.State = migrate.StatePending
			status.Pending++
		}
		status.Migrations[i] = info
	}
	return status, nil
}
