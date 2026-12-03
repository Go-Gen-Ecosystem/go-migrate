// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cratedb

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"math"
	"slices"

	migrate "github.com/go-gen-ecosystem/go-migrate"
)

type runnerBackend interface {
	withSession(context.Context, func(backendSession) error) error
}
type backendSession interface {
	load(context.Context) (storedState, error)
	initialize(context.Context) (storedState, error)
	save(context.Context, storedState, journalPayload) (storedState, error)
	object(context.Context, string) (TableEvidence, error)
	dispatch(context.Context, string) error
}

// Runner coordinates one approved nontransactional CrateDB table statement.
// The CAS winner of clean-to-pending alone may dispatch; recovery never submits
// application SQL. Its caller-owned pool must route only to the same supported
// single-node target. Independent schema/control writers must be excluded:
// CAS on the control document cannot fence administrators or their DDL.
// Database/sql and DDL requests are never deliberately replayed after ambiguity.
type Runner struct {
	backend runnerBackend
	catalog *Catalog
	schema  string
}

// NewRunner binds an immutable local catalog and explicit application schema.
// A nil catalog permits source-independent bootstrap, inspection and recovery.
func NewRunner(db *sql.DB, schema string, catalog *Catalog) (*Runner, error) {
	if db == nil || !validSchema(schema) {
		return nil, migrate.ErrInvalidArgument
	}
	return &Runner{backend: sqlBackend{db: db, schema: schema}, catalog: catalog, schema: schema}, nil
}
func (r *Runner) check(ctx context.Context, needsCatalog bool) error {
	if r == nil || r.backend == nil || ctx == nil || needsCatalog && r.catalog == nil {
		return migrate.ErrInvalidArgument
	}
	return ctx.Err()
}
func (r *Runner) withState(ctx context.Context, action func(backendSession, storedState) error) error {
	return r.backend.withSession(ctx, func(b backendSession) error {
		// The backend freshly verifies target/control identity and decodes the
		// journal on the same pinned connection used for this operation.
		st, err := b.load(ctx)
		if err != nil {
			return err
		}
		if err := validateJournalScope(st, r.schema); err != nil {
			return err
		}
		return action(b, st)
	})
}

// Initialize strictly provisions native control state. An existing empty or
// foreign coordinator is never adopted, including after interrupted bootstrap.
func (r *Runner) Initialize(ctx context.Context) error {
	if err := r.check(ctx, false); err != nil {
		return err
	}
	return r.backend.withSession(ctx, func(b backendSession) error {
		st, err := b.initialize(ctx)
		if err != nil {
			return err
		}
		return validateJournalScope(st, r.schema)
	})
}

// Plan previews one exact statement without dispatching application DDL.
func (r *Runner) Plan(ctx context.Context, dir migrate.Direction) (Plan, error) {
	if err := r.check(ctx, true); err != nil {
		return Plan{}, err
	}
	if !validDirection(dir) {
		return Plan{}, migrate.ErrInvalidArgument
	}
	var out Plan
	err := r.withState(ctx, func(b backendSession, s storedState) error {
		var err error
		out, _, _, err = r.prepare(ctx, b, s, dir)
		return err
	})
	if err != nil {
		return Plan{}, err
	}
	return out, nil
}

// Execute persists an intent before the single DDL dispatch and records success
// only after exact physical postconditions are observed. Any uncertain reply
// leaves an inspectable claim. A caller must use InspectClaim and Resume rather
// than executing the statement again, even when it appears not to have run.
func (r *Runner) Execute(ctx context.Context, dir migrate.Direction, approvedID string) (Plan, error) {
	if err := r.check(ctx, true); err != nil {
		return Plan{}, err
	}
	if !validDirection(dir) {
		return Plan{}, migrate.ErrInvalidArgument
	}
	if !journalHex(approvedID, 64) {
		return Plan{}, migrate.ErrPlanChanged
	}
	var plan Plan
	err := r.withState(ctx, func(b backendSession, s storedState) error {
		candidate, row, before, err := r.prepare(ctx, b, s, dir)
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
		if s.Revision > math.MaxInt64-2 || s.SeqNo > math.MaxInt64-2 {
			return ErrControlState
		}
		var nonce [16]byte
		if _, err := rand.Read(nonce[:]); err != nil {
			return err
		}
		claim := claimRecord{Token: hex.EncodeToString(nonce[:]), PlanID: plan.ID, Target: s.Target, Epoch: s.Epoch, ControlID: s.ControlID, SeqNo: s.SeqNo, PrimaryTerm: s.PrimaryTerm, Revision: s.Revision, Schema: r.schema, Direction: dir, Migration: row, SQL: plan.SQL, Description: plan.Description, Source: plan.Source, Before: before}
		next := s.Payload
		next.Pending = &claim
		if err := reserveCapacity(next); err != nil {
			return err
		}
		reserved, err := b.save(ctx, s, next)
		if err != nil {
			if errors.Is(err, migrate.ErrCommitOutcomeUnknown) {
				return errors.Join(pendingClaimError{}, err)
			}
			return err
		}
		// Re-read the durable claim and all selected-table evidence immediately
		// before dispatch; no request data is reconstructed from mutable sources.
		current, err := b.load(ctx)
		if err != nil {
			return errors.Join(pendingClaimError{}, err)
		}
		if err := validateJournalScope(current, r.schema); err != nil {
			return errors.Join(pendingClaimError{}, err)
		}
		if !samePending(reserved, current, claim.Token) {
			return errors.Join(pendingClaimError{}, migrate.ErrPlanChanged)
		}
		// CrateDB may skip sequence numbers. Finalization still needs one write.
		if current.SeqNo == math.MaxInt64 {
			return errors.Join(pendingClaimError{}, ErrControlState)
		}
		actual, err := b.object(ctx, row.Table)
		if err != nil {
			return errors.Join(pendingClaimError{}, err)
		}
		if !evidenceTarget(actual, s, r.schema) || actual.Table != row.Table || identityOf(actual) != before || dir == migrate.Down && !matchesRecord(actual, row) || dir == migrate.Up && actual.State != Absent {
			return errors.Join(pendingClaimError{}, ErrEvidence)
		}
		if err := b.dispatch(ctx, claim.SQL); err != nil {
			return errors.Join(pendingClaimError{}, migrate.ErrCommitOutcomeUnknown, err)
		}
		return r.finish(ctx, b, claim.Token)
	})
	if err != nil {
		return Plan{}, err
	}
	return plan, nil
}
func samePending(expected, actual storedState, token string) bool {
	return expected.Target == actual.Target && expected.Epoch == actual.Epoch && expected.ControlID == actual.ControlID && expected.SeqNo == actual.SeqNo && expected.PrimaryTerm == actual.PrimaryTerm && expected.Revision == actual.Revision && actual.Payload.Pending != nil && actual.Payload.Pending.Token == token && expected.Payload.Pending != nil && expected.Payload.Pending.PlanID == actual.Payload.Pending.PlanID
}
func reserveCapacity(p journalPayload) error {
	if _, err := encodeJournal(p); err != nil {
		return err
	}
	// A maximum-width physical identity reserves enough space for the terminal
	// receipt as well as the intent, before any application DDL is submitted.
	projected := p
	projected.Applied = slices.Clone(p.Applied)
	claim := p.Pending
	projected.Pending = nil
	projected.LastToken = claim.Token
	if claim.Direction == migrate.Up {
		row := claim.Migration
		row.Object = tableIdentity{StorageID: StoragePartitionID(stringsOfID128), Fingerprint: stringsOfHex64, Marker: row.Marker}
		projected.Applied = append(projected.Applied, row)
	} else {
		projected.Applied = projected.Applied[:len(projected.Applied)-1]
	}
	// The representative identity is for serialized size only; it may equal an
	// existing storage ID, and must not run the actual-installation uniqueness check.
	_, err := marshalJournal(projected)
	return err
}

const stringsOfID128 = "ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"
const stringsOfHex64 = "ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"

// Claim reports a durable intent and independently observed physical outcome.
// CanResume is a point-in-time observation, not permission to redispatch SQL.
type Claim struct {
	Token, PlanID, Version, Table, SQL, Marker string
	Direction                                  migrate.Direction
	BeforeStorageID, ObservedStorageID         StoragePartitionID
	Observed, Exists, CanResume                bool
}

func describeClaim(c *claimRecord) *Claim {
	if c == nil {
		return nil
	}
	return &Claim{Token: c.Token, PlanID: c.PlanID, Version: c.Migration.Version, Table: c.Migration.Table, SQL: c.SQL, Marker: c.Migration.Marker, Direction: c.Direction, BeforeStorageID: c.Before.StorageID}
}
func claimComplete(c claimRecord, e TableEvidence) bool {
	if c.Direction == migrate.Up {
		return e.Table == c.Migration.Table && e.State == Present && validIdentity(identityOf(e)) && matchesRecord(e, c.Migration)
	}
	return e.Table == c.Migration.Table && e.State == Absent && identityOf(e) == (tableIdentity{})
}

// InspectClaim reports known durable intent even if physical inspection fails.
// A nil claim with an error does not establish a clean journal.
func (r *Runner) InspectClaim(ctx context.Context) (*Claim, error) {
	if err := r.check(ctx, false); err != nil {
		return nil, err
	}
	var out *Claim
	err := r.withState(ctx, func(b backendSession, s storedState) error {
		c := s.Payload.Pending
		out = describeClaim(c)
		if c == nil {
			return nil
		}
		actual, err := b.object(ctx, c.Migration.Table)
		if err != nil {
			return errors.Join(pendingClaimError{}, err)
		}
		if !evidenceTarget(actual, s, r.schema) || actual.Table != c.Migration.Table {
			return errors.Join(pendingClaimError{}, migrate.ErrApprovalTarget)
		}
		out.Observed = true
		out.Exists = actual.State == Present
		out.ObservedStorageID = actual.StorageID
		out.CanResume = claimComplete(*c, actual)
		return nil
	})
	return out, err
}

// Resume finalizes only the exact durable token after positive installation or
// rollback evidence. It never submits application SQL. Absence after DROP is
// meaningful only under the required exclusive schema-writer window. A missing
// CREATE result remains unresolved. A matching finalized token is idempotent
// only while no newer claim is outstanding; no global cleanliness is implied.
func (r *Runner) Resume(ctx context.Context, token string) error {
	if err := r.check(ctx, false); err != nil {
		return err
	}
	if !journalHex(token, 32) {
		return migrate.ErrInvalidArgument
	}
	return r.backend.withSession(ctx, func(b backendSession) error { return r.finish(ctx, b, token) })
}
func (r *Runner) finish(ctx context.Context, b backendSession, token string) error {
	s, err := b.load(ctx)
	if err != nil {
		return errors.Join(pendingClaimError{}, err)
	}
	if err := validateJournalScope(s, r.schema); err != nil {
		return errors.Join(pendingClaimError{}, err)
	}
	c := s.Payload.Pending
	if c == nil {
		if s.Payload.LastToken == token {
			return nil
		}
		return migrate.ErrPlanChanged
	}
	if c.Token != token {
		return migrate.ErrPlanChanged
	}
	actual, err := b.object(ctx, c.Migration.Table)
	if err != nil {
		return errors.Join(pendingClaimError{}, err)
	}
	if !evidenceTarget(actual, s, r.schema) || !claimComplete(*c, actual) {
		return errors.Join(pendingClaimError{}, migrate.ErrCommitOutcomeUnknown, ErrEvidence)
	}
	next := s.Payload
	next.Pending = nil
	next.LastToken = token
	next.Applied = slices.Clone(next.Applied)
	if c.Direction == migrate.Up {
		row := c.Migration
		row.Object = identityOf(actual)
		next.Applied = append(next.Applied, row)
	} else {
		next.Applied = next.Applied[:len(next.Applied)-1]
	}
	_, err = b.save(ctx, s, next)
	if err != nil {
		if errors.Is(err, migrate.ErrPlanChanged) && !errors.Is(err, migrate.ErrCommitOutcomeUnknown) {
			current, readErr := b.load(ctx)
			if readErr == nil && validateJournalScope(current, r.schema) == nil && current.Target == s.Target && current.Epoch == s.Epoch && current.ControlID == s.ControlID && current.Payload.Pending == nil && current.Payload.LastToken == token {
				return nil
			}
		}
		return errors.Join(pendingClaimError{}, err)
	}
	return nil
}

// Status reports source and durable journal state; it does not substitute for
// physical Validate. Unreadable control state returns an error, never clean data.
func (r *Runner) Status(ctx context.Context) (migrate.Status, error) {
	if err := r.check(ctx, true); err != nil {
		return migrate.Status{}, err
	}
	var out migrate.Status
	err := r.withState(ctx, func(_ backendSession, s storedState) error { out = statusOf(r.catalog, s.Payload); return nil })
	if err != nil {
		return migrate.Status{}, err
	}
	return out, nil
}
func statusOf(c *Catalog, p journalPayload) migrate.Status {
	out := migrate.Status{Dirty: p.Pending != nil, Migrations: make([]migrate.Info, 0, len(c.entries)+len(p.Applied))}
	rows := make(map[string]appliedRecord, len(p.Applied))
	for _, row := range p.Applied {
		rows[row.Version] = row
		out.Current = row.Version
	}
	for _, entry := range c.entries {
		info := migrate.Info{Migration: entry.metadata, State: migrate.StatePending}
		if row, ok := rows[entry.metadata.Version]; ok {
			delete(rows, row.Version)
			info.State = migrate.StateApplied
			if row.Checksum != entry.metadata.Checksum {
				info.State = migrate.StateModified
			}
		} else {
			out.Pending++
		}
		if p.Pending != nil && p.Pending.Migration.Version == entry.metadata.Version {
			if info.State == migrate.StatePending {
				out.Pending--
			}
			info.State = migrate.StateFailed
		}
		out.Migrations = append(out.Migrations, info)
	}
	for _, row := range p.Applied {
		if _, ok := rows[row.Version]; ok {
			out.Migrations = append(out.Migrations, migrate.Info{Migration: migrate.Migration{Version: row.Version, Description: row.Description, Source: row.Source, Checksum: row.Checksum, NoTx: true}, State: migrate.StateMissing})
		}
	}
	return out
}

// Validate verifies history against source and every installed physical table.
func (r *Runner) Validate(ctx context.Context) error {
	if err := r.check(ctx, true); err != nil {
		return err
	}
	return r.withState(ctx, func(b backendSession, s storedState) error {
		if s.Payload.Pending != nil {
			return pendingClaimError{}
		}
		if err := checkHistory(r.catalog, s.Payload.Applied); err != nil {
			return err
		}
		for _, row := range s.Payload.Applied {
			e, err := b.object(ctx, row.Table)
			if err != nil {
				return err
			}
			if !evidenceTarget(e, s, r.schema) || identityOf(e) != row.Object || !matchesRecord(e, row) {
				return ErrEvidence
			}
		}
		if len(s.Payload.Applied) < len(r.catalog.entries) {
			e, err := b.object(ctx, r.catalog.entries[len(s.Payload.Applied)].up.Table)
			if err != nil {
				return err
			}
			if !evidenceTarget(e, s, r.schema) || e.Table != r.catalog.entries[len(s.Payload.Applied)].up.Table || e.State != Absent || identityOf(e) != (tableIdentity{}) {
				return ErrEvidence
			}
		}
		return nil
	})
}
