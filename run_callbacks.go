// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package migrate

import (
	"context"
	"fmt"
	"slices"

	"github.com/go-gen-ecosystem/go-migrate/internal/history"
)

// RunCallbacksRepairKey is the repair target for an interrupted run-level
// SQL callback sequence. It is reserved and cannot be a migration version.
const RunCallbacksRepairKey = "C:run-callbacks"

// runCallbackGuard records risk across the entire Up, including errors in
// subsequent migrations. It shares their session, but never their transaction.
type runCallbackGuard struct {
	a      *applier
	s      *snapshot
	active bool
}

func (g *runCallbackGuard) run(ctx context.Context, event string) error {
	if !slices.ContainsFunc(g.a.cat.callbacks[event], func(cb callback) bool { return len(cb.stmts) != 0 }) {
		return nil
	}
	if !g.active {
		// Read the actual next rank: a failed nontransactional migration can
		// have inserted a dirty row without advancing the run's snapshot.
		marker := history.Record{Version: RunCallbacksRepairKey, Kind: history.KindCallbacks,
			Description: "run-level SQL callbacks", Script: event, InstalledBy: clip(g.a.opts.installedBy, maxDescription)}
		var rank int64
		if err := g.a.durableHistoryChange(ctx, func(q history.Querier) error {
			var err error
			rank, err = g.a.store.Insert(ctx, q, marker)
			return err
		}); err != nil {
			return fmt.Errorf("record recovery marker before %s: %w", event, err)
		}
		g.active = true
		g.s.nextRank = rank + 1
	} else if err := g.a.requireAutocommit(ctx); err != nil {
		// An error callback must not execute inside the failed migration's
		// abandoned transaction (or commit it as a side effect).
		return fmt.Errorf("before %s: %w", event, err)
	}
	if err := g.a.execCallbacks(ctx, g.a.conn, event, func() error {
		return g.a.lock.Fence(ctx, g.a.conn)
	}); err != nil {
		return err
	}
	if err := g.a.requireAutocommit(ctx); err != nil {
		return fmt.Errorf("after %s: %w", event, err)
	}
	return nil
}

func (g *runCallbackGuard) finish(ctx context.Context) error {
	if !g.active {
		return nil
	}
	if err := g.a.durableHistoryChange(ctx, func(q history.Querier) error {
		return g.a.store.DeleteFailed(ctx, q, RunCallbacksRepairKey)
	}); err != nil {
		return fmt.Errorf("could not confirm callback completion; inspect status before retrying: %w", err)
	}
	return nil
}

func (g *runCallbackGuard) protect(err error) error {
	if err == nil || !g.active {
		return err
	}
	return fmt.Errorf("%w: %w", ErrCallbackRecoveryRequired, err)
}
