// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package firebird

import (
	"errors"
	"fmt"
	"math"
	"strconv"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/fieldhash"
	"github.com/go-gen-ecosystem/go-migrate/internal/source"
)

// Plan describes one Firebird table change. An empty Version means the Up
// catalog is current. ID binds the exact statement to a database and revision.
type Plan struct {
	ID, Target, Version, Description, Checksum, Table, Source, SQL string
	Direction                                                      migrate.Direction
	Revision                                                       int64
	Reversible                                                     bool
}

// Receipt records one committed change. Revision is the revision after it.
// Incarnation and Shape identify the table created by Up or removed by Down.
type Receipt struct {
	Revision                                             int64
	Version, Checksum, Table, Incarnation, Shape, PlanID string
	Direction                                            migrate.Direction
}

type journalState struct {
	Instance, Target string
	Revision         int64
	Applied          []Receipt
}

// ErrControlState means the database cannot establish a consistent migration
// journal for this target. An operator must inspect the control tables.
var ErrControlState = errors.New("invalid Firebird migration journal")

func validDigest(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func nextEntry(c *Catalog, st journalState, dir migrate.Direction) (*catalogEntry, error) {
	if c == nil || dir != migrate.Up && dir != migrate.Down {
		return nil, migrate.ErrInvalidArgument
	}
	if !validDigest(st.Instance) || !validDigest(st.Target) || st.Revision < 0 {
		return nil, ErrControlState
	}
	var previous int64
	for i, row := range st.Applied {
		if row.Direction != migrate.Up || row.Revision <= previous || row.Revision > st.Revision ||
			!validDigest(row.PlanID) || !validDigest(row.Incarnation) || !validDigest(row.Shape) {
			return nil, ErrControlState
		}
		if i >= len(c.entries) || source.Compare(c.entries[i].metadata.Version, row.Version) > 0 {
			return nil, fmt.Errorf("version %s: %w", row.Version, migrate.ErrMissingMigration)
		}
		entry := &c.entries[i]
		switch {
		case entry.metadata.Version != row.Version:
			return nil, migrate.ErrOutOfOrder
		case entry.metadata.Checksum != row.Checksum:
			return nil, fmt.Errorf("version %s: %w", row.Version, migrate.ErrChecksumMismatch)
		case entry.up.Table != row.Table:
			return nil, ErrControlState
		}
		previous = row.Revision
	}
	n := len(st.Applied)
	if dir == migrate.Down {
		if n == 0 {
			return nil, migrate.ErrNotEnoughApplied
		}
		entry := &c.entries[n-1]
		if !entry.metadata.Reversible {
			return nil, migrate.ErrIrreversible
		}
		return entry, nil
	}
	if n == len(c.entries) {
		return nil, nil
	}
	return &c.entries[n], nil
}

func buildPlan(entry *catalogEntry, st journalState, dir migrate.Direction, actual objectState) (Plan, error) {
	plan := Plan{Direction: dir, Revision: st.Revision, Target: st.Target}
	if entry == nil {
		return plan, nil
	}
	if st.Revision == math.MaxInt64 {
		return Plan{}, ErrControlState
	}
	statement := entry.up
	if dir == migrate.Down {
		row := st.Applied[len(st.Applied)-1]
		if err := row.checkTable(actual); err != nil {
			return Plan{}, err
		}
		statement = entry.down
	} else if err := entry.checkAvailable(actual); err != nil {
		return Plan{}, err
	}
	plan.Version, plan.Source, plan.Checksum = entry.metadata.Version, entry.metadata.Source, entry.metadata.Checksum
	plan.Description = entry.metadata.Description
	plan.Reversible = entry.metadata.Reversible
	plan.Table, plan.SQL = statement.Table, statement.canonicalSQL()
	plan.ID = fieldhash.Sum("go-migrate/firebird/step/v1", plan.Target, st.Instance, strconv.FormatInt(plan.Revision, 10),
		plan.Direction.String(), plan.Version, plan.Source, plan.Checksum, plan.Table, plan.SQL, actual.Incarnation, actual.Shape)
	return plan, nil
}

func (row Receipt) checkTable(actual objectState) error {
	if !actual.Exists || actual.Incarnation != row.Incarnation || actual.Shape != row.Shape {
		return fmt.Errorf("version %s: the recorded Firebird table has changed: %w", row.Version, migrate.ErrPlanChanged)
	}
	return nil
}

func (entry *catalogEntry) checkAvailable(actual objectState) error {
	if actual.Exists {
		return fmt.Errorf("version %s: the target table already exists: %w", entry.metadata.Version, migrate.ErrPlanChanged)
	}
	return nil
}
