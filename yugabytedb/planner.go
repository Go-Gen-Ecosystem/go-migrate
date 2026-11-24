// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package yugabytedb

import (
	"context"
	"fmt"
	"slices"
	"strconv"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/fieldhash"
	"github.com/go-gen-ecosystem/go-migrate/internal/pgwirename"
	"github.com/go-gen-ecosystem/go-migrate/internal/source"
)

// Plan describes one exact, target-bound table statement. An empty Version is
// a no-op Up, whose ID still binds the observed coordinator and source history.
type Plan struct {
	ID, Version, Description, Source, Checksum, Table, SQL, Marker, Target string
	Revision                                                               int64
	Direction                                                              migrate.Direction
}

type pendingClaimError struct{}

func (pendingClaimError) Error() string {
	return "pending YugabyteDB claim requires inspect-claim and evidence-based resume"
}
func (pendingClaimError) Unwrap() error         { return migrate.ErrDirty }
func validDirection(dir migrate.Direction) bool { return dir == migrate.Up || dir == migrate.Down }
func validSchema(s string) bool                 { return pgwirename.ValidYugabyteSchema(s) }
func identityOf(e tableEvidence) tableIdentity {
	return tableIdentity{OID: e.OID, RelFileNode: e.RelFileNode, Fingerprint: e.Fingerprint, Marker: e.Marker}
}

func selectStep(c *Catalog, s storedState, dir migrate.Direction) (*catalogEntry, error) {
	if c == nil || !validDirection(dir) {
		return nil, migrate.ErrInvalidArgument
	}
	if s.Payload.Pending != nil {
		return nil, pendingClaimError{}
	}
	if err := checkHistory(c, s.Payload.Applied); err != nil {
		return nil, err
	}
	n := len(s.Payload.Applied)
	if dir == migrate.Down {
		if n == 0 {
			return nil, migrate.ErrNotEnoughApplied
		}
		if !c.entries[n-1].metadata.Reversible {
			return nil, migrate.ErrIrreversible
		}
		return &c.entries[n-1], nil
	}
	if n == len(c.entries) {
		return nil, nil
	}
	if n >= maxApplied {
		return nil, ErrControlState
	}
	return &c.entries[n], nil
}
func checkHistory(c *Catalog, rows []appliedRecord) error {
	if len(rows) > len(c.entries) {
		return migrate.ErrMissingMigration
	}
	for i, row := range rows {
		entry := c.entries[i]
		switch source.Compare(entry.metadata.Version, row.Version) {
		case -1:
			return migrate.ErrOutOfOrder
		case 1:
			return migrate.ErrMissingMigration
		}
		if row.Checksum != entry.metadata.Checksum || row.Table != entry.up.Table {
			return migrate.ErrChecksumMismatch
		}
	}
	return nil
}
func (r *Runner) prepare(ctx context.Context, b lockedBackend, s storedState, dir migrate.Direction) (Plan, appliedRecord, tableIdentity, error) {
	entry, err := selectStep(r.catalog, s, dir)
	if err != nil {
		return Plan{}, appliedRecord{}, tableIdentity{}, err
	}
	plan := Plan{Target: s.Target, Revision: s.Revision, Direction: dir}
	if entry == nil {
		plan.ID = planFingerprint(s, s.Revision, dir, appliedRecord{}, "", tableIdentity{})
		return plan, appliedRecord{}, tableIdentity{}, nil
	}
	var row appliedRecord
	if dir == migrate.Up {
		meta := entry.metadata
		row = appliedRecord{Version: meta.Version, Description: meta.Description, Source: meta.Source, Checksum: meta.Checksum, Table: entry.up.Table, Columns: slices.Clone(entry.up.Columns), PrimaryKey: entry.up.PrimaryKey, Revision: s.Revision}
		row.Marker = markerFor(s, s.Revision, row.Version, row.Checksum)
	} else {
		row = s.Payload.Applied[len(s.Payload.Applied)-1]
	}
	actual, err := b.object(ctx, row.Table)
	if err != nil {
		return Plan{}, appliedRecord{}, tableIdentity{}, err
	}
	before := identityOf(actual)
	if dir == migrate.Up {
		if actual.Exists || before != (tableIdentity{}) {
			return Plan{}, appliedRecord{}, tableIdentity{}, fmt.Errorf("next table must be absent: %w", ErrEvidence)
		}
	} else if !actual.Exists || before != row.Object || !actual.matches(recordStatement(row), row.Marker) {
		return Plan{}, appliedRecord{}, tableIdentity{}, fmt.Errorf("installed table identity or definition changed: %w", ErrEvidence)
	}
	claim := claimRecord{Direction: dir, Migration: row, Schema: r.schema}
	sql, err := claimSQL(claim)
	if err != nil {
		return Plan{}, appliedRecord{}, tableIdentity{}, err
	}
	plan.Version, plan.Description, plan.Source, plan.Checksum, plan.Table, plan.SQL, plan.Marker = row.Version, row.Description, row.Source, row.Checksum, row.Table, sql, row.Marker
	plan.Description, plan.Source = entry.metadata.Description, entry.metadata.Source
	fingerprintRow := row
	fingerprintRow.Description, fingerprintRow.Source = plan.Description, plan.Source
	plan.ID = planFingerprint(s, s.Revision, dir, fingerprintRow, sql, before)
	return plan, row, before, nil
}
func planFingerprint(s storedState, revision int64, dir migrate.Direction, row appliedRecord, sql string, before tableIdentity) string {
	fields := make([]string, 0, 19+len(s.Payload.Applied)*8)
	fields = append(fields, "go-migrate/yugabytedb/plan/v1/default-ddl", s.Target, s.Epoch, strconv.FormatUint(uint64(s.ControlOID), 10), strconv.FormatInt(revision, 10), dir.String(), row.Version, row.Description, row.Source, row.Checksum, row.Table, row.Marker, sql, strconv.FormatUint(uint64(before.OID), 10), strconv.FormatUint(uint64(before.RelFileNode), 10), before.Fingerprint, before.Marker)
	for _, a := range s.Payload.Applied {
		fields = append(fields, a.Version, a.Checksum, a.Marker, strconv.FormatInt(a.Revision, 10), strconv.FormatUint(uint64(a.Object.OID), 10), strconv.FormatUint(uint64(a.Object.RelFileNode), 10), a.Object.Fingerprint, a.Object.Marker)
	}
	return fieldhash.Sum(fields...)
}
