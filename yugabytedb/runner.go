// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package yugabytedb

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
	locked(context.Context, func(lockedBackend) error) error
}
type lockedBackend interface {
	target(context.Context) (targetEvidence, error)
	load(context.Context) (storedState, error)
	initialize(context.Context) (storedState, error)
	save(context.Context, storedState, journalPayload) (storedState, error)
	object(context.Context, string) (tableEvidence, error)
	dispatch(context.Context, string) error
}

// Runner coordinates one reviewed, nontransactional YSQL table statement per
// approval. The caller owns the pool, which must use pgx v5 and route only to the
// same supported non-colocated YugabyteDB universe and database. All independent schema
// writers must be excluded throughout planning, execution and reconciliation.
// Advisory locking serializes cooperating runners; it cannot fence DBA DDL.
// Neither database/sql retries nor schema changes are replayed after ambiguity.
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
func (r *Runner) withState(ctx context.Context, action func(lockedBackend, storedState) error) error {
	return r.backend.locked(ctx, func(b lockedBackend) error {
		// The backend freshly verifies target/control identity and decodes a fully
		// validated journal on the same connection that owns the advisory lock.
		st, err := b.load(ctx)
		if err != nil {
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
	return r.backend.locked(ctx, func(b lockedBackend) error { _, err := b.initialize(ctx); return err })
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
	err := r.withState(ctx, func(b lockedBackend, s storedState) error {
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
	err := r.withState(ctx, func(b lockedBackend, s storedState) error {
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
		if s.Revision > math.MaxInt64-2 {
			return ErrControlState
		}
		var nonce [16]byte
		if _, err := rand.Read(nonce[:]); err != nil {
			return err
		}
		claim := claimRecord{Token: hex.EncodeToString(nonce[:]), PlanID: plan.ID, Target: s.Target, Epoch: s.Epoch, ControlOID: s.ControlOID, Revision: s.Revision, Schema: r.schema, Direction: dir, Migration: row, SQL: plan.SQL, Description: plan.Description, Source: plan.Source, Before: before}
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
		if !samePending(reserved, current, claim.Token) {
			return errors.Join(pendingClaimError{}, migrate.ErrPlanChanged)
		}
		actual, err := b.object(ctx, row.Table)
		if err != nil {
			return errors.Join(pendingClaimError{}, err)
		}
		if identityOf(actual) != before || dir == migrate.Down && (!actual.Exists || !actual.matches(recordStatement(row), row.Marker)) {
			return errors.Join(pendingClaimError{}, ErrEvidence)
		}
		target, err := b.target(ctx)
		if err != nil {
			return errors.Join(pendingClaimError{}, err)
		}
		if target.Identity != s.Target {
			return errors.Join(pendingClaimError{}, migrate.ErrApprovalTarget)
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
	return expected.Target == actual.Target && expected.Epoch == actual.Epoch && expected.ControlOID == actual.ControlOID && expected.Revision == actual.Revision && actual.Payload.Pending != nil && actual.Payload.Pending.Token == token && expected.Payload.Pending != nil && expected.Payload.Pending.PlanID == actual.Payload.Pending.PlanID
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
		row.Object = tableIdentity{OID: math.MaxUint32, RelFileNode: math.MaxUint32, Fingerprint: stringsOfHex64, Marker: row.Marker}
		projected.Applied = append(projected.Applied, row)
	} else {
		projected.Applied = projected.Applied[:len(projected.Applied)-1]
	}
	// The representative identity is for serialized size only; it may equal an
	// existing OID, and must not run the actual-installation uniqueness check.
	_, err := marshalJournal(projected)
	return err
}

const stringsOfHex64 = "ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"

// Claim reports a durable intent and independently observed physical outcome.
// CanResume is a point-in-time observation, not permission to redispatch SQL.
type Claim struct {
	Token, PlanID, Version, Table, SQL, Marker string
	Direction                                  migrate.Direction
	BeforeOID, ObservedOID                     uint32
	Observed, Exists, CanResume                bool
}

func describeClaim(c *claimRecord) *Claim {
	if c == nil {
		return nil
	}
	return &Claim{Token: c.Token, PlanID: c.PlanID, Version: c.Migration.Version, Table: c.Migration.Table, SQL: c.SQL, Marker: c.Migration.Marker, Direction: c.Direction, BeforeOID: c.Before.OID}
}
func claimComplete(c claimRecord, e tableEvidence) bool {
	if c.Direction == migrate.Up {
		return e.Exists && validIdentity(identityOf(e)) && e.matches(recordStatement(c.Migration), c.Migration.Marker)
	}
	return !e.Exists && identityOf(e) == (tableIdentity{})
}

// InspectClaim reports known durable intent even if physical inspection fails.
// A nil claim with an error does not establish a clean journal.
func (r *Runner) InspectClaim(ctx context.Context) (*Claim, error) {
	if err := r.check(ctx, false); err != nil {
		return nil, err
	}
	var out *Claim
	err := r.withState(ctx, func(b lockedBackend, s storedState) error {
		c := s.Payload.Pending
		out = describeClaim(c)
		if c == nil {
			return nil
		}
		actual, err := b.object(ctx, c.Migration.Table)
		if err != nil {
			return errors.Join(pendingClaimError{}, err)
		}
		out.Observed = true
		out.Exists = actual.Exists
		out.ObservedOID = actual.OID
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
	return r.backend.locked(ctx, func(b lockedBackend) error { return r.finish(ctx, b, token) })
}
func (r *Runner) finish(ctx context.Context, b lockedBackend, token string) error {
	s, err := b.load(ctx)
	if err != nil {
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
	if !claimComplete(*c, actual) {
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
	err := r.withState(ctx, func(_ lockedBackend, s storedState) error { out = statusOf(r.catalog, s.Payload); return nil })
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
	return r.withState(ctx, func(b lockedBackend, s storedState) error {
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
			if !e.Exists || identityOf(e) != row.Object || !e.matches(recordStatement(row), row.Marker) {
				return ErrEvidence
			}
		}
		if len(s.Payload.Applied) < len(r.catalog.entries) {
			e, err := b.object(ctx, r.catalog.entries[len(s.Payload.Applied)].up.Table)
			if err != nil {
				return err
			}
			if e.Exists || identityOf(e) != (tableIdentity{}) {
				return ErrEvidence
			}
		}
		return nil
	})
}
