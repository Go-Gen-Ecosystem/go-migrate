// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cockroachdb

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"math"

	migrate "github.com/go-gen-ecosystem/go-migrate"
)

// Runner applies one reviewed table migration at a time. The caller owns db.
// All connections must point to the same CockroachDB logical cluster and database.
type Runner struct {
	store   storage
	catalog *Catalog
}

// NewRunner binds the catalog to an explicit schema. A nil catalog permits
// bootstrap, inspection and recovery when the migration files are unavailable.
func NewRunner(db *sql.DB, schema string, catalog *Catalog) (*Runner, error) {
	if db == nil || !userSchema(schema) {
		return nil, migrate.ErrInvalidArgument
	}
	return &Runner{store: storage{db: db, schema: schema}, catalog: catalog}, nil
}

// Initialize provisions the permanent coordinator in an existing schema.
func (r *Runner) Initialize(ctx context.Context) error {
	if r == nil || ctx == nil {
		return migrate.ErrInvalidArgument
	}
	return r.store.initialize(ctx)
}

func (r *Runner) prepare(ctx context.Context, tx *sql.Tx, st storedState, dir migrate.Direction) (Plan, objectEvidence, error) {
	entry, err := selectStep(r.catalog, st, dir)
	if err != nil {
		return Plan{}, objectEvidence{}, err
	}
	var actual objectEvidence
	if entry != nil {
		actual, err = r.store.object(ctx, tx, entry.up.Table)
		if err != nil {
			return Plan{}, objectEvidence{}, err
		}
	}
	plan, err := buildPlan(entry, st, dir, r.store.schema, actual)
	return plan, actual, err
}

// Plan reads the current coordinator revision and physical table evidence
// in one serializable snapshot. It returns an empty Version for a no-op.
func (r *Runner) Plan(ctx context.Context, dir migrate.Direction) (Plan, error) {
	if r == nil || r.catalog == nil || ctx == nil || (dir != migrate.Up && dir != migrate.Down) {
		return Plan{}, migrate.ErrInvalidArgument
	}
	var plan Plan
	err := r.store.transaction(ctx, func(tx *sql.Tx) error {
		st, err := r.store.load(ctx, tx, false)
		if err != nil {
			return err
		}
		plan, _, err = r.prepare(ctx, tx, st, dir)
		return err
	})
	if err != nil {
		return Plan{}, err
	}
	return plan, nil
}

// Execute reserves the approved revision before dispatching DDL. A separate
// transaction verifies the committed catalog before publishing history. A
// failure after reservation leaves an operator-inspectable claim. This
// method never resends a statement after a retry or an ambiguous commit.
func (r *Runner) Execute(ctx context.Context, dir migrate.Direction, approvedID string) (Plan, error) {
	if r == nil || r.catalog == nil || ctx == nil || (dir != migrate.Up && dir != migrate.Down) {
		return Plan{}, migrate.ErrInvalidArgument
	}
	if len(approvedID) != 64 {
		return Plan{}, migrate.ErrPlanChanged
	}
	var plan Plan
	var claim claimRecord
	err := r.store.transaction(ctx, func(tx *sql.Tx) error {
		st, err := r.store.load(ctx, tx, true)
		if err != nil {
			return err
		}
		candidate, before, err := r.prepare(ctx, tx, st, dir)
		if err != nil {
			if errors.Is(err, migrate.ErrNotEnoughApplied) || errors.Is(err, migrate.ErrIrreversible) {
				return errors.Join(migrate.ErrPlanChanged, err)
			}
			return err
		}
		if candidate.ID != approvedID {
			return migrate.ErrPlanChanged
		}
		plan = candidate
		if plan.Version == "" {
			return nil
		}
		if st.Revision > math.MaxInt64-4 {
			return fmt.Errorf("coordinator revision exhausted: %w", ErrControlState)
		}
		var token [16]byte
		if _, err := rand.Read(token[:]); err != nil {
			return err
		}
		claim = claimRecord{Token: hex.EncodeToString(token[:]), Target: st.Target, Epoch: st.Epoch, Phase: "claimed",
			Version: plan.Version, Checksum: plan.Checksum, Table: plan.Table, SQL: plan.SQL, Direction: dir, Before: before}
		next := st.Payload
		next.Pending = &claim
		return r.store.save(ctx, tx, st, next)
	})
	if err != nil {
		if claim.Token != "" && errors.Is(err, migrate.ErrCommitOutcomeUnknown) {
			err = errors.Join(pendingClaimError{}, err)
		}
		return Plan{}, err
	}
	if plan.Version == "" {
		return plan, nil
	}
	if err := r.dispatch(ctx, claim); err != nil {
		return Plan{}, afterReservation(err)
	}
	if err := r.Resume(ctx, claim.Token); err != nil {
		return Plan{}, afterReservation(err)
	}
	return plan, nil
}

func afterReservation(err error) error {
	// A reviewed operator can cancel the reservation before dispatch. Once
	// our token no longer owns it, that race does not imply a dirty journal.
	if errors.Is(err, migrate.ErrPlanChanged) {
		return err
	}
	if errors.Is(err, migrate.ErrDirty) {
		return err
	}
	return errors.Join(pendingClaimError{}, err)
}

func (r *Runner) dispatch(ctx context.Context, claim claimRecord) error {
	return r.store.transaction(ctx, func(tx *sql.Tx) error {
		st, err := r.store.load(ctx, tx, true)
		if err != nil {
			return err
		}
		pending := st.Payload.Pending
		if pending == nil || *pending != claim || st.Target != claim.Target || st.Epoch != claim.Epoch {
			return migrate.ErrPlanChanged
		}
		// A real write conflicts with cancellation even if the SQL row lock
		// is lost during a lease transfer. Both writes belong to this tx.
		if err := r.store.fence(ctx, tx, st); err != nil {
			return err
		}
		st.Revision++
		before, err := r.store.object(ctx, tx, claim.Table)
		if err != nil {
			return err
		}
		if before != claim.Before {
			return errors.Join(pendingClaimError{}, migrate.ErrPlanChanged)
		}
		if _, err := tx.ExecContext(ctx, claim.SQL); err != nil {
			return err
		}
		after, err := r.store.object(ctx, tx, claim.Table)
		if err != nil {
			return err
		}
		if (claim.Direction == migrate.Up && after.OID == 0) || (claim.Direction == migrate.Down && after != (objectEvidence{})) {
			return fmt.Errorf("DDL produced unexpected table metadata: %w", ErrControlState)
		}
		claim.Phase, claim.After = "executed", after
		next := st.Payload
		next.Pending = &claim
		return r.store.save(ctx, tx, st, next)
	})
}
