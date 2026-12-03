// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package ql

import (
	"context"
	"errors"
	"sync"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/fieldhash"
	engine "modernc.org/ql"
)

var (
	// ErrConfig means the local filename is invalid or its identity changed.
	ErrConfig = errors.New("invalid QL local file configuration or changed file identity")
	// ErrUnsupportedFormat rejects format2 before native recovery can mutate it.
	// Pinned upstream format2 cannot recover an interrupted precommit WAL.
	ErrUnsupportedFormat = errors.New("this driver supports QL file format 1 only. Preserve the format 2 database and its WAL")
	// ErrDatabase identifies a redacted native engine or storage failure.
	ErrDatabase = errors.New("QL database operation failed")
	// ErrControlState means the migration journal is missing or inconsistent.
	ErrControlState = errors.New("invalid or missing QL migration journal")
	// ErrEvidence means the recorded table definition or ownership changed.
	ErrEvidence = errors.New("QL table ownership or definition could not be verified")
)

// Runner owns a file-backed QL format1 handle. Format2 is rejected before native
// open because its pinned upstream WAL fails precommit crash recovery.
// Concurrent Runners for one canonical filename share one private native handle
// and a cancellable gate.
// Upstream's exclusive file lock excludes independent processes. Hard links and
// final symlinks are unsupported. Exclude filesystem replacement and independent
// schema/control writers; copied identical markers do not establish identity.
//
// Native QL operations are synchronous: context is checked around each operation
// and during row iteration, but cannot preempt an in-flight native call.
type Runner struct {
	mu      sync.RWMutex
	store   *sharedStore
	catalog *Catalog
	closed  bool
}

// Open opens a valid existing QL format1 file or exclusively creates a new one.
// It never provisions migration history automatically. Existing empty files are
// rejected. A nil catalog permits Initialize and Receipt only.
func Open(ctx context.Context, filename string, catalog *Catalog) (*Runner, error) {
	return openRunner(ctx, filename, catalog, true)
}

// OpenExisting never creates a missing file, including a deletion race between
// validation and the actual descriptor open. It also rejects empty files before
// the native engine can initialize them.
func OpenExisting(ctx context.Context, filename string, catalog *Catalog) (*Runner, error) {
	return openRunner(ctx, filename, catalog, false)
}

func openRunner(ctx context.Context, filename string, catalog *Catalog, create bool) (*Runner, error) {
	if ctx == nil {
		return nil, ErrConfig
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	store, err := acquireStore(ctx, filename, create)
	if err != nil {
		return nil, err
	}
	return &Runner{store: store, catalog: catalog}, nil
}

// Close releases this Runner; the final owner closes the native file and WAL.
func (r *Runner) Close() error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil
	}
	r.closed = true
	if r.store == nil {
		return nil
	}
	return releaseStore(r.store)
}

func dbError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return errors.Join(ErrDatabase, ctx.Err())
	}
	if errors.Is(err, context.Canceled) {
		return errors.Join(ErrDatabase, context.Canceled)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return errors.Join(ErrDatabase, context.DeadlineExceeded)
	}
	return ErrDatabase
}

func (r *Runner) operation(ctx context.Context, writes, needsCatalog bool, op func(*nativeTx) error) (result error) {
	if r == nil || ctx == nil {
		return migrate.ErrInvalidArgument
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.closed || r.store == nil || needsCatalog && r.catalog == nil {
		return migrate.ErrInvalidArgument
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case r.store.gate <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-r.store.gate }()
	if r.store.poisoned.Load() {
		return ErrDatabase
	}
	if err := r.store.verifyFile(); err != nil {
		return err
	}
	tx := &nativeTx{ctx: ctx, store: r.store}
	if !writes {
		return op(tx)
	}
	tx.native = engine.NewRWCtx()
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, _, err := r.store.db.Run(tx.native, "BEGIN TRANSACTION;"); err != nil {
		return dbError(ctx, err)
	}
	finished := false
	defer func() {
		if !finished {
			// Each Run call starts at our already-open outer level. QL's
			// automatic statement rollback preserves that outer transaction.
			_, _, err := r.store.db.Run(tx.native, "ROLLBACK;")
			if err != nil {
				r.store.poisoned.Store(true)
				result = errors.Join(result, ErrDatabase)
			}
		}
	}()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := op(tx); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// QL consumes the outer level even if its underlying storage commit fails.
	// Do not issue a second ROLLBACK into an already-consumed transaction.
	finished = true
	_, _, err := r.store.db.Run(tx.native, "COMMIT;")
	if err != nil {
		r.store.poisoned.Store(true) // force all owners to Close before fresh recovery
		if tx.dirty {
			return errors.Join(migrate.ErrCommitOutcomeUnknown, dbError(ctx, err))
		}
		return dbError(ctx, err)
	}
	return nil
}

// Initialize explicitly provisions or validates the two-table journal. A
// partially present or foreign migration namespace is never adopted.
func (r *Runner) Initialize(ctx context.Context) error {
	return r.operation(ctx, true, false, func(tx *nativeTx) error { return initializeStore(tx, r.target()) })
}

func (r *Runner) target() string {
	return fieldhash.Sum("go-migrate/ql/file/v1", storeKey(r.store.path))
}

// Plan returns one exact target-bound next step without changing the database.
func (r *Runner) Plan(ctx context.Context, dir migrate.Direction) (Plan, error) {
	var plan Plan
	err := r.operation(ctx, false, true, func(tx *nativeTx) error {
		state, err := loadStore(tx, r.target(), "")
		if err != nil {
			return err
		}
		plan, _, err = r.prepare(tx, state, dir)
		return err
	})
	if err != nil {
		return Plan{}, err
	}
	return plan, nil
}

// Execute validates approval and all physical evidence while owning one native
// transaction, then commits DDL, revision, hash-chain event and receipt together.
// It never retries. An uncertain native commit requires Close/reopen before a
// receipt can be inspected from recovered disk state.
func (r *Runner) Execute(ctx context.Context, dir migrate.Direction, approvedID string) (Plan, error) {
	if !validDigest(approvedID) {
		return Plan{}, migrate.ErrPlanChanged
	}
	var plan Plan
	err := r.operation(ctx, true, true, func(tx *nativeTx) error {
		var err error
		plan, err = r.executeTx(tx, dir, approvedID)
		return err
	})
	if err != nil {
		return Plan{}, err
	}
	return plan, nil
}

// executeTx is the one production composition used inside the owned outer
// transaction. Commit remains operation's responsibility.
func (r *Runner) executeTx(tx *nativeTx, dir migrate.Direction, approvedID string) (Plan, error) {
	if !validDigest(approvedID) {
		return Plan{}, migrate.ErrPlanChanged
	}
	state, err := loadStore(tx, r.target(), "")
	if err != nil {
		return Plan{}, err
	}
	candidate, entry, err := r.prepare(tx, state, dir)
	if err != nil {
		if errors.Is(err, migrate.ErrNotEnoughApplied) || errors.Is(err, migrate.ErrIrreversible) {
			return Plan{}, errors.Join(migrate.ErrPlanChanged, err)
		}
		return Plan{}, err
	}
	if candidate.ID != approvedID {
		return Plan{}, migrate.ErrPlanChanged
	}
	if entry == nil {
		return candidate, nil
	}
	if err := tx.exec(candidate.SQL); err != nil {
		return Plan{}, err
	}
	actual, err := readObject(tx, candidate.Table)
	if err != nil {
		return Plan{}, err
	}
	if dir == migrate.Up {
		if !actual.Exists || actual.Shape != candidate.Shape {
			return Plan{}, ErrEvidence
		}
	} else if actual.Exists {
		return Plan{}, ErrEvidence
	}
	if err := appendStore(tx, state, candidate); err != nil {
		return Plan{}, err
	}
	return candidate, nil
}

// Receipt establishes positive commit evidence scoped to this file and current
// journal instance. found=false is inconclusive, never proof of rollback.
func (r *Runner) Receipt(ctx context.Context, approvedID string) (Receipt, bool, error) {
	if !validDigest(approvedID) {
		return Receipt{}, false, migrate.ErrInvalidArgument
	}
	var receipt Receipt
	found := false
	err := r.operation(ctx, false, false, func(tx *nativeTx) error {
		state, err := loadStore(tx, r.target(), approvedID)
		if err != nil {
			return err
		}
		if state.Found != nil {
			receipt = *state.Found
			found = true
		}
		return nil
	})
	return receipt, found, err
}

// Status verifies source and durable journal history, independently of physical
// Validate. Atomic failures leave no partial application event.
func (r *Runner) Status(ctx context.Context) (migrate.Status, error) {
	var out migrate.Status
	err := r.operation(ctx, false, true, func(tx *nativeTx) error {
		state, err := loadStore(tx, r.target(), "")
		if err != nil {
			return err
		}
		if err := r.history(state); err != nil {
			return err
		}
		out.Migrations = make([]migrate.Info, 0, len(r.catalog.entries))
		for i, entry := range r.catalog.entries {
			info := migrate.Info{Migration: entry.metadata, State: migrate.StatePending}
			if i < len(state.Applied) {
				info.State = migrate.StateApplied
				out.Current = entry.metadata.Version
			} else {
				out.Pending++
			}
			out.Migrations = append(out.Migrations, info)
		}
		return nil
	})
	if err != nil {
		return migrate.Status{}, err
	}
	return out, nil
}

// Validate verifies source checksums and each installed table's definition and
// unique ownership index. Extra independently owned indexes block automatic DROP.
func (r *Runner) Validate(ctx context.Context) error {
	return r.operation(ctx, false, true, func(tx *nativeTx) error {
		state, err := loadStore(tx, r.target(), "")
		if err != nil {
			return err
		}
		if err := r.history(state); err != nil {
			return err
		}
		for _, row := range state.Applied {
			actual, err := readObject(tx, row.Table)
			if err != nil {
				return err
			}
			if !actual.Exists || actual.Shape != row.Shape {
				return errors.Join(migrate.ErrPlanChanged, ErrEvidence)
			}
		}
		return nil
	})
}
