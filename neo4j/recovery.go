// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package neo4j

import (
	"context"
	"errors"

	migrate "github.com/go-gen-ecosystem/go-migrate"
)

// CancelClaim fences one specifically named unresolved claim without running
// its application statement. The cancellation and original execution compete
// on the same strict predecessor DROP. History is canceled only after the
// distinct cancellation witness and unchanged precondition are proved together.
// A committed original successor must be recovered with Resume instead.
func (r *Runner) CancelClaim(ctx context.Context, token string) error {
	if err := r.validControl(ctx); err != nil {
		return err
	}
	if !witnessToken.MatchString(token) {
		return migrate.ErrInvalidArgument
	}
	var state controlState
	var event journalEvent
	var evidence *ClaimStatus
	alreadyCanceled, matched := false, false
	err := r.graph.read(ctx, func(tx graphTx, target string) error {
		var err error
		state, err = readControl(ctx, tx, target, false)
		if err != nil {
			return err
		}
		if err := validateMarkers(ctx, tx, state); err != nil {
			return err
		}
		// Repeating a completed cancellation is read-only, even when a later
		// claim is active. A stale token can never select that later claim.
		if recorded := state.termination(token); recorded != nil {
			if recorded.Kind != "cancel" {
				return migrate.ErrPlanChanged
			}
			alreadyCanceled = true
			return nil
		}
		claim := state.pending()
		if claim == nil || claim.Token != token {
			return migrate.ErrPlanChanged
		}
		event, matched = *claim, true
		evidence, err = claimEvidence(ctx, tx, state.Identity, event)
		return err
	})
	if err != nil {
		if matched {
			return unresolved(err)
		}
		return err
	}
	if alreadyCanceled {
		return nil
	}
	cancellation := cancellationToken(state.Identity, token)
	if evidence.Witness {
		return unresolved(migrate.ErrPlanChanged)
	}
	if evidence.CancellationWitness {
		if !evidence.CancellationReady {
			return unresolved(ErrControlState)
		}
		return r.completeCancellation(ctx, state.Identity, event)
	}
	if !evidence.PredecessorExists {
		return unresolved(ErrControlState)
	}
	err = r.graph.write(ctx, func(tx graphTx, target string) error {
		if target != event.Target {
			return migrate.ErrPlanChanged
		}
		return cancelWitness(ctx, tx, event.Predecessor, event.Token, cancellation, event.Statement, event.Before)
	})
	if err != nil {
		if !errors.Is(err, migrate.ErrCommitOutcomeUnknown) && ctx.Err() == nil {
			// Another cancellation may have won the same fence. Only its exact
			// positive marker can make this failed contender idempotently succeed.
			if verified := r.finishClaim(ctx, state.Identity, event, "cancel"); verified == nil {
				return nil
			}
		}
		return unresolved(err)
	}
	return r.completeCancellation(ctx, state.Identity, event)
}

func (r *Runner) completeCancellation(ctx context.Context, identity string, event journalEvent) error {
	if err := r.finishClaim(ctx, identity, event, "cancel"); err != nil {
		return unresolved(err)
	}
	return nil
}
