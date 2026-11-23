// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package spanner

import (
	"context"
	"errors"
	"time"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/spannername"
	api "google.golang.org/api/spanner/v1"
)

// ErrControlState means the protected journal is missing, incompatible or corrupt.
var ErrControlState = errors.New("the Spanner migration journal is unavailable or inconsistent")

const maxJournalBytes = 2 << 20
const maxApplied = 10000

// Plan is one exact, reviewed GoogleSQL step. SQL includes the visible ownership
// marker in Marked mode. Warning must be shown during review. Reversible reflects
// the original installation policy, not just the existence of a Down file.
type Plan struct {
	ID          string            `json:"id"`
	Version     string            `json:"version"`
	Description string            `json:"description"`
	Source      string            `json:"source"`
	Checksum    string            `json:"checksum"`
	Table       string            `json:"table"`
	SQL         string            `json:"sql"`
	Target      string            `json:"target"`
	Warning     string            `json:"warning"`
	Revision    int64             `json:"revision"`
	Direction   migrate.Direction `json:"direction"`
	Mode        OwnershipMode     `json:"mode"`
	Reversible  bool              `json:"reversible"`
}

type serviceSnapshot struct {
	Database, Endpoint, Incarnation string
	DDL                             []string
}
type storedState struct {
	Epoch      string
	Generation int64
	Payload    []byte
}
type coordinatorBackend interface {
	Snapshot(context.Context) (serviceSnapshot, error)
	Load(context.Context) (storedState, error)
	Initialize(context.Context, []byte) (storedState, error)
	CompareAndSwap(context.Context, storedState, []byte) (storedState, error)
	Submit(context.Context, string, []string) error
	Inspect(context.Context, string, []string) (DDLReport, error)
}

// Runner coordinates one approved table step at a time. Spanner DDL is not
// atomic with journal writes or schema observations. All schema writers must
// cooperate with this journal or use an exclusive DDL administration window.
// The caller owns the service client; construction does not connect or write.
// A nil catalog permits only Initialize, InspectClaim and Resume.
type Runner struct {
	backend  coordinatorBackend
	database string
	catalog  *Catalog
}

// NewRunner binds a service endpoint/database to an optional immutable catalog.
// The caller owns the service/client lifetime. Its endpoint and transport must
// remain immutable while the runner is active; concurrent client mutation is unsupported.
func NewRunner(service *api.Service, database string, catalog *Catalog) (*Runner, error) {
	backend, err := newServiceBackend(service, database)
	if err != nil {
		return nil, err
	}
	return newRunner(backend, database, catalog)
}
func newRunner(backend coordinatorBackend, database string, catalog *Catalog) (*Runner, error) {
	if backend == nil || !spannername.ValidDatabase(database) || catalog != nil && catalog.mode.warning() == "" {
		return nil, migrate.ErrInvalidArgument
	}
	return &Runner{backend: backend, database: database, catalog: catalog}, nil
}
func boundedContext(ctx context.Context) (context.Context, context.CancelFunc, error) {
	if ctx == nil {
		return nil, nil, migrate.ErrInvalidArgument
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if _, ok := ctx.Deadline(); ok {
		bounded, cancel := context.WithCancel(ctx)
		return bounded, cancel, nil
	}
	bounded, cancel := context.WithTimeout(ctx, 30*time.Second)
	return bounded, cancel, nil
}

// Initialize explicitly provisions the protected journal. An already-existing
// empty or foreign control table is not adopted. Concurrent bootstrap may need
// a later retry after the winning creator publishes its genesis state.
func (r *Runner) Initialize(ctx context.Context) error {
	ctx, cancel, err := boundedContext(ctx)
	if err != nil {
		return err
	}
	defer cancel()
	if r == nil || r.backend == nil {
		return migrate.ErrInvalidArgument
	}
	snapshot, err := r.backend.Snapshot(ctx)
	if err != nil {
		return err
	}
	target, err := targetIdentity(snapshot, r.database)
	if err != nil {
		return err
	}
	payload := journalPayload{Format: 1, Target: target, Incarnation: snapshot.Incarnation, Applied: []installation{}}
	raw, err := encodePayload(payload)
	if err != nil {
		return err
	}
	stored, err := r.backend.Initialize(ctx, raw)
	if err != nil {
		return err
	}
	_, err = readPayload(stored, target, snapshot.Incarnation)
	return err
}

func (r *Runner) load(ctx context.Context) (serviceSnapshot, storedState, journalPayload, error) {
	var snap serviceSnapshot
	var stored storedState
	var payload journalPayload
	if r == nil || r.backend == nil {
		return snap, stored, payload, migrate.ErrInvalidArgument
	}
	snap, err := r.backend.Snapshot(ctx)
	if err != nil {
		return snap, stored, payload, err
	}
	target, err := targetIdentity(snap, r.database)
	if err != nil {
		return snap, stored, payload, err
	}
	stored, err = r.backend.Load(ctx)
	if err != nil {
		return snap, stored, payload, err
	}
	payload, err = readPayload(stored, target, snap.Incarnation)
	return snap, stored, payload, err
}

// Plan verifies source history and current schema, then previews one next Up or
// one last Down. It never reserves a claim. An empty Version is a no-op Up.
func (r *Runner) Plan(ctx context.Context, dir migrate.Direction) (Plan, error) {
	ctx, cancel, err := boundedContext(ctx)
	if err != nil {
		return Plan{}, err
	}
	defer cancel()
	if r == nil || r.catalog == nil || dir != migrate.Up && dir != migrate.Down {
		return Plan{}, migrate.ErrInvalidArgument
	}
	snap, state, payload, err := r.load(ctx)
	if err != nil {
		return Plan{}, err
	}
	return r.prepare(snap, state, payload, dir)
}

// Execute refreshes the approved plan, persists a unique operation identity by
// transactional CAS, rechecks the target/schema and dispatches exactly once.
// Pending operations are polled within the context bound; a lost response or
// unproved outcome retains a recovery-required claim. It never retries DDL.
func (r *Runner) Execute(ctx context.Context, dir migrate.Direction, approvedID string) (Plan, error) {
	ctx, cancel, err := boundedContext(ctx)
	if err != nil {
		return Plan{}, err
	}
	defer cancel()
	if r == nil || r.catalog == nil || !digestPattern.MatchString(approvedID) || dir != migrate.Up && dir != migrate.Down {
		return Plan{}, migrate.ErrInvalidArgument
	}
	snap, state, payload, err := r.load(ctx)
	if err != nil {
		return Plan{}, err
	}
	plan, err := r.prepare(snap, state, payload, dir)
	if err != nil {
		return Plan{}, errors.Join(migrate.ErrPlanChanged, err)
	}
	if plan.ID != approvedID {
		return Plan{}, migrate.ErrPlanChanged
	}
	if plan.Version == "" {
		return plan, nil
	}
	claim, err := claimFor(plan, state, payload)
	if err != nil {
		return Plan{}, err
	}
	payload.Pending = claim
	raw, err := marshalPayload(payload)
	if err != nil {
		return Plan{}, err
	}
	reserved, err := r.backend.CompareAndSwap(ctx, state, raw)
	if err != nil {
		if errors.Is(err, migrate.ErrCommitOutcomeUnknown) {
			return Plan{}, errors.Join(pendingClaimError{}, err)
		}
		return Plan{}, err
	}
	if _, err := readPayload(reserved, payload.Target, payload.Incarnation); err != nil {
		return Plan{}, errors.Join(pendingClaimError{}, err)
	}
	// A concurrent reconciler cannot authorize an old executor after it has moved
	// the journal. The same exact pending claim must still own the reservation.
	fresh, current, active, err := r.load(ctx)
	if err != nil {
		return Plan{}, errors.Join(pendingClaimError{}, err)
	}
	if current.Epoch != reserved.Epoch || current.Generation != reserved.Generation || active.Pending == nil || active.Pending.Plan.ID != plan.ID {
		return Plan{}, errors.Join(pendingClaimError{}, migrate.ErrPlanChanged)
	}
	if err := verifyBefore(fresh, active, claim); err != nil {
		return Plan{}, errors.Join(pendingClaimError{}, err)
	}
	if err := r.backend.Submit(ctx, claim.OperationID, []string{plan.SQL}); err != nil {
		return Plan{}, errors.Join(pendingClaimError{}, migrate.ErrCommitOutcomeUnknown, err)
	}
	report, err := waitDDL(ctx, func(ctx context.Context) (DDLReport, error) {
		return r.backend.Inspect(ctx, claim.OperationID, []string{plan.SQL})
	})
	if err != nil {
		return Plan{}, errors.Join(pendingClaimError{}, migrate.ErrCommitOutcomeUnknown, err)
	}
	if report.State != Complete || len(report.CommitTimes) != 1 {
		return Plan{}, pendingClaimError{}
	}
	if err := r.finish(ctx, claim); err != nil {
		return Plan{}, errors.Join(pendingClaimError{}, err)
	}
	return plan, nil
}

type pendingClaimError struct{}

func (pendingClaimError) Error() string {
	return "the Spanner claim remains unresolved; inspect its named operation and resume only after positive completion evidence"
}
func (pendingClaimError) Unwrap() error { return migrate.ErrDirty }

// waitDDL is shared with bootstrap: it only polls the same named operation.
func waitDDL(ctx context.Context, inspect func(context.Context) (DDLReport, error)) (DDLReport, error) {
	if ctx == nil || inspect == nil {
		return DDLReport{State: Unknown}, migrate.ErrInvalidArgument
	}
	delay := 50 * time.Millisecond
	for {
		if err := ctx.Err(); err != nil {
			return DDLReport{State: Unknown}, err
		}
		report, err := inspect(ctx)
		if err != nil || report.State != Pending {
			return report, err
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return DDLReport{State: Unknown}, ctx.Err()
		case <-timer.C:
		}
		delay = min(2*delay, time.Second)
	}
}
