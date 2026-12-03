// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package ql

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"math"
	"strconv"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/fieldhash"
	"github.com/go-gen-ecosystem/go-migrate/internal/source"
)

// Plan is one exact next table step. SQL includes the ownership index on CREATE.
// Target is a credential-free canonical-file fingerprint. Revision is the
// journal revision before execution; an empty Version is a bound no-op Up.
type Plan struct {
	ID, Target, Version, Description, Checksum, Table, Source, SQL, Marker, Shape string
	Direction                                                                     migrate.Direction
	Revision                                                                      int64
	Reversible                                                                    bool
	event                                                                         journalEvent
}

// Receipt is positive evidence for one atomic DDL and journal commit.
// Marker authorizes the ownership contract; it does not identify copied data.
type Receipt struct {
	Revision                                                          int64
	Version, Checksum, Table, Marker, Shape, PlanID, Target, Instance string
	Direction                                                         migrate.Direction
}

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

func sqlDigest(s string) string { hash := sha256.Sum256([]byte(s)); return hex.EncodeToString(hash[:]) }

func markerFor(instance, target string, revision int64, version, checksum, table string) string {
	return "gomigrate_ql_owner_" + fieldhash.Sum("go-migrate/ql/ownership/v1", instance, target, strconv.FormatInt(revision, 10), version, checksum, table)
}

func (r *Runner) history(state journalState) error {
	if len(state.Applied) > len(r.catalog.entries) {
		return migrate.ErrMissingMigration
	}
	for i, row := range state.Applied {
		entry := r.catalog.entries[i]
		if source.Compare(entry.metadata.Version, row.Version) != 0 {
			return migrate.ErrOutOfOrder
		}
		if entry.metadata.Checksum != row.Checksum || entry.up.Table != row.Table {
			return migrate.ErrChecksumMismatch
		}
	}
	return nil
}

func (r *Runner) prepare(tx *nativeTx, state journalState, dir migrate.Direction) (Plan, *catalogEntry, error) {
	if dir != migrate.Up && dir != migrate.Down {
		return Plan{}, nil, migrate.ErrInvalidArgument
	}
	if err := r.history(state); err != nil {
		return Plan{}, nil, err
	}
	plan := Plan{Target: state.Target, Direction: dir, Revision: state.Revision}
	index := len(state.Applied)
	if dir == migrate.Down {
		if index == 0 {
			return Plan{}, nil, migrate.ErrNotEnoughApplied
		}
		index--
	} else if index == len(r.catalog.entries) {
		plan.ID = fieldhash.Sum("go-migrate/ql/noop/v1", state.Target, state.Instance, strconv.FormatInt(state.Revision, 10), state.Head)
		return plan, nil, nil
	}
	if state.Revision == math.MaxInt64 {
		return Plan{}, nil, ErrControlState
	}
	entry := &r.catalog.entries[index]
	createSQL := entry.up.RenderUnquoted()
	plan.Version, plan.Description, plan.Checksum, plan.Table, plan.Source, plan.Reversible = entry.metadata.Version, entry.metadata.Description, entry.metadata.Checksum, entry.up.Table, entry.metadata.Source, entry.metadata.Reversible
	actual, err := readObject(tx, plan.Table)
	if err != nil {
		return Plan{}, nil, err
	}
	event := journalEvent{Receipt: Receipt{Revision: state.Revision + 1, Version: plan.Version, Checksum: plan.Checksum, Table: plan.Table, Target: state.Target, Instance: state.Instance, Direction: dir}, Description: plan.Description, Source: plan.Source}
	if dir == migrate.Up {
		if actual.Exists {
			return Plan{}, nil, errors.Join(migrate.ErrPlanChanged, ErrEvidence)
		}
		event.CreateRevision = state.Revision + 1
		plan.Marker = markerFor(state.Instance, state.Target, event.CreateRevision, plan.Version, plan.Checksum, plan.Table)
		plan.Shape = objectShape(createSQL+";", []objectIndex{{Name: plan.Marker, Column: "id()", Unique: true}})
		plan.SQL = createSQL + ";\nCREATE UNIQUE INDEX " + plan.Marker + " ON " + plan.Table + " (id());"
	} else {
		if !entry.metadata.Reversible {
			return Plan{}, nil, migrate.ErrIrreversible
		}
		created := state.Applied[index]
		if !actual.Exists || actual.Shape != created.Shape {
			return Plan{}, nil, errors.Join(migrate.ErrPlanChanged, ErrEvidence)
		}
		plan.Marker, plan.Shape = created.Marker, created.Shape
		event.CreateRevision = created.CreateRevision
		event.BeforeShape = actual.Shape
		plan.SQL = entry.down.RenderUnquoted() + ";"
	}
	event.Marker, event.Shape, event.SQLHash = plan.Marker, plan.Shape, sqlDigest(plan.SQL)
	event.PlanID = eventID(state, event)
	if _, err := encodeEvent(event); err != nil {
		return Plan{}, nil, err
	}
	plan.ID, plan.event = event.PlanID, event
	return plan, entry, nil
}

func eventID(state journalState, event journalEvent) string {
	return fieldhash.Sum("go-migrate/ql/plan/v1", state.Target, state.Instance, strconv.FormatInt(state.Revision, 10), state.Head, event.Direction.String(), event.Version, event.Description, event.Source, event.Checksum, event.Table, event.SQLHash, event.Marker, event.Shape, event.BeforeShape, strconv.FormatInt(event.CreateRevision, 10))
}

type objectIndex struct {
	Name, Column string
	Unique       bool
}
type objectState struct {
	Exists        bool
	Schema, Shape string
	Indexes       []objectIndex
}

func objectShape(schema string, indexes []objectIndex) string {
	fields := make([]string, 0, 2+3*len(indexes))
	fields = append(fields, "go-migrate/ql/object/v1", schema)
	for _, index := range indexes {
		fields = append(fields, index.Name, index.Column, strconv.FormatBool(index.Unique))
	}
	return fieldhash.Sum(fields...)
}

func readObject(tx *nativeTx, table string) (objectState, error) {
	rows, err := tx.rows("SELECT Schema FROM __Table WHERE Name == $1;", table)
	if err != nil {
		return objectState{}, err
	}
	if len(rows) == 0 {
		return objectState{}, nil
	}
	if len(rows) != 1 || len(rows[0]) != 1 {
		return objectState{}, ErrEvidence
	}
	schema, ok := rows[0][0].(string)
	if !ok || schema == "" {
		return objectState{}, ErrEvidence
	}
	out := objectState{Exists: true, Schema: schema}
	rows, err = tx.rows("SELECT Name, ColumnName, IsUnique FROM __Index WHERE TableName == $1 ORDER BY Name, ColumnName;", table)
	if err != nil {
		return objectState{}, err
	}
	for _, row := range rows {
		if len(row) != 3 {
			return objectState{}, ErrEvidence
		}
		name, ok1 := row[0].(string)
		column, ok2 := row[1].(string)
		unique, ok3 := row[2].(bool)
		if !ok1 || !ok2 || !ok3 {
			return objectState{}, ErrEvidence
		}
		out.Indexes = append(out.Indexes, objectIndex{Name: name, Column: column, Unique: unique})
	}
	out.Shape = objectShape(out.Schema, out.Indexes)
	return out, nil
}
