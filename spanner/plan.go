// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package spanner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"strconv"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/fieldhash"
	"github.com/go-gen-ecosystem/go-migrate/internal/source"
)

func verifyCatalog(c *Catalog, p journalPayload) error {
	if c == nil || c.mode.warning() == "" {
		return migrate.ErrInvalidArgument
	}
	for i, entry := range p.Applied {
		if i >= len(c.entries) || source.Compare(c.entries[i].metadata.Version, entry.Version) > 0 {
			return migrate.ErrMissingMigration
		}
		current := c.entries[i]
		if current.metadata.Version != entry.Version {
			return migrate.ErrOutOfOrder
		}
		if current.metadata.Checksum != entry.Checksum {
			return migrate.ErrChecksumMismatch
		}
		if current.up.Table != entry.Table {
			return ErrControlState
		}
	}
	return nil
}
func verifyInstallations(s serviceSnapshot, p journalPayload, skip string) error {
	if len(p.Applied) == 0 {
		return nil
	}
	index, err := indexTables(s.DDL)
	if err != nil {
		return err
	}
	return verifyIndexed(index, p, skip)
}
func verifyIndexed(index tableIndex, p journalPayload, skip string) error {
	for _, entry := range p.Applied {
		if entry.Table == skip {
			continue
		}
		actual, exists, err := index.lookup(entry.Table)
		if err != nil {
			return err
		}
		if !exists {
			return ErrTableEvidence
		}
		if err := verifyTableDefinition(actual, entry.CreateSQL, entry.Marker); err != nil {
			return err
		}
	}
	return nil
}
func markerAbsent(index tableIndex, marker string) error {
	if marker == "" {
		return nil
	}
	_, exists, err := index.lookup(marker)
	if err != nil {
		return err
	}
	if exists {
		return ErrTableEvidence
	}
	return nil
}

func (r *Runner) prepare(s serviceSnapshot, state storedState, p journalPayload, dir migrate.Direction) (Plan, error) {
	if p.Pending != nil {
		return Plan{}, pendingClaimError{}
	}
	if err := verifyCatalog(r.catalog, p); err != nil {
		return Plan{}, err
	}
	schema, err := indexTables(s.DDL)
	if err != nil {
		return Plan{}, err
	}
	if err := verifyIndexed(schema, p, ""); err != nil {
		return Plan{}, err
	}
	plan := Plan{Target: boundTarget(p.Target, state.Epoch), Revision: state.Generation, Direction: dir, Mode: r.catalog.mode, Warning: r.catalog.mode.warning()}
	index := len(p.Applied)
	if dir == migrate.Down {
		if index == 0 {
			return Plan{}, migrate.ErrNotEnoughApplied
		}
		index--
	}
	if index == len(r.catalog.entries) {
		plan.Warning = ""
		plan.ID = planFingerprint(plan, state.Epoch, state.Payload)
		return plan, nil
	}
	if state.Generation > math.MaxInt64-2 {
		return Plan{}, ErrControlState
	}
	entry := r.catalog.entries[index]
	m := entry.metadata
	plan.Version, plan.Description, plan.Source, plan.Checksum, plan.Table = m.Version, m.Description, m.Source, m.Checksum, entry.up.Table
	if dir == migrate.Up {
		_, exists, err := schema.lookup(plan.Table)
		if err != nil {
			return Plan{}, err
		}
		if exists {
			return Plan{}, ErrTableEvidence
		}
		marker := ""
		if plan.Mode == Marked {
			marker = markerFor(plan.Target, state.Epoch, plan.Revision, plan.Version, plan.Checksum)
		}
		if err := markerAbsent(schema, marker); err != nil {
			return Plan{}, err
		}
		plan.SQL, err = createSQL(entry.up, plan.Mode, marker)
		if err != nil {
			return Plan{}, err
		}
		plan.Reversible = m.Reversible && plan.Mode == Marked
	} else {
		receipt := p.Applied[index]
		if receipt.Mode == PreserveDDL {
			return Plan{}, fmt.Errorf("this table installation preserved its original DDL and cannot be rolled back automatically: %w", migrate.ErrIrreversible)
		}
		if !m.Reversible {
			return Plan{}, migrate.ErrIrreversible
		}
		if err := checkDropDependencies(s.DDL, plan.Table); err != nil {
			return Plan{}, err
		}
		plan.Mode, plan.Warning, plan.Reversible = receipt.Mode, receipt.Warning, true
		var err error
		plan.SQL, err = entry.down.SQL()
		if err != nil {
			return Plan{}, err
		}
	}
	plan.ID = planFingerprint(plan, state.Epoch, state.Payload)
	claim, err := claimFor(plan, state, p)
	if err != nil {
		return Plan{}, err
	}
	projected := p
	projected.Pending = claim
	if _, err := marshalPayload(projected); err != nil {
		return Plan{}, err
	}
	// Check the actual terminal image, not a fictitious quota estimate, before
	// the DDL could ever be submitted. STRING(MAX) cannot store unlimited history.
	terminal := completedPayload(projected, claim)
	if _, err := marshalPayload(terminal); err != nil {
		return Plan{}, err
	}
	return plan, nil
}
func planFingerprint(p Plan, epoch string, raw []byte) string {
	payloadHash := sha256.Sum256(raw)
	return fieldhash.Sum("go-migrate/spanner/approved-plan/v1", p.Target, epoch, strconv.FormatInt(p.Revision, 10), p.Direction.String(), string(p.Mode), p.SQL, p.Warning, p.Version, p.Description, p.Source, p.Checksum, p.Table, strconv.FormatBool(p.Reversible), hex.EncodeToString(payloadHash[:]))
}
func claimFor(plan Plan, state storedState, p journalPayload) (*claimRecord, error) {
	claim := &claimRecord{Plan: plan, OperationID: operationFor(plan.ID)}
	if plan.Direction == migrate.Up {
		if plan.Mode == Marked {
			claim.Marker = markerFor(plan.Target, state.Epoch, plan.Revision, plan.Version, plan.Checksum)
		}
		claim.ExpectedCreateSQL = plan.SQL
	} else {
		if len(p.Applied) == 0 {
			return nil, migrate.ErrNotEnoughApplied
		}
		last := p.Applied[len(p.Applied)-1]
		claim.Marker, claim.ExpectedCreateSQL = last.Marker, last.CreateSQL
	}
	check := p
	check.Pending = claim
	if err := validateClaim(check); err != nil {
		return nil, err
	}
	return claim, nil
}
func verifyBefore(s serviceSnapshot, p journalPayload, c *claimRecord) error {
	schema, err := indexTables(s.DDL)
	if err != nil {
		return err
	}
	if err := verifyIndexed(schema, p, ""); err != nil {
		return err
	}
	actual, exists, err := schema.lookup(c.Plan.Table)
	if err != nil {
		return err
	}
	if c.Plan.Direction == migrate.Up {
		if exists {
			return ErrTableEvidence
		}
		return markerAbsent(schema, c.Marker)
	}
	if !exists {
		return ErrTableEvidence
	}
	if err := verifyTableDefinition(actual, c.ExpectedCreateSQL, c.Marker); err != nil {
		return err
	}
	return checkDropDependencies(s.DDL, c.Plan.Table)
}
func verifyAfter(s serviceSnapshot, p journalPayload, c *claimRecord) error {
	schema, err := indexTables(s.DDL)
	if err != nil {
		return err
	}
	if err := verifyIndexed(schema, p, c.Plan.Table); err != nil {
		return err
	}
	actual, exists, err := schema.lookup(c.Plan.Table)
	if err != nil {
		return err
	}
	if c.Plan.Direction == migrate.Down {
		if exists {
			return ErrTableEvidence
		}
		return nil
	}
	if !exists {
		return ErrTableEvidence
	}
	return verifyTableDefinition(actual, c.ExpectedCreateSQL, c.Marker)
}
func completedPayload(p journalPayload, c *claimRecord) journalPayload {
	if c.Plan.Direction == migrate.Up {
		p.Applied = append(append([]installation{}, p.Applied...), installation{Version: c.Plan.Version, Checksum: c.Plan.Checksum, Table: c.Plan.Table, CreateSQL: c.ExpectedCreateSQL, Marker: c.Marker, Warning: c.Plan.Warning, Mode: c.Plan.Mode, Revision: c.Plan.Revision, PlanID: c.Plan.ID})
	} else {
		p.Applied = append([]installation{}, p.Applied[:len(p.Applied)-1]...)
	}
	p.Pending = nil
	p.LastPlanID = c.Plan.ID
	return p
}

// Status reports catalog/history state. A durable pending claim is always Dirty;
// its table may already have changed and is left to named-operation recovery.
func (r *Runner) Status(ctx context.Context) (migrate.Status, error) {
	ctx, cancel, err := boundedContext(ctx)
	if err != nil {
		return migrate.Status{}, err
	}
	defer cancel()
	if r == nil || r.catalog == nil {
		return migrate.Status{}, migrate.ErrInvalidArgument
	}
	snap, _, p, err := r.load(ctx)
	if err != nil {
		return migrate.Status{}, err
	}
	if err := verifyCatalog(r.catalog, p); err != nil {
		return migrate.Status{}, err
	}
	skip := ""
	if p.Pending != nil {
		skip = p.Pending.Plan.Table
	}
	if err := verifyInstallations(snap, p, skip); err != nil {
		return migrate.Status{}, err
	}
	status := migrate.Status{Dirty: p.Pending != nil, Pending: len(r.catalog.entries) - len(p.Applied), Migrations: make([]migrate.Info, 0, len(r.catalog.entries))}
	if len(p.Applied) > 0 {
		status.Current = p.Applied[len(p.Applied)-1].Version
	}
	for i, entry := range r.catalog.entries {
		state := migrate.StatePending
		if i < len(p.Applied) {
			state = migrate.StateApplied
		}
		if p.Pending != nil && p.Pending.Plan.Version == entry.metadata.Version {
			state = migrate.StateFailed
		}
		metadata := entry.metadata
		if i < len(p.Applied) && p.Applied[i].Mode == PreserveDDL || p.Pending != nil && p.Pending.Plan.Version == metadata.Version && p.Pending.Plan.Mode == PreserveDDL {
			metadata.Reversible = false
		}
		status.Migrations = append(status.Migrations, migrate.Info{Migration: metadata, State: state})
	}
	return status, nil
}

// Validate checks catalog, durable history and physical ownership, including
// absence of the next Up table. Pending claims require recovery instead.
func (r *Runner) Validate(ctx context.Context) error { _, err := r.Plan(ctx, migrate.Up); return err }
