// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cockroachdb

import (
	"context"
	"database/sql"
	"fmt"
	"slices"

	migrate "github.com/go-gen-ecosystem/go-migrate"
)

// Claim describes one durable reservation and the current physical evidence.
// Its token identifies the exact operation for operator recovery. Inspect
// again if either action fails because another transaction changed the state.
type Claim struct {
	Token, Phase, Version, Table, SQL string
	Direction                         migrate.Direction
	BeforeOID, AfterOID, ObservedOID  int64
	CanResume, CanCancel              bool
}

func inspect(st storedState, actual objectEvidence) (*Claim, error) {
	p := st.Payload.Pending
	if p == nil {
		return nil, nil
	}
	if p.Target != st.Target || p.Epoch != st.Epoch {
		return nil, migrate.ErrApprovalTarget
	}
	return &Claim{Token: p.Token, Phase: p.Phase, Version: p.Version, Table: p.Table, SQL: p.SQL, Direction: p.Direction,
		BeforeOID: p.Before.OID, AfterOID: p.After.OID, ObservedOID: actual.OID,
		CanResume: p.Phase == "executed" && actual == p.After,
		CanCancel: p.Phase == "claimed" && actual == p.Before}, nil
}

func (r *Runner) evidence(ctx context.Context, tx *sql.Tx, st storedState) (*Claim, error) {
	if st.Payload.Pending == nil {
		return nil, nil
	}
	actual, err := r.store.object(ctx, tx, st.Payload.Pending.Table)
	if err != nil {
		return nil, err
	}
	return inspect(st, actual)
}

// InspectClaim reports the unresolved claim. A nil claim means there is
// currently no reservation. Inspection uses only the coordinator and database.
func (r *Runner) InspectClaim(ctx context.Context) (*Claim, error) {
	if r == nil || ctx == nil {
		return nil, migrate.ErrInvalidArgument
	}
	var result *Claim
	err := r.store.transaction(ctx, func(tx *sql.Tx) error {
		st, err := r.store.load(ctx, tx, false)
		if err != nil {
			return err
		}
		result, err = r.evidence(ctx, tx, st)
		return err
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

const (
	resumed   = "resumed"
	cancelled = "cancelled"
)

// Resume publishes the history change only when the committed dispatch
// witness agrees with the current table identity and definition.
// It never replays application SQL.
func (r *Runner) Resume(ctx context.Context, expectedToken string) error {
	return r.resolve(ctx, expectedToken, resumed)
}

// CancelClaim releases an undispatched reservation whose original physical
// state is intact. The journal revision fences a delayed executor. Cancellation
// never rolls back a table or removes a recorded dispatch.
func (r *Runner) CancelClaim(ctx context.Context, expectedToken string) error {
	return r.resolve(ctx, expectedToken, cancelled)
}

func (r *Runner) resolve(ctx context.Context, token, action string) error {
	if r == nil || ctx == nil || len(token) != 32 {
		return migrate.ErrInvalidArgument
	}
	return r.store.transaction(ctx, func(tx *sql.Tx) error {
		st, err := r.store.load(ctx, tx, true)
		if err != nil {
			return err
		}
		if st.Payload.Pending == nil || st.Payload.Pending.Token != token {
			if st.Payload.ResolvedToken == token && st.Payload.Resolution == action {
				return nil
			}
			return migrate.ErrPlanChanged
		}
		status, err := r.evidence(ctx, tx, st)
		if err != nil {
			return err
		}
		next, err := resolveClaim(st.Payload, status, action)
		if err != nil {
			return err
		}
		return r.store.save(ctx, tx, st, next)
	})
}

func resolveClaim(payload journalPayload, status *Claim, action string) (journalPayload, error) {
	p := payload.Pending
	switch {
	case action == cancelled && status.CanCancel:
		// Only control state changes. No migration has been dispatched.
	case action == resumed && status.CanResume:
		if p.Direction == migrate.Up {
			record := appliedRecord{Version: p.Version, Checksum: p.Checksum, Table: p.Table, Object: p.After}
			payload.Applied = append(slices.Clip(payload.Applied), record)
		} else {
			// The journal validator binds a pending Down to this exact top row.
			payload.Applied = payload.Applied[:len(payload.Applied)-1]
		}
	default:
		return journalPayload{}, fmt.Errorf("committed witness and current table do not permit this recovery: %w", pendingClaimError{})
	}
	payload.ResolvedToken, payload.Resolution, payload.Pending = p.Token, action, nil
	return payload, nil
}
