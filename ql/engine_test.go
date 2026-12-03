// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package ql

import (
	"context"
	"errors"
	"testing"

	migrate "github.com/go-gen-ecosystem/go-migrate"
)

func TestConcurrentDownApprovalHasOneWinnerAndStaleIdentity(t *testing.T) {
	catalog := qlDiskCatalog(t)
	filename := qlDiskPath(t)
	first := qlDiskOpen(t, filename, catalog)
	second := qlDiskOpen(t, filename, catalog)
	if err := first.Initialize(t.Context()); err != nil {
		t.Fatal(err)
	}
	up, err := first.Plan(t.Context(), migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := first.Execute(t.Context(), migrate.Up, up.ID); err != nil {
		t.Fatal(err)
	}
	down, err := first.Plan(t.Context(), migrate.Down)
	if err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	results := make(chan error, 2)
	for _, runner := range []*Runner{first, second} {
		go func(r *Runner) {
			<-start
			_, err := r.Execute(t.Context(), migrate.Down, down.ID)
			results <- err
		}(runner)
	}
	close(start)
	wins, stale := 0, 0
	for _, err := range []error{<-results, <-results} {
		if err == nil {
			wins++
			continue
		}
		if errors.Is(err, migrate.ErrPlanChanged) && errors.Is(err, migrate.ErrNotEnoughApplied) {
			stale++
			continue
		}
		t.Fatalf("competing rollback returned an unrelated outcome: %v", err)
	}
	if wins != 1 || stale != 1 {
		t.Fatalf("rollback winners=%d stale=%d", wins, stale)
	}
	if _, err := first.Plan(t.Context(), migrate.Down); !errors.Is(err, migrate.ErrNotEnoughApplied) || errors.Is(err, migrate.ErrPlanChanged) {
		t.Fatalf("unapproved empty Down changed its error identity: %v", err)
	}
	receipt, found, err := second.Receipt(t.Context(), down.ID)
	if err != nil || !found || receipt.Revision != down.Revision+1 {
		t.Fatalf("winning rollback receipt: %+v %t %v", receipt, found, err)
	}
	next, err := first.Plan(t.Context(), migrate.Up)
	if err != nil || next.Version != up.Version || next.ID == up.ID {
		t.Fatalf("winning rollback left inconsistent physical/history state: %+v %v", next, err)
	}
}

func TestCancellationBeforeCommitRollsBackComposedExecution(t *testing.T) {
	runner := qlDiskOpen(t, qlDiskPath(t), qlDiskCatalog(t))
	if err := runner.Initialize(t.Context()); err != nil {
		t.Fatal(err)
	}
	plan, err := runner.Plan(t.Context(), migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	// This is the exact validated DDL/history composition called by Execute.
	// Cancel after it finishes but before operation can commit the outer level.
	err = runner.operation(ctx, true, true, func(tx *nativeTx) error {
		if _, err := runner.executeTx(tx, migrate.Up, plan.ID); err != nil {
			return err
		}
		cancel()
		return nil
	})
	if !errors.Is(err, context.Canceled) || errors.Is(err, migrate.ErrCommitOutcomeUnknown) {
		t.Fatalf("precommit cancellation outcome: %v", err)
	}
	if _, found, err := runner.Receipt(t.Context(), plan.ID); err != nil || found {
		t.Fatalf("rolled-back operation produced a receipt: found=%t err=%v", found, err)
	}
	again, err := runner.Plan(t.Context(), migrate.Up)
	if err != nil || again.ID != plan.ID {
		t.Fatalf("canceled transaction retained DDL/history or an open outer level: %+v %v", again, err)
	}
	if _, err := runner.Execute(t.Context(), migrate.Up, plan.ID); err != nil {
		t.Fatalf("normal outer rollback left the handle unusable: %v", err)
	}
}
