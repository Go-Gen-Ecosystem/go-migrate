// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package spanner

import (
	"context"
	"errors"
	"time"

	migrate "github.com/go-gen-ecosystem/go-migrate"
)

// ClaimStatus exposes the exact durable request and a nonblocking operation
// observation. Unknown is returned together with an error and the durable status;
// neither result alone authorizes resubmission. InspectClaim never changes state.
type ClaimStatus struct {
	PlanID, OperationID, Version, Table, SQL, Warning, Marker string
	Direction                                                 migrate.Direction
	Mode                                                      OwnershipMode
	State                                                     DDLState
	CommitTimes                                               []time.Time
}

func describeClaim(c *claimRecord) *ClaimStatus {
	if c == nil {
		return nil
	}
	return &ClaimStatus{PlanID: c.Plan.ID, OperationID: c.OperationID, Version: c.Plan.Version, Table: c.Plan.Table, SQL: c.Plan.SQL, Warning: c.Plan.Warning, Marker: c.Marker, Direction: c.Plan.Direction, Mode: c.Plan.Mode, State: Unknown}
}

// InspectClaim works without a catalog. It never waits, submits DDL or finalizes
// history. A missing/unverified operation retains its status and a Dirty error.
func (r *Runner) InspectClaim(ctx context.Context) (*ClaimStatus, error) {
	ctx, cancel, err := boundedContext(ctx)
	if err != nil {
		return nil, err
	}
	defer cancel()
	snap, _, payload, err := r.load(ctx)
	if err != nil {
		return nil, err
	}
	claim := payload.Pending
	if claim == nil {
		return nil, nil
	}
	status := describeClaim(claim)
	report, err := r.backend.Inspect(ctx, claim.OperationID, []string{claim.Plan.SQL})
	if err != nil {
		return status, errors.Join(pendingClaimError{}, err)
	}
	status.State = report.State
	status.CommitTimes = append([]time.Time(nil), report.CommitTimes...)
	if report.State == Unknown {
		return status, errors.Join(pendingClaimError{}, ErrOperationUnverified)
	}
	if report.State == Complete {
		if len(report.CommitTimes) != 1 {
			return status, errors.Join(pendingClaimError{}, ErrOperationUnverified)
		}
		if err := verifyAfter(snap, payload, claim); err != nil {
			return status, errors.Join(pendingClaimError{}, err)
		}
	}
	return status, nil
}

// Resume works without local files and only records a positively completed
// named operation plus its expected physical schema. It never replays DDL.
// Pending, failed, missing or changed evidence leaves the durable claim intact.
func (r *Runner) Resume(ctx context.Context) error {
	ctx, cancel, err := boundedContext(ctx)
	if err != nil {
		return err
	}
	defer cancel()
	_, _, payload, err := r.load(ctx)
	if err != nil {
		return err
	}
	if payload.Pending == nil {
		return nil
	}
	claim := payload.Pending
	report, err := r.backend.Inspect(ctx, claim.OperationID, []string{claim.Plan.SQL})
	if err != nil {
		return errors.Join(pendingClaimError{}, err)
	}
	if report.State != Complete || len(report.CommitTimes) != 1 {
		return pendingClaimError{}
	}
	return r.finish(ctx, claim)
}

func (r *Runner) finish(ctx context.Context, expected *claimRecord) error {
	snap, state, payload, err := r.load(ctx)
	if err != nil {
		return err
	}
	if payload.LastPlanID == expected.Plan.ID {
		return nil
	}
	if payload.Pending == nil || payload.Pending.Plan.ID != expected.Plan.ID || payload.Pending.OperationID != expected.OperationID {
		return migrate.ErrPlanChanged
	}
	claim := payload.Pending
	// The final evidence is fresh and tied to the same immutable operation+SQL.
	report, err := r.backend.Inspect(ctx, claim.OperationID, []string{claim.Plan.SQL})
	if err != nil {
		return err
	}
	if report.State != Complete || len(report.CommitTimes) != 1 {
		return pendingClaimError{}
	}
	if err := verifyAfter(snap, payload, claim); err != nil {
		return err
	}
	next := completedPayload(payload, claim)
	raw, err := marshalPayload(next)
	if err != nil {
		return err
	}
	stored, err := r.backend.CompareAndSwap(ctx, state, raw)
	if err != nil {
		if errors.Is(err, migrate.ErrPlanChanged) {
			_, _, current, loadErr := r.load(ctx)
			if loadErr == nil && current.LastPlanID == claim.Plan.ID {
				return nil
			}
		}
		return err
	}
	if stored.Epoch != state.Epoch || stored.Generation != state.Generation+1 {
		return ErrControlState
	}
	final, err := readPayload(stored, payload.Target, payload.Incarnation)
	if err != nil || final.LastPlanID != claim.Plan.ID || final.Pending != nil {
		if err != nil {
			return err
		}
		return ErrControlState
	}
	return nil
}
