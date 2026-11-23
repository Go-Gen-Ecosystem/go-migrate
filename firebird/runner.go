// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package firebird

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"slices"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/nakagami/firebirdsql"
)

// ErrDatabase identifies a database operation failure. The original driver
// message can contain connection or SQL values and is excluded from the error.
var ErrDatabase = errors.New("database operation failed on Firebird")

// ErrCoordinatorBusy means this transaction could not acquire the journal
// lock. No application DDL was dispatched. A competing run can still commit.
var ErrCoordinatorBusy = errors.New("migration coordinator is busy on Firebird")

// Runner executes one approved table change per transaction. The caller owns
// the pool. Each connection must lead to the same writable Firebird 5 database.
type Runner struct {
	db      *sql.DB
	catalog *Catalog
}

// NewRunner binds a catalog to a database pool. A nil catalog permits
// initialization and receipt lookup when the original source is unavailable.
func NewRunner(db *sql.DB, catalog *Catalog) (*Runner, error) {
	if db == nil {
		return nil, migrate.ErrInvalidArgument
	}
	return &Runner{db: db, catalog: catalog}, nil
}

// Initialize provisions or checks the migration journal on the selected database.
func (r *Runner) Initialize(ctx context.Context) error {
	if r == nil || r.db == nil || ctx == nil {
		return migrate.ErrInvalidArgument
	}
	return initializeJournal(ctx, r.db)
}

// Plan previews the next step and its target-bound ID in one snapshot.
func (r *Runner) Plan(ctx context.Context, dir migrate.Direction) (Plan, error) {
	if !r.canPlan(ctx, dir) {
		return Plan{}, migrate.ErrInvalidArgument
	}
	var plan Plan
	err := withTransaction(ctx, r.db, sql.LevelRepeatableRead, false, func(tx *sql.Tx) error {
		st, err := loadJournal(ctx, tx, false)
		if err != nil {
			return err
		}
		plan, _, _, err = r.prepare(ctx, tx, st, dir, false)
		return err
	})
	if err != nil {
		return Plan{}, err
	}
	return plan, nil
}

// Execute checks the approval while holding the journal's write lock. The DDL,
// revision and receipt commit in one transaction. A lost commit reply returns
// migrate.ErrCommitOutcomeUnknown. Receipt looks up subsequent evidence for
// that approval. Execute never resubmits a failed transaction.
func (r *Runner) Execute(ctx context.Context, dir migrate.Direction, approvedID string) (Plan, error) {
	if !r.canPlan(ctx, dir) {
		return Plan{}, migrate.ErrInvalidArgument
	}
	if !validDigest(approvedID) {
		return Plan{}, migrate.ErrPlanChanged
	}
	isolation := sql.LevelReadCommitted
	if dir == migrate.Down {
		// Holding the relation alone prevents replacement but still admits
		// concurrent ALTER and CREATE INDEX. Table stability also protects
		// the metadata we read until the approved DROP and receipt commit.
		isolation = sql.LevelSerializable
	}
	var plan Plan
	err := withTransaction(ctx, r.db, isolation, true, func(tx *sql.Tx) error {
		st, err := loadJournal(ctx, tx, true)
		if err != nil {
			return err
		}
		candidate, entry, before, err := r.prepare(ctx, tx, st, dir, true)
		if err != nil {
			if errors.Is(err, migrate.ErrIrreversible) || errors.Is(err, migrate.ErrNotEnoughApplied) {
				return errors.Join(migrate.ErrPlanChanged, err)
			}
			return err
		}
		if entry == nil || candidate.ID != approvedID {
			return migrate.ErrPlanChanged
		}
		if _, err := tx.ExecContext(ctx, candidate.SQL); err != nil {
			return databaseError(ctx, err)
		}
		after, err := readObject(ctx, tx, candidate.Table)
		if err != nil {
			return err
		}
		witness := before
		if dir == migrate.Up {
			if !validDigest(after.Incarnation) || !validDigest(after.Shape) || !after.matchesCreate(entry.up) {
				return fmt.Errorf("created table differs from the approved definition: %w", ErrEvidence)
			}
			witness = after
		} else if after.Exists {
			return fmt.Errorf("table still exists after DROP: %w", ErrEvidence)
		}
		row := Receipt{Revision: st.Revision + 1, Direction: dir, Version: candidate.Version, Checksum: candidate.Checksum,
			Table: candidate.Table, Incarnation: witness.Incarnation, Shape: witness.Shape, PlanID: approvedID}
		if err := appendReceipt(ctx, tx, st, row); err != nil {
			return err
		}
		plan = candidate
		return nil
	})
	if err != nil {
		return Plan{}, err
	}
	return plan, nil
}

// Receipt reads the immutable history entry for an approved ID, including
// after a later rollback. A false result means the receipt was absent in this
// snapshot. A migration still attempting to commit may become visible later.
func (r *Runner) Receipt(ctx context.Context, planID string) (Receipt, bool, error) {
	if r == nil || r.db == nil || ctx == nil || !validDigest(planID) {
		return Receipt{}, false, migrate.ErrInvalidArgument
	}
	var row Receipt
	var found bool
	err := withTransaction(ctx, r.db, sql.LevelRepeatableRead, false, func(tx *sql.Tx) error {
		state, err := loadJournalHeader(ctx, tx, false)
		if err != nil {
			return err
		}
		row, found, err = queryReceipt(ctx, tx, planID)
		if err == nil && found && row.Revision > state.Revision {
			return ErrControlState
		}
		return err
	})
	if err != nil {
		return Receipt{}, false, err
	}
	return row, found, nil
}

func (r *Runner) canPlan(ctx context.Context, dir migrate.Direction) bool {
	return r != nil && r.db != nil && r.catalog != nil && ctx != nil && (dir == migrate.Up || dir == migrate.Down)
}

func (r *Runner) prepare(ctx context.Context, tx *sql.Tx, st journalState, dir migrate.Direction, executing bool) (Plan, *catalogEntry, objectState, error) {
	entry, err := nextEntry(r.catalog, st, dir)
	if err != nil {
		return Plan{}, nil, objectState{}, err
	}
	var actual objectState
	if entry != nil {
		if executing && dir == migrate.Down {
			if err := pinDropRelation(ctx, tx, entry.down.Table); err != nil {
				return Plan{}, nil, objectState{}, err
			}
		}
		actual, err = readObject(ctx, tx, entry.up.Table)
		if err != nil {
			return Plan{}, nil, objectState{}, err
		}
	}
	plan, err := buildPlan(entry, st, dir, actual)
	return plan, entry, actual, err
}

// A Firebird transaction retains an interest in the relations its statements
// use. Reference the application table before checking its physical identity.
// Metadata queries alone only reference the system catalog. name comes from
// the immutable catalog and cannot contain a quote.
func pinDropRelation(ctx context.Context, tx *sql.Tx, name string) error {
	var unused int
	err := tx.QueryRowContext(ctx, `SELECT FIRST 0 1 FROM "`+name+`"`).Scan(&unused)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err == nil {
		return ErrEvidence
	}
	var fb *firebirdsql.FbError
	if errors.As(err, &fb) && fb != nil && slices.Contains(fb.GDSCodes, firebirdsql.ISCDsqlRelationErr) {
		return migrate.ErrPlanChanged
	}
	return databaseError(ctx, err)
}

// Explicit transactions also scope metadata reads. Autocommit on the stock
// driver can retain a metadata transaction on a reused pooled connection.
func withTransaction(ctx context.Context, db *sql.DB, isolation sql.IsolationLevel, writes bool, op func(*sql.Tx) error) error {
	conn, err := db.Conn(ctx)
	if err != nil {
		return databaseError(ctx, err)
	}
	discard := false
	defer func() {
		if discard {
			// A driver may return EOF without invalidating its connection.
			// A subsequent receipt lookup must get a fresh server session.
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
		_ = conn.Close()
	}()
	// firebirdsql maps ReadOnly to READ COMMITTED even when the caller asks
	// for a snapshot. Keep repeatable-read metadata checks on one snapshot.
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{Isolation: isolation})
	if err != nil {
		discard = true
		return databaseError(ctx, err)
	}
	defer func() {
		if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
			discard = true
		}
	}()
	if err := op(tx); err != nil {
		// firebirdsql can retain a prepared handle after a query fails.
		// Closing the attachment releases its remaining metadata locks.
		discard = errors.Is(err, ErrDatabase)
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		discard = true
		cause := databaseError(ctx, err)
		if writes {
			return errors.Join(migrate.ErrCommitOutcomeUnknown, cause)
		}
		return cause
	}
	return nil
}

func databaseError(ctx context.Context, err error) error {
	if canceled := ctx.Err(); canceled != nil {
		return errors.Join(ErrDatabase, canceled)
	}
	for _, cause := range []error{context.Canceled, context.DeadlineExceeded} {
		if errors.Is(err, cause) {
			return errors.Join(ErrDatabase, cause)
		}
	}
	var fb *firebirdsql.FbError
	if errors.As(err, &fb) && fb != nil && len(fb.GDSCodes) > 0 {
		return fmt.Errorf("%w (SQLCODE %d, GDS %d)", ErrDatabase, fb.SQLCode, fb.GDSCodes[0])
	}
	return ErrDatabase
}
