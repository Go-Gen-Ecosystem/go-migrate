// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package firebird

import (
	"context"
	"database/sql"

	migrate "github.com/go-gen-ecosystem/go-migrate"
)

// Status compares the catalog with committed receipts in one snapshot.
// Validate additionally checks the physical tables against those receipts.
func (r *Runner) Status(ctx context.Context) (migrate.Status, error) {
	var applied int
	err := r.inspectCatalog(ctx, func(_ *sql.Tx, state journalState, _ *catalogEntry) error {
		applied = len(state.Applied)
		return nil
	})
	if err != nil {
		return migrate.Status{}, err
	}
	status := migrate.Status{Pending: len(r.catalog.entries) - applied, Migrations: make([]migrate.Info, len(r.catalog.entries))}
	if applied > 0 {
		status.Current = r.catalog.entries[applied-1].metadata.Version
	}
	for i := range r.catalog.entries {
		state := migrate.StatePending
		if i < applied {
			state = migrate.StateApplied
		}
		status.Migrations[i] = migrate.Info{Migration: r.catalog.entries[i].metadata, State: state}
	}
	return status, nil
}

// Validate checks the installed catalog prefix and the physical identity and
// definition of every applied table. The next pending table must be absent.
// All checks run in the same snapshot and leave the database untouched.
func (r *Runner) Validate(ctx context.Context) error {
	return r.inspectCatalog(ctx, func(tx *sql.Tx, state journalState, next *catalogEntry) error {
		for _, row := range state.Applied {
			actual, err := readObject(ctx, tx, row.Table)
			if err != nil {
				return err
			}
			if err := row.checkTable(actual); err != nil {
				return err
			}
		}
		if next != nil {
			actual, err := readObject(ctx, tx, next.up.Table)
			if err != nil {
				return err
			}
			return next.checkAvailable(actual)
		}
		return nil
	})
}

func (r *Runner) inspectCatalog(ctx context.Context, inspect func(*sql.Tx, journalState, *catalogEntry) error) error {
	if !r.canPlan(ctx, migrate.Up) {
		return migrate.ErrInvalidArgument
	}
	return withTransaction(ctx, r.db, sql.LevelRepeatableRead, false, func(tx *sql.Tx) error {
		state, err := loadJournal(ctx, tx, false)
		if err != nil {
			return err
		}
		next, err := nextEntry(r.catalog, state, migrate.Up)
		if err != nil {
			return err
		}
		return inspect(tx, state, next)
	})
}
