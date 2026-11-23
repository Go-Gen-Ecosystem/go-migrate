// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package firebird

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"math"
	"slices"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/nativecatalog"
	"github.com/go-gen-ecosystem/go-migrate/internal/source"
	"github.com/nakagami/firebirdsql"
)

const (
	journalControl    = "GOMIGRATE_FB_CONTROL"
	journalHistory    = "GOMIGRATE_FB_HISTORY"
	journalControlDDL = `CREATE TABLE GOMIGRATE_FB_CONTROL (
SINGLETON SMALLINT NOT NULL, INSTANCE CHAR(64) CHARACTER SET ASCII NOT NULL,
TARGET CHAR(64) CHARACTER SET ASCII NOT NULL, CONTROL_ID SMALLINT NOT NULL,
HISTORY_ID SMALLINT NOT NULL, REVISION BIGINT NOT NULL,
CONSTRAINT GOMIGRATE_FB_CONTROL_PK PRIMARY KEY (SINGLETON))`
	journalHistoryDDL = `CREATE TABLE GOMIGRATE_FB_HISTORY (
REVISION BIGINT NOT NULL, PLAN_ID CHAR(64) CHARACTER SET ASCII NOT NULL,
VERSION_LABEL VARCHAR(128) CHARACTER SET ASCII NOT NULL, DIRECTION SMALLINT NOT NULL,
CHECKSUM CHAR(64) CHARACTER SET ASCII NOT NULL, TABLE_NAME VARCHAR(63) CHARACTER SET ASCII NOT NULL,
INCARNATION CHAR(64) CHARACTER SET ASCII NOT NULL, SHAPE CHAR(64) CHARACTER SET ASCII NOT NULL,
CONSTRAINT GOMIGRATE_FB_HISTORY_PK PRIMARY KEY (REVISION), CONSTRAINT GOMIGRATE_FB_PLAN UNIQUE (PLAN_ID))`
	journalVersionDDL     = `CREATE INDEX GOMIGRATE_FB_VERSION ON GOMIGRATE_FB_HISTORY (VERSION_LABEL, REVISION)`
	journalReceiptColumns = `REVISION, VERSION_LABEL, TRIM(CHECKSUM), TABLE_NAME, TRIM(INCARNATION), TRIM(SHAPE), TRIM(PLAN_ID), DIRECTION`
	journalControlQuery   = `SELECT FIRST 2 SINGLETON, TRIM(INSTANCE), TRIM(TARGET), CONTROL_ID, HISTORY_ID, REVISION FROM GOMIGRATE_FB_CONTROL`
	journalLockQuery      = `UPDATE GOMIGRATE_FB_CONTROL SET REVISION = REVISION WHERE SINGLETON = 1 RETURNING REVISION`
	journalCountsQuery    = `SELECT COUNT(*), COALESCE(MIN(REVISION), 0), COALESCE(MAX(REVISION), 0), COALESCE(SUM(CASE WHEN DIRECTION NOT IN (0, 1) THEN 1 ELSE 0 END), 0) FROM GOMIGRATE_FB_HISTORY`
	journalAppliedQuery   = `SELECT FIRST 10001 ` + journalReceiptColumns + ` FROM GOMIGRATE_FB_HISTORY h
WHERE DIRECTION = 0 AND NOT EXISTS (SELECT 1 FROM GOMIGRATE_FB_HISTORY newer WHERE newer.VERSION_LABEL = h.VERSION_LABEL AND newer.REVISION > h.REVISION)
ORDER BY REVISION`
)

type journalColumn struct {
	name                   string
	fieldType, size, chars int
}

type journalIndex struct {
	name, constraint string
	unique           int
	columns          []string
}

type journalTable struct {
	name    string
	columns []journalColumn
	indexes []journalIndex
}

var journalTables = []journalTable{
	{name: journalControl, columns: []journalColumn{
		{"SINGLETON", 7, 2, 0}, {"INSTANCE", 14, 64, 2}, {"TARGET", 14, 64, 2},
		{"CONTROL_ID", 7, 2, 0}, {"HISTORY_ID", 7, 2, 0}, {"REVISION", 16, 8, 0},
	}, indexes: []journalIndex{{"GOMIGRATE_FB_CONTROL_PK", "PRIMARY KEY", 1, []string{"SINGLETON"}}}},
	{name: journalHistory, columns: []journalColumn{
		{"REVISION", 16, 8, 0}, {"PLAN_ID", 14, 64, 2}, {"VERSION_LABEL", 37, 128, 2}, {"DIRECTION", 7, 2, 0},
		{"CHECKSUM", 14, 64, 2}, {"TABLE_NAME", 37, 63, 2}, {"INCARNATION", 14, 64, 2}, {"SHAPE", 14, 64, 2},
	}, indexes: []journalIndex{
		{"GOMIGRATE_FB_HISTORY_PK", "PRIMARY KEY", 1, []string{"REVISION"}},
		{"GOMIGRATE_FB_PLAN", "UNIQUE", 1, []string{"PLAN_ID"}},
		{"GOMIGRATE_FB_VERSION", "", 0, []string{"VERSION_LABEL", "REVISION"}},
	}},
}

const journalRelationQuery = `SELECT FIRST 2 RDB$RELATION_ID, COALESCE(RDB$SYSTEM_FLAG, 0), COALESCE(RDB$RELATION_TYPE, 0),
CASE WHEN RDB$VIEW_BLR IS NOT NULL OR RDB$EXTERNAL_FILE IS NOT NULL THEN 1 ELSE 0 END
FROM RDB$RELATIONS WHERE RDB$RELATION_NAME = ?`

const journalColumnsQuery = `SELECT TRIM(rf.RDB$FIELD_NAME), rf.RDB$FIELD_POSITION, f.RDB$FIELD_TYPE, f.RDB$FIELD_LENGTH,
COALESCE(f.RDB$FIELD_SUB_TYPE, 0), COALESCE(f.RDB$FIELD_SCALE, 0), COALESCE(f.RDB$CHARACTER_SET_ID, 0),
COALESCE(rf.RDB$COLLATION_ID, f.RDB$COLLATION_ID, 0), COALESCE(rf.RDB$NULL_FLAG, 0), COALESCE(rf.RDB$UPDATE_FLAG, 1),
CASE WHEN rf.RDB$DEFAULT_VALUE IS NOT NULL OR f.RDB$DEFAULT_VALUE IS NOT NULL OR f.RDB$VALIDATION_BLR IS NOT NULL
OR f.RDB$COMPUTED_BLR IS NOT NULL OR f.RDB$DIMENSIONS IS NOT NULL OR rf.RDB$IDENTITY_TYPE IS NOT NULL OR rf.RDB$GENERATOR_NAME IS NOT NULL THEN 1 ELSE 0 END
FROM RDB$RELATION_FIELDS rf JOIN RDB$FIELDS f ON f.RDB$FIELD_NAME = rf.RDB$FIELD_SOURCE
WHERE rf.RDB$RELATION_NAME = ? ORDER BY rf.RDB$FIELD_POSITION`

const journalConstraintsQuery = `SELECT TRIM(RDB$CONSTRAINT_NAME), TRIM(RDB$CONSTRAINT_TYPE), TRIM(COALESCE(RDB$INDEX_NAME, '')),
TRIM(RDB$DEFERRABLE), TRIM(RDB$INITIALLY_DEFERRED)
FROM RDB$RELATION_CONSTRAINTS WHERE RDB$RELATION_NAME = ? AND RDB$CONSTRAINT_TYPE <> 'NOT NULL' ORDER BY RDB$CONSTRAINT_NAME`

const journalIndexesQuery = `SELECT TRIM(i.RDB$INDEX_NAME), COALESCE(i.RDB$UNIQUE_FLAG, 0), COALESCE(i.RDB$INDEX_INACTIVE, 0),
COALESCE(i.RDB$INDEX_TYPE, 0), i.RDB$SEGMENT_COUNT,
CASE WHEN i.RDB$EXPRESSION_BLR IS NOT NULL OR i.RDB$FOREIGN_KEY IS NOT NULL OR i.RDB$CONDITION_BLR IS NOT NULL THEN 1 ELSE 0 END,
TRIM(s.RDB$FIELD_NAME), s.RDB$FIELD_POSITION
FROM RDB$INDICES i LEFT JOIN RDB$INDEX_SEGMENTS s ON s.RDB$INDEX_NAME = i.RDB$INDEX_NAME
WHERE i.RDB$RELATION_NAME = ? ORDER BY i.RDB$INDEX_NAME, s.RDB$FIELD_POSITION`

// All SQL stays on the caller's explicit transaction. Bootstrap separates
// metadata from data because Firebird exposes new relation IDs at DDL commit.
// Each phase uses a snapshot so concurrent commits cannot mix metadata or
// control/history revisions across its independent inspection statements.
func initializeJournal(ctx context.Context, db *sql.DB) error {
	if db == nil {
		return migrate.ErrInvalidArgument
	}
	var identity string
	err := withTransaction(ctx, db, sql.LevelRepeatableRead, true, func(tx *sql.Tx) error {
		target, err := readTarget(ctx, tx)
		if err != nil {
			return err
		}
		identity = target.Identity
		ids, err := inspectJournalTables(ctx, tx)
		if err != nil {
			return err
		}
		if ids[0] != 0 {
			return nil
		}
		for _, ddl := range []string{journalControlDDL, journalHistoryDDL, journalVersionDDL} {
			if _, err := tx.ExecContext(ctx, ddl); err != nil {
				return databaseError(ctx, err)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	return withTransaction(ctx, db, sql.LevelRepeatableRead, true, func(tx *sql.Tx) error {
		target, err := readTarget(ctx, tx)
		if err != nil {
			return err
		}
		if target.Identity != identity {
			return migrate.ErrApprovalTarget
		}
		ids, err := inspectJournalTables(ctx, tx)
		if err != nil || ids[0] == 0 {
			return errors.Join(ErrControlState, err)
		}
		state, found, err := readJournalControl(ctx, tx, target.Identity, ids)
		if err != nil {
			return err
		}
		if found {
			_, err = readJournalApplied(ctx, tx, state)
			return err
		}
		if err := checkJournalCounts(ctx, tx, 0); err != nil {
			return err
		}
		var random [32]byte
		if _, err := rand.Read(random[:]); err != nil {
			return databaseError(ctx, err)
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO GOMIGRATE_FB_CONTROL (SINGLETON, INSTANCE, TARGET, CONTROL_ID, HISTORY_ID, REVISION) VALUES (1, ?, ?, ?, ?, 0)`,
			hex.EncodeToString(random[:]), target.Identity, ids[0], ids[1])
		if err != nil {
			return databaseError(ctx, err)
		}
		return nil
	})
}

func inspectJournalTables(ctx context.Context, tx *sql.Tx) ([2]int64, error) {
	var ids [2]int64
	for i, table := range journalTables {
		id, err := inspectJournalTable(ctx, tx, table)
		if err != nil {
			return ids, err
		}
		ids[i] = id
	}
	if (ids[0] == 0) != (ids[1] == 0) {
		return ids, ErrControlState
	}
	return ids, nil
}

func inspectJournalTable(ctx context.Context, tx *sql.Tx, table journalTable) (int64, error) {
	rows, err := tx.QueryContext(ctx, journalRelationQuery, table.name)
	if err != nil {
		return 0, databaseError(ctx, err)
	}
	var id int64
	if rows.Next() {
		var system, kind, foreign int
		if err := rows.Scan(&id, &system, &kind, &foreign); err != nil || id <= 0 || system != 0 || kind != 0 || foreign != 0 {
			_ = rows.Close()
			return 0, errors.Join(ErrControlState, ctx.Err())
		}
		if rows.Next() {
			_ = rows.Close()
			return 0, ErrControlState
		}
	}
	if err := closeJournalRows(ctx, rows); err != nil || id == 0 {
		return id, err
	}
	if err := inspectJournalColumns(ctx, tx, table); err != nil {
		return 0, err
	}
	if err := inspectJournalConstraints(ctx, tx, table); err != nil {
		return 0, err
	}
	if err := inspectJournalIndexes(ctx, tx, table); err != nil {
		return 0, err
	}
	var triggers int64
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM RDB$TRIGGERS WHERE RDB$RELATION_NAME = ?`, table.name).Scan(&triggers); err != nil {
		return 0, databaseError(ctx, err)
	}
	if triggers != 0 {
		return 0, ErrControlState
	}
	return id, nil
}

func inspectJournalColumns(ctx context.Context, tx *sql.Tx, table journalTable) error {
	rows, err := tx.QueryContext(ctx, journalColumnsQuery, table.name)
	if err != nil {
		return databaseError(ctx, err)
	}
	defer func() { _ = rows.Close() }()
	n := 0
	for rows.Next() {
		var name string
		var position, fieldType, size, subtype, scale, chars, collation, notNull, update, foreign int
		if err := rows.Scan(&name, &position, &fieldType, &size, &subtype, &scale, &chars, &collation, &notNull, &update, &foreign); err != nil {
			return databaseError(ctx, err)
		}
		if n >= len(table.columns) {
			return ErrControlState
		}
		want := table.columns[n]
		if name != want.name || position != n || fieldType != want.fieldType || size != want.size || chars != want.chars ||
			subtype != 0 || scale != 0 || collation != 0 || notNull != 1 || update != 1 || foreign != 0 {
			return ErrControlState
		}
		n++
	}
	if err := closeJournalRows(ctx, rows); err != nil {
		return err
	}
	if n != len(table.columns) {
		return ErrControlState
	}
	return nil
}

func inspectJournalConstraints(ctx context.Context, tx *sql.Tx, table journalTable) error {
	rows, err := tx.QueryContext(ctx, journalConstraintsQuery, table.name)
	if err != nil {
		return databaseError(ctx, err)
	}
	defer func() { _ = rows.Close() }()
	seen := make(map[string]bool, len(table.indexes))
	for rows.Next() {
		var name, kind, index, deferrable, deferred string
		if err := rows.Scan(&name, &kind, &index, &deferrable, &deferred); err != nil {
			return databaseError(ctx, err)
		}
		want, ok := journalIndexNamed(table, name)
		if !ok || seen[name] || want.constraint == "" || kind != want.constraint || index != name || deferrable != "NO" || deferred != "NO" {
			return ErrControlState
		}
		seen[name] = true
	}
	if err := closeJournalRows(ctx, rows); err != nil {
		return err
	}
	for _, want := range table.indexes {
		if want.constraint != "" && !seen[want.name] {
			return ErrControlState
		}
	}
	return nil
}

func inspectJournalIndexes(ctx context.Context, tx *sql.Tx, table journalTable) error {
	rows, err := tx.QueryContext(ctx, journalIndexesQuery, table.name)
	if err != nil {
		return databaseError(ctx, err)
	}
	defer func() { _ = rows.Close() }()
	seen := make(map[string]int, len(table.indexes))
	for rows.Next() {
		var name, field string
		var unique, inactive, descending, segments, foreign, position int
		if err := rows.Scan(&name, &unique, &inactive, &descending, &segments, &foreign, &field, &position); err != nil {
			return databaseError(ctx, err)
		}
		want, ok := journalIndexNamed(table, name)
		if !ok || unique != want.unique || inactive != 0 || descending != 0 || foreign != 0 || segments != len(want.columns) ||
			position != seen[name] || position >= len(want.columns) || field != want.columns[position] {
			return ErrControlState
		}
		seen[name]++
	}
	if err := closeJournalRows(ctx, rows); err != nil {
		return err
	}
	for _, want := range table.indexes {
		if seen[want.name] != len(want.columns) {
			return ErrControlState
		}
	}
	return nil
}

func journalIndexNamed(table journalTable, name string) (journalIndex, bool) {
	for _, index := range table.indexes {
		if index.name == name {
			return index, true
		}
	}
	return journalIndex{}, false
}

func loadJournal(ctx context.Context, tx *sql.Tx, lock bool) (journalState, error) {
	state, err := loadJournalHeader(ctx, tx, lock)
	if err != nil {
		return journalState{}, err
	}
	return readJournalApplied(ctx, tx, state)
}

// Receipt reconciliation only needs the verified header and an indexed lookup;
// it need not enumerate the applied stack or count lifetime receipts again.
func loadJournalHeader(ctx context.Context, tx *sql.Tx, lock bool) (journalState, error) {
	if tx == nil {
		return journalState{}, migrate.ErrInvalidArgument
	}
	target, err := readTarget(ctx, tx)
	if err != nil {
		return journalState{}, err
	}
	ids, err := inspectJournalTables(ctx, tx)
	if err != nil || ids[0] == 0 {
		return journalState{}, errors.Join(ErrControlState, err)
	}
	if lock {
		var revision int64
		if err := tx.QueryRowContext(ctx, journalLockQuery).Scan(&revision); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return journalState{}, ErrControlState
			}
			var fb *firebirdsql.FbError
			if ctx.Err() == nil && errors.As(err, &fb) && fb != nil && fb.SQLCode == -913 &&
				(slices.Contains(fb.GDSCodes, firebirdsql.ISCDeadlock) || slices.Contains(fb.GDSCodes, firebirdsql.ISCUpdateConflict)) {
				return journalState{}, errors.Join(ErrCoordinatorBusy, databaseError(ctx, err))
			}
			return journalState{}, databaseError(ctx, err)
		}
	}
	state, found, err := readJournalControl(ctx, tx, target.Identity, ids)
	if err != nil || !found {
		return journalState{}, errors.Join(ErrControlState, err)
	}
	return state, nil
}

func readJournalControl(ctx context.Context, tx *sql.Tx, target string, ids [2]int64) (journalState, bool, error) {
	var state journalState
	rows, err := tx.QueryContext(ctx, journalControlQuery)
	if err != nil {
		return state, false, databaseError(ctx, err)
	}
	defer func() { _ = rows.Close() }()
	found := rows.Next()
	if found {
		var singleton int
		var control, history int64
		if err := rows.Scan(&singleton, &state.Instance, &state.Target, &control, &history, &state.Revision); err != nil {
			return state, false, databaseError(ctx, err)
		}
		if singleton != 1 || !validDigest(state.Instance) || !validDigest(state.Target) || state.Target != target || state.Revision < 0 ||
			control != ids[0] || history != ids[1] || rows.Next() {
			return state, false, ErrControlState
		}
	}
	return state, found, closeJournalRows(ctx, rows)
}

func checkJournalCounts(ctx context.Context, tx *sql.Tx, revision int64) error {
	var count, first, last, invalidDirection int64
	if err := tx.QueryRowContext(ctx, journalCountsQuery).Scan(&count, &first, &last, &invalidDirection); err != nil {
		return databaseError(ctx, err)
	}
	if invalidDirection != 0 || count != revision || last != revision || revision == 0 && first != 0 || revision != 0 && first != 1 {
		return ErrControlState
	}
	return nil
}

func readJournalApplied(ctx context.Context, tx *sql.Tx, state journalState) (journalState, error) {
	if err := checkJournalCounts(ctx, tx, state.Revision); err != nil {
		return journalState{}, err
	}
	rows, err := tx.QueryContext(ctx, journalAppliedQuery)
	if err != nil {
		return journalState{}, databaseError(ctx, err)
	}
	defer func() { _ = rows.Close() }()
	tables := make(map[string]bool)
	var previous Receipt
	for rows.Next() {
		row, err := scanJournalReceipt(rows)
		if err != nil {
			return journalState{}, errors.Join(ErrControlState, ctx.Err())
		}
		if !validJournalReceipt(row) || row.Direction != migrate.Up || row.Revision > state.Revision || row.Revision <= previous.Revision ||
			tables[row.Table] || len(state.Applied) >= nativecatalog.MaxFiles ||
			previous.Version != "" && source.Compare(previous.Version, row.Version) >= 0 {
			return journalState{}, ErrControlState
		}
		state.Applied = append(state.Applied, row)
		tables[row.Table] = true
		previous = row
	}
	return state, closeJournalRows(ctx, rows)
}

type journalScanner interface{ Scan(...any) error }

func scanJournalReceipt(scanner journalScanner) (Receipt, error) {
	var row Receipt
	err := scanner.Scan(&row.Revision, &row.Version, &row.Checksum, &row.Table, &row.Incarnation, &row.Shape, &row.PlanID, &row.Direction)
	return row, err
}

func validJournalReceipt(row Receipt) bool {
	return row.Revision > 0 && len(row.Version) <= 128 && numericVersion.MatchString(row.Version) && source.Canonical(row.Version) == row.Version &&
		(row.Direction == migrate.Up || row.Direction == migrate.Down) && validDigest(row.Checksum) && validDigest(row.PlanID) &&
		validDigest(row.Incarnation) && validDigest(row.Shape) && statementIdentifier(row.Table) && !statementProtected(row.Table)
}

func appendReceipt(ctx context.Context, tx *sql.Tx, state journalState, row Receipt) error {
	if tx == nil {
		return migrate.ErrInvalidArgument
	}
	if !validDigest(state.Instance) || !validDigest(state.Target) || state.Revision < 0 || state.Revision == math.MaxInt64 ||
		row.Revision != state.Revision+1 || !validJournalReceipt(row) {
		return ErrControlState
	}
	if row.Direction == migrate.Up {
		if len(state.Applied) >= nativecatalog.MaxFiles {
			return ErrControlState
		}
		for _, prior := range state.Applied {
			if prior.Table == row.Table || source.Compare(prior.Version, row.Version) >= 0 {
				return ErrControlState
			}
		}
	} else {
		if len(state.Applied) == 0 {
			return ErrControlState
		}
		prior := state.Applied[len(state.Applied)-1]
		if prior.Version != row.Version || prior.Checksum != row.Checksum || prior.Table != row.Table || prior.Incarnation != row.Incarnation || prior.Shape != row.Shape {
			return ErrControlState
		}
	}
	var revision int64
	err := tx.QueryRowContext(ctx, `UPDATE GOMIGRATE_FB_CONTROL SET REVISION = REVISION + 1 WHERE SINGLETON = 1 AND INSTANCE = ? AND TARGET = ? AND REVISION = ? RETURNING REVISION`,
		state.Instance, state.Target, state.Revision).Scan(&revision)
	if errors.Is(err, sql.ErrNoRows) {
		return migrate.ErrPlanChanged
	}
	if err != nil {
		return databaseError(ctx, err)
	}
	if revision != row.Revision {
		return ErrControlState
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO GOMIGRATE_FB_HISTORY (`+`REVISION, VERSION_LABEL, CHECKSUM, TABLE_NAME, INCARNATION, SHAPE, PLAN_ID, DIRECTION`+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		row.Revision, row.Version, row.Checksum, row.Table, row.Incarnation, row.Shape, row.PlanID, int(row.Direction))
	if err != nil {
		return databaseError(ctx, err)
	}
	return nil
}

func queryReceipt(ctx context.Context, tx *sql.Tx, id string) (Receipt, bool, error) {
	if tx == nil || !validDigest(id) {
		return Receipt{}, false, migrate.ErrInvalidArgument
	}
	rows, err := tx.QueryContext(ctx, `SELECT FIRST 2 `+journalReceiptColumns+` FROM GOMIGRATE_FB_HISTORY WHERE PLAN_ID = ?`, id)
	if err != nil {
		return Receipt{}, false, databaseError(ctx, err)
	}
	defer func() { _ = rows.Close() }()
	var row Receipt
	found := rows.Next()
	if found {
		row, err = scanJournalReceipt(rows)
		if err != nil || !validJournalReceipt(row) || row.PlanID != id || rows.Next() {
			return Receipt{}, false, errors.Join(ErrControlState, ctx.Err())
		}
	}
	return row, found, closeJournalRows(ctx, rows)
}

func closeJournalRows(ctx context.Context, rows *sql.Rows) error {
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return databaseError(ctx, err)
	}
	return nil
}
