// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package rqlite

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"math"
	"strconv"
	"strings"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/fieldhash"
	"github.com/go-gen-ecosystem/go-migrate/internal/source"
)

// Plan describes one exact next CREATE or last-applied DROP, scoped to the
// current external target, binding revision and journal head. Markers authorize
// only the explicit ownership contract, not physical identity of copied tables.
type Plan struct {
	ID, Version, Description, Source, Checksum, Table, SQL, Marker string
	Direction                                                      migrate.Direction
	Binding                                                        Binding
	JournalEpoch                                                   string
	Revision                                                       int64
	// AutomaticRollback requires a marked installation and a matching Down file.
	// Execute checks the physical table again before applying a DROP.
	AutomaticRollback bool
	event             eventRecord
	storedSQL         string
	physical          []any
}

func hashSQL(sql string) string {
	digest := sha256.Sum256([]byte(sql))
	return hex.EncodeToString(digest[:])
}

func createSQL(statement Statement, binding Binding, epoch string, revision int64, version, checksum string, marked bool) (qualified, stored, marker string) {
	stored = statement.canonicalSQL()
	if marked {
		marker = "gm_owned_" + fieldhash.Sum("go-migrate/rqlite/ownership/v1", binding.Target.DeploymentID, binding.Target.RestoreGeneration, strconv.FormatInt(binding.Revision, 10), binding.Instance, binding.Endpoint, epoch, strconv.FormatInt(revision, 10), version, checksum)
		stored = strings.TrimSuffix(stored, ")") + `, CONSTRAINT "` + marker + `" CHECK (1))`
	}
	qualified = strings.Replace(stored, `CREATE TABLE `, `CREATE TABLE "main".`, 1)
	return qualified, stored, marker
}

func (r *Runner) checkHistory(state journalState) error {
	if len(state.Applied) > len(r.catalog.entries) {
		return migrate.ErrMissingMigration
	}
	for i, applied := range state.Applied {
		entry := r.catalog.entries[i]
		if source.Compare(applied.Version, entry.metadata.Version) != 0 {
			return migrate.ErrOutOfOrder
		}
		if applied.Checksum != entry.metadata.Checksum || applied.Table != entry.up.Table {
			return migrate.ErrChecksumMismatch
		}
	}
	return nil
}

func (r *Runner) prepare(ctx context.Context, direction migrate.Direction) (Plan, journalState, error) {
	if err := r.check(ctx, true); err != nil {
		return Plan{}, journalState{}, err
	}
	if direction != migrate.Up && direction != migrate.Down {
		return Plan{}, journalState{}, migrate.ErrInvalidArgument
	}
	state, err := r.readState(ctx, "")
	if err != nil {
		return Plan{}, journalState{}, err
	}
	if err := r.checkHistory(state); err != nil {
		return Plan{}, journalState{}, err
	}
	plan := Plan{Direction: direction, Binding: state.Binding, JournalEpoch: state.Epoch, Revision: state.Revision}
	index := len(state.Applied)
	if direction == migrate.Down {
		if index == 0 {
			return Plan{}, journalState{}, migrate.ErrNotEnoughApplied
		}
		index--
	} else if index == len(r.catalog.entries) {
		plan.ID = fieldhash.Sum("go-migrate/rqlite/noop/v1", state.Binding.Target.DeploymentID, state.Binding.Target.RestoreGeneration, state.Binding.Instance, state.Binding.Endpoint, strconv.FormatInt(state.Binding.Revision, 10), state.Epoch, state.Head, strconv.FormatInt(state.Revision, 10), strconv.FormatBool(r.options.MarkedOwnership))
		return plan, state, nil
	}
	entry := r.catalog.entries[index]
	if state.Revision == math.MaxInt64 {
		return Plan{}, journalState{}, errJournal
	}
	plan.Version, plan.Description, plan.Source, plan.Checksum, plan.Table = entry.metadata.Version, entry.metadata.Description, entry.metadata.Source, entry.metadata.Checksum, entry.up.Table
	event := eventRecord{Sequence: state.Revision + 1, Binding: state.Binding, Version: plan.Version, Description: plan.Description, Source: plan.Source, Checksum: plan.Checksum, Table: plan.Table, Direction: direction}
	if direction == migrate.Up {
		event.Marked, event.CreateRevision = r.options.MarkedOwnership, state.Revision+1
		plan.SQL, plan.storedSQL, plan.Marker = createSQL(entry.up, state.Binding, state.Epoch, event.CreateRevision, plan.Version, plan.Checksum, event.Marked)
		plan.physical = []any{`NOT EXISTS (SELECT 1 FROM main.sqlite_schema WHERE name = ? COLLATE NOCASE OR tbl_name = ? COLLATE NOCASE)`, plan.Table, plan.Table}
	} else {
		created := state.Applied[index]
		if !entry.metadata.Reversible || !created.Marked || !r.options.MarkedOwnership {
			return Plan{}, journalState{}, migrate.ErrIrreversible
		}
		event.Marked, event.CreateRevision = created.Marked, created.CreateRevision
		_, plan.storedSQL, plan.Marker = createSQL(entry.up, created.Binding, state.Epoch, created.CreateRevision, plan.Version, plan.Checksum, true)
		plan.SQL, err = entry.down.SQL()
		if err != nil {
			return Plan{}, journalState{}, err
		}
		plan.physical = dropPredicate(entry.up, plan.storedSQL)
	}
	if err := r.checkPhysical(ctx, plan.physical); err != nil {
		return Plan{}, journalState{}, err
	}
	event.SQLHash = hashSQL(plan.SQL)
	event.PlanID = eventPlanID(event, state.Epoch, state.Revision, state.Head)
	if _, err := eventPayload(event); err != nil {
		return Plan{}, journalState{}, err
	}
	plan.ID, plan.event = event.PlanID, event
	plan.AutomaticRollback = plan.Marker != "" && entry.metadata.Reversible
	final, err := r.anchor(ctx)
	if err != nil {
		return Plan{}, journalState{}, err
	}
	if final != state.journalAnchor {
		return Plan{}, journalState{}, migrate.ErrPlanChanged
	}
	return plan, state, nil
}

func dropPredicate(statement Statement, storedSQL string) []any {
	index := ""
	for _, column := range statement.Columns {
		if column.Name == statement.PrimaryKey && column.Type == "TEXT" {
			index = "sqlite_autoindex_" + statement.Table + "_1"
		}
	}
	// SQLite cannot safely resolve arbitrary view/trigger dependencies here.
	// Refuse all main views/triggers, user indexes on this table and inbound FKs,
	// rather than risk collateral invalidation, implicit DELETE or FK cascades.
	predicate := `EXISTS (SELECT 1 FROM main.sqlite_schema WHERE name = ? COLLATE NOCASE AND type = 'table' AND sql = ?) AND NOT EXISTS (SELECT 1 FROM main.sqlite_schema WHERE type IN ('view', 'trigger') OR name = 'pragma_foreign_key_list' COLLATE NOCASE) AND NOT EXISTS (SELECT 1 FROM main.sqlite_schema WHERE tbl_name = ? COLLATE NOCASE AND name != ? COLLATE NOCASE AND NOT (type = 'index' AND name = ? AND sql IS NULL)) AND NOT EXISTS (SELECT 1 FROM main.sqlite_schema AS s JOIN pragma_foreign_key_list(s.name, 'main') AS f WHERE s.type = 'table' AND f."table" = ? COLLATE NOCASE)`
	return []any{predicate, statement.Table, storedSQL, statement.Table, statement.Table, index, statement.Table}
}

func (r *Runner) checkPhysical(ctx context.Context, predicate []any) error {
	query := `SELECT name FROM main.sqlite_schema WHERE name = 'gomigrate_target' AND (` + predicate[0].(string) + `)`
	statement := append([]any{query}, predicate[1:]...)
	results, err := r.client.request(ctx, [][]any{statement}, false)
	if err != nil {
		return err
	}
	rows, err := queryValues(results[0], []string{"name"}, []string{"text"})
	if err != nil || len(rows) != 1 {
		return errors.Join(migrate.ErrPlanChanged, errInspection)
	}
	return nil
}
