// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package rqlite

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"math"
	"strings"

	migrate "github.com/go-gen-ecosystem/go-migrate"
)

// RunnerOptions selects the ownership contract for newly created tables.
type RunnerOptions struct {
	// MarkedOwnership opts into guarded DROP of exactly marked definitions.
	// Default mode preserves unmarked authored tables and refuses automatic
	// DROP. Markers are capabilities under an exclusive schema-writer window;
	// identical copied markers do not prove physical table or data identity.
	MarkedOwnership bool
}

// Runner coordinates one approved atomic CREATE/DROP plus durable journal event.
// The caller supplies the independent current restore generation. Administrators
// must exclude other schema/control writers; target routing must remain stable.
// Write transactions require a pristine TEMP namespace. DROP conservatively
// refuses main views/triggers, extra user indexes and inbound foreign keys.
// The journal streams compact events (8 KiB maximum each), retaining the applied
// stack, with no global event-count ceiling before the int64 revision limit.
type Runner struct {
	client  *Client
	target  Target
	catalog *Catalog
	options RunnerOptions
}

// NewRunner binds immutable source and an independently supplied expected target.
// Nil source permits source-free Initialize and Receipt only. It never enrolls,
// initializes, rotates or dispatches anything automatically.
func NewRunner(client *Client, expected Target, catalog *Catalog, options ...RunnerOptions) (*Runner, error) {
	if client == nil || client.http == nil || client.endpoint == "" || !validTarget(expected) || len(options) > 1 {
		return nil, migrate.ErrInvalidArgument
	}
	r := &Runner{client: client, target: expected, catalog: catalog}
	if len(options) == 1 {
		r.options = options[0]
	}
	return r, nil
}

func (r *Runner) check(ctx context.Context, source bool) error {
	if r == nil || r.client == nil || ctx == nil || source && r.catalog == nil {
		return migrate.ErrInvalidArgument
	}
	return ctx.Err()
}

// Initialize explicitly upgrades an already enrolled target and anchors a random
// journal genesis atomically with its event table. Healthy initialization is
// idempotent without writes. Missing history on an anchored target is an error,
// never an invitation to create another empty journal.
func (r *Runner) Initialize(ctx context.Context) error {
	if err := r.check(ctx, false); err != nil {
		return err
	}
	binding, err := r.client.InspectBinding(ctx, r.target)
	if err != nil {
		return err
	}
	observation, err := r.client.InspectTable(ctx, "gomigrate_target")
	if err != nil {
		return err
	}
	if observation.SQL == bindingSchemaV2SQL {
		_, err := r.readState(ctx, "")
		return err
	}
	if !observation.Exists || observation.Kind != "table" || observation.SQL != bindingSchemaSQL {
		return errJournal
	}
	var entropy [32]byte
	if _, err := rand.Read(entropy[:]); err != nil {
		return errJournal
	}
	epoch := hex.EncodeToString(entropy[:])
	head := genesis(binding, epoch)
	args := make([]any, 0, 7)
	args = append(args, bindingSchemaSQL, bindingSchemaSQL)
	args = append(args, bindingArgs(binding)...)
	predicate := bindingSchemaPredicate + ` AND ` + exactBindingPredicate + ` AND ` + emptyTempPredicate + ` AND NOT EXISTS (SELECT 1 FROM main.sqlite_schema WHERE (lower(substr(name, 1, 10)) = 'gomigrate_' OR lower(substr(tbl_name, 1, 10)) = 'gomigrate_') AND name != 'gomigrate_target')`
	results, err := r.client.request(ctx, [][]any{
		assertSQL(predicate, args...),
		{`ALTER TABLE "main"."gomigrate_target" ADD COLUMN "journal_epoch" TEXT NOT NULL DEFAULT ''`},
		{`ALTER TABLE "main"."gomigrate_target" ADD COLUMN "journal_revision" INTEGER NOT NULL DEFAULT 0`},
		{`ALTER TABLE "main"."gomigrate_target" ADD COLUMN "journal_head" TEXT NOT NULL DEFAULT ''`},
		{strings.Replace(eventSchema(epoch), `CREATE TABLE `, `CREATE TABLE "main".`, 1)},
		{`UPDATE "main"."gomigrate_target" SET journal_epoch = ?, journal_revision = 0, journal_head = ? WHERE singleton = 1`, epoch, head},
		{changedAssertion},
	}, true)
	if err != nil {
		return err
	}
	if !affectedOne(results[5]) {
		return errors.Join(migrate.ErrCommitOutcomeUnknown, errJournal)
	}
	return nil
}

// Plan previews only the next table, or the most recently applied rollback.
func (r *Runner) Plan(ctx context.Context, direction migrate.Direction) (Plan, error) {
	plan, _, err := r.prepare(ctx, direction)
	return plan, err
}

// Execute replans and then submits exactly one transaction. All binding,
// journal, TEMP and physical predicates are repeated before DDL on the executing
// connection. The head CAS and appended event commit with DDL or roll back with
// it. No deliberate write retry or automatic ambiguity reconciliation occurs.
func (r *Runner) Execute(ctx context.Context, direction migrate.Direction, approvedID string) (Plan, error) {
	if !targetHex(approvedID) {
		return Plan{}, migrate.ErrPlanChanged
	}
	plan, state, err := r.prepare(ctx, direction)
	if err != nil {
		return Plan{}, err
	}
	if approvedID != plan.ID {
		return Plan{}, migrate.ErrPlanChanged
	}
	if plan.Version == "" {
		return plan, nil
	}
	if state.Revision == math.MaxInt64 {
		return Plan{}, errJournal
	}
	payload, err := eventPayload(plan.event)
	if err != nil {
		return Plan{}, err
	}
	head := chainHash(state.Head, payload)
	batch := state.transactionGuards()
	batch = append(batch, assertSQL(plan.physical[0].(string), plan.physical[1:]...), []any{plan.SQL})
	// The journal-head row is independent from the append-only events table.
	// This CAS serializes racing runners and is rolled back with all their DDL.
	batch = append(batch,
		[]any{`UPDATE "main"."gomigrate_target" SET journal_revision = ?, journal_head = ? WHERE singleton = 1 AND journal_epoch = ? AND journal_revision = ? AND journal_head = ?`, state.Revision + 1, head, state.Epoch, state.Revision, state.Head},
		[]any{changedAssertion},
		[]any{`INSERT INTO "main"."gomigrate_events" (seq, payload, hash) VALUES (?, ?, ?)`, state.Revision + 1, payload, head},
		[]any{changedAssertion})
	results, err := r.client.request(ctx, batch, true)
	if err != nil {
		if !errors.Is(err, migrate.ErrCommitOutcomeUnknown) && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			return Plan{}, errors.Join(migrate.ErrPlanChanged, err)
		}
		return Plan{}, err
	}
	if !affectedOne(results[len(results)-4]) || !affectedOne(results[len(results)-2]) {
		return Plan{}, errors.Join(migrate.ErrCommitOutcomeUnknown, errJournal)
	}
	return plan, nil
}

// Receipt is positive durable evidence for one approved plan under its exact
// still-current binding. It does not certify physical table identity or the
// absence of subsequent events, and a missing receipt never certifies rollback.
type Receipt struct {
	PlanID, Version string
	Direction       migrate.Direction
	Binding         Binding
	JournalEpoch    string
	Revision        int64
}

// Receipt works without source files. Restore rotation suppresses old receipts
// even when their events remain in the restored history.
func (r *Runner) Receipt(ctx context.Context, approvedID string) (Receipt, error) {
	if err := r.check(ctx, false); err != nil {
		return Receipt{}, err
	}
	if !targetHex(approvedID) {
		return Receipt{}, migrate.ErrInvalidArgument
	}
	state, err := r.readState(ctx, approvedID)
	if err != nil {
		return Receipt{}, errors.Join(ErrReceiptUnavailable, err)
	}
	if state.Receipt == nil || state.Receipt.Binding != state.Binding {
		return Receipt{}, ErrReceiptUnavailable
	}
	event := state.Receipt
	return Receipt{PlanID: event.PlanID, Version: event.Version, Direction: event.Direction, Binding: event.Binding, JournalEpoch: state.Epoch, Revision: event.Sequence}, nil
}

// Status describes verified source/journal history. It does not replace physical
// Validate or make a previous ambiguous HTTP write certain without a receipt.
func (r *Runner) Status(ctx context.Context) (migrate.Status, error) {
	if err := r.check(ctx, true); err != nil {
		return migrate.Status{}, err
	}
	state, err := r.readState(ctx, "")
	if err != nil {
		return migrate.Status{}, err
	}
	if err := r.checkHistory(state); err != nil {
		return migrate.Status{}, err
	}
	out := migrate.Status{Migrations: make([]migrate.Info, 0, len(r.catalog.entries))}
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
	return out, nil
}

// Validate checks all applied definitions against immutable source and recorded
// ownership mode, retaining the original marker across external restore rotation.
func (r *Runner) Validate(ctx context.Context) error {
	if err := r.check(ctx, true); err != nil {
		return err
	}
	state, err := r.readState(ctx, "")
	if err != nil {
		return err
	}
	if err := r.checkHistory(state); err != nil {
		return err
	}
	for i, applied := range state.Applied {
		_, stored, _ := createSQL(r.catalog.entries[i].up, applied.Binding, state.Epoch, applied.CreateRevision, applied.Version, applied.Checksum, applied.Marked)
		if err := r.checkPhysical(ctx, []any{`EXISTS (SELECT 1 FROM main.sqlite_schema WHERE name = ? COLLATE NOCASE AND type = 'table' AND sql = ?)`, applied.Table, stored}); err != nil {
			return err
		}
	}
	final, err := r.anchor(ctx)
	if err != nil {
		return err
	}
	if final != state.journalAnchor {
		return migrate.ErrPlanChanged
	}
	return nil
}
