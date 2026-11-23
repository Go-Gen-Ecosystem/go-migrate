// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package firebird

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"strings"
	"testing"

	migrate "github.com/go-gen-ecosystem/go-migrate"
)

// The fixture uses database/sql's actual transaction path, with no database
// sockets or alternate journal implementation.
type journalFixture struct {
	widths                     map[string]int
	query                      func(string, []driver.NamedValue) ([][]driver.Value, error)
	exec                       func(string, []driver.NamedValue) error
	execErr                    error
	begins                     []driver.TxOptions
	queries, inserts           int
	commits, rollbacks, closes int
}

func (f *journalFixture) Connect(context.Context) (driver.Conn, error) { return f, nil }
func (f *journalFixture) Driver() driver.Driver                        { return f }
func (f *journalFixture) Open(string) (driver.Conn, error)             { return f, nil }
func (f *journalFixture) Close() error                                 { f.closes++; return nil }
func (*journalFixture) Prepare(string) (driver.Stmt, error)            { return nil, errors.ErrUnsupported }
func (f *journalFixture) Begin() (driver.Tx, error)                    { return f, nil }
func (f *journalFixture) BeginTx(_ context.Context, options driver.TxOptions) (driver.Tx, error) {
	f.begins = append(f.begins, options)
	return f, nil
}
func (f *journalFixture) Commit() error   { f.commits++; return nil }
func (f *journalFixture) Rollback() error { f.rollbacks++; return nil }
func (f *journalFixture) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	f.queries++
	data, err := f.query(query, args)
	if err != nil {
		return nil, err
	}
	columns := 1
	if width := f.widths[query]; width > 0 {
		columns = width
	} else if len(data) != 0 {
		columns = len(data[0])
	}
	return &journalFixtureRows{data: data, columns: make([]string, columns)}, nil
}
func (f *journalFixture) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if f.exec != nil {
		return driver.RowsAffected(1), f.exec(query, args)
	}
	if !strings.HasPrefix(query, "INSERT INTO GOMIGRATE_FB_HISTORY (") || len(args) != 8 {
		return nil, errors.New("unexpected journal statement")
	}
	f.inserts++
	return driver.RowsAffected(1), f.execErr
}

type journalFixtureRows struct {
	data    [][]driver.Value
	columns []string
	index   int
}

func (r *journalFixtureRows) Columns() []string { return r.columns }
func (*journalFixtureRows) Close() error        { return nil }
func (r *journalFixtureRows) Next(dest []driver.Value) error {
	if r.index == len(r.data) {
		return io.EOF
	}
	copy(dest, r.data[r.index])
	r.index++
	return nil
}

func journalTestDB(t *testing.T, f *journalFixture) *sql.DB {
	t.Helper()
	db := sql.OpenDB(f)
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func journalTestRecord(revision int64, dir migrate.Direction) Receipt {
	return Receipt{Revision: revision, Version: "0", Checksum: strings.Repeat("a", 64), Table: "EVENTS", Incarnation: strings.Repeat("b", 64),
		Shape: strings.Repeat("c", 64), PlanID: strings.Repeat("d", 64), Direction: dir}
}

func journalTestState() journalState {
	return journalState{Instance: strings.Repeat("e", 64), Target: strings.Repeat("f", 64)}
}

func journalTestValues(row Receipt) []driver.Value {
	return []driver.Value{row.Revision, row.Version, row.Checksum, row.Table, row.Incarnation, row.Shape, row.PlanID, int64(row.Direction)}
}

func TestInitializeJournalUsesConsistentSnapshotsWithoutReadOnly(t *testing.T) {
	var seed []driver.NamedValue
	f := &journalFixture{query: func(query string, args []driver.NamedValue) ([][]driver.Value, error) {
		switch query {
		case targetQuery:
			return [][]driver.Value{{"{13456789-1234-4234-8234-123456789abc}", strings.Repeat("a", 32), "fixture", "5.0.4", int64(3), "UTF8"}}, nil
		case journalControlQuery:
			if seed == nil {
				return nil, nil // Metadata committed, but the seed was interrupted.
			}
			return [][]driver.Value{{int64(1), seed[0].Value, seed[1].Value, int64(10), int64(11), int64(0)}}, nil
		case journalCountsQuery:
			return [][]driver.Value{{int64(0), int64(0), int64(0), int64(0)}}, nil
		case journalAppliedQuery:
			return nil, nil
		default:
			return journalTestMetadata(t, query, args), nil
		}
	}, exec: func(query string, args []driver.NamedValue) error {
		if !strings.HasPrefix(query, "INSERT INTO GOMIGRATE_FB_CONTROL ") || len(args) != 4 || seed != nil {
			t.Fatal("bootstrap did not preserve its existing seed")
		}
		seed = append([]driver.NamedValue(nil), args...)
		return nil
	}}
	db := journalTestDB(t, f)
	// First recover an interrupted seed, then check the already initialized
	// journal. Both paths need stable metadata/control/history snapshots.
	for range 2 {
		if err := initializeJournal(t.Context(), db); err != nil {
			t.Fatal(err)
		}
	}
	if len(f.begins) != 4 || f.commits != 4 || seed == nil {
		t.Fatalf("bootstrap phases did not complete: begins=%d commits=%d", len(f.begins), f.commits)
	}
	for i, options := range f.begins {
		if options.Isolation != driver.IsolationLevel(sql.LevelRepeatableRead) || options.ReadOnly {
			t.Fatalf("bootstrap phase %d lacks a consistent snapshot: isolation=%d readOnly=%v", i+1, options.Isolation, options.ReadOnly)
		}
	}
}

func journalTestMetadata(t *testing.T, query string, args []driver.NamedValue) [][]driver.Value {
	t.Helper()
	if len(args) != 1 {
		t.Errorf("unexpected metadata arguments for %s", query)
		return nil
	}
	for i, table := range journalTables {
		if args[0].Value != table.name {
			continue
		}
		var rows [][]driver.Value
		switch query {
		case journalRelationQuery:
			return [][]driver.Value{{int64(10 + i), int64(0), int64(0), int64(0)}}
		case journalColumnsQuery:
			for position, column := range table.columns {
				rows = append(rows, []driver.Value{column.name, int64(position), int64(column.fieldType), int64(column.size), int64(0), int64(0), int64(column.chars), int64(0), int64(1), int64(1), int64(0)})
			}
			return rows
		case journalConstraintsQuery:
			for _, index := range table.indexes {
				if index.constraint != "" {
					rows = append(rows, []driver.Value{index.name, index.constraint, index.name, "NO", "NO"})
				}
			}
			return rows
		case journalIndexesQuery:
			for _, index := range table.indexes {
				for position, column := range index.columns {
					rows = append(rows, []driver.Value{index.name, int64(index.unique), int64(0), int64(0), int64(len(index.columns)), int64(0), column, int64(position)})
				}
			}
			return rows
		case `SELECT COUNT(*) FROM RDB$TRIGGERS WHERE RDB$RELATION_NAME = ?`:
			return [][]driver.Value{{int64(0)}}
		}
	}
	t.Errorf("unexpected journal metadata query: %s", query)
	return nil
}

func TestAppendReceiptFencesBeforeInsertionAndRollsBackFailures(t *testing.T) {
	for _, tc := range []struct {
		name         string
		stale, fault bool
	}{
		{"success", false, false}, {"stale", true, false}, {"insert failure", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state, row := journalTestState(), journalTestRecord(1, migrate.Up)
			f := &journalFixture{}
			f.query = func(query string, args []driver.NamedValue) ([][]driver.Value, error) {
				if !strings.HasPrefix(query, "UPDATE GOMIGRATE_FB_CONTROL SET REVISION = REVISION + 1 ") || len(args) != 3 ||
					args[0].Value != state.Instance || args[1].Value != state.Target || args[2].Value != state.Revision || f.inserts != 0 {
					t.Fatal("receipt was not preceded by its identity/revision CAS")
				}
				if tc.stale {
					return nil, nil
				}
				return [][]driver.Value{{int64(1)}}, nil
			}
			if tc.fault {
				f.execErr = errors.New("private-driver-payload")
			}
			err := withTransaction(t.Context(), journalTestDB(t, f), sql.LevelReadCommitted, true, func(tx *sql.Tx) error {
				return appendReceipt(t.Context(), tx, state, row)
			})
			switch {
			case tc.stale:
				if !errors.Is(err, migrate.ErrPlanChanged) || f.inserts != 0 || f.commits != 0 || f.rollbacks != 1 {
					t.Fatalf("stale CAS: error=%v state=%+v", err, f)
				}
			case tc.fault:
				if !errors.Is(err, ErrDatabase) || strings.Contains(err.Error(), "private-") || f.inserts != 1 || f.commits != 0 || f.rollbacks != 1 {
					t.Fatalf("failed receipt: error=%v state=%+v", err, f)
				}
			default:
				if err != nil || f.inserts != 1 || f.commits != 1 || f.rollbacks != 0 {
					t.Fatalf("successful receipt: error=%v state=%+v", err, f)
				}
			}
		})
	}
}

func TestAppendReceiptRejectsInvalidTransitionsBeforeWriting(t *testing.T) {
	for _, change := range []func(*journalState, *Receipt){
		func(_ *journalState, r *Receipt) { r.Revision = 2 },
		func(_ *journalState, r *Receipt) { r.PlanID = "invalid" },
		func(_ *journalState, r *Receipt) { r.Version = "00" },
		func(_ *journalState, r *Receipt) { r.Direction = migrate.Down },
		func(s *journalState, r *Receipt) {
			s.Revision = 1
			s.Applied = []Receipt{journalTestRecord(1, migrate.Up)}
			r.Revision = 2
		},
		func(s *journalState, r *Receipt) {
			s.Revision = 1
			s.Applied = []Receipt{journalTestRecord(1, migrate.Up)}
			r.Revision, r.Direction, r.Shape = 2, migrate.Down, strings.Repeat("0", 64)
		},
	} {
		state, row := journalTestState(), journalTestRecord(1, migrate.Up)
		change(&state, &row)
		f := &journalFixture{query: func(string, []driver.NamedValue) ([][]driver.Value, error) {
			t.Fatal("invalid receipt reached the database")
			return nil, nil
		}}
		err := withTransaction(t.Context(), journalTestDB(t, f), sql.LevelReadCommitted, true, func(tx *sql.Tx) error {
			return appendReceipt(t.Context(), tx, state, row)
		})
		if !errors.Is(err, ErrControlState) || f.queries != 0 || f.inserts != 0 || f.commits != 0 {
			t.Fatalf("invalid transition accepted: %v", err)
		}
	}
}

func TestReadJournalAppliedSupportsLifetimeCyclesAndRejectsGaps(t *testing.T) {
	for _, gap := range []bool{false, true} {
		state := journalTestState()
		state.Revision = 20002 // More receipts than the maximum active catalog.
		f := &journalFixture{query: func(query string, _ []driver.NamedValue) ([][]driver.Value, error) {
			switch query {
			case journalCountsQuery:
				count := state.Revision
				if gap {
					count--
				}
				return [][]driver.Value{{count, int64(1), state.Revision, int64(0)}}, nil
			case journalAppliedQuery:
				return nil, nil // Last Down removed the final applied version.
			default:
				t.Fatal("unexpected applied journal query")
				return nil, nil
			}
		}}
		var got journalState
		err := withTransaction(t.Context(), journalTestDB(t, f), sql.LevelRepeatableRead, false, func(tx *sql.Tx) error {
			var err error
			got, err = readJournalApplied(t.Context(), tx, state)
			return err
		})
		if gap {
			if !errors.Is(err, ErrControlState) {
				t.Fatalf("missing lifetime receipt accepted: %v", err)
			}
		} else if err != nil || got.Revision != state.Revision || len(got.Applied) != 0 {
			t.Fatalf("clean final rollback was stranded by lifetime limit: %v", err)
		}
	}
}

func TestReadJournalAppliedRejectsCorruptActiveState(t *testing.T) {
	for _, defect := range []string{"", "duplicate table", "version order", "invalid digest"} {
		state := journalTestState()
		state.Revision = 2
		first, second := journalTestRecord(1, migrate.Up), journalTestRecord(2, migrate.Up)
		second.Version, second.Table, second.PlanID = "1", "OTHER_EVENTS", strings.Repeat("1", 64)
		switch defect {
		case "duplicate table":
			second.Table = first.Table
		case "version order":
			second.Version = first.Version
		case "invalid digest":
			second.Shape = "invalid"
		}
		f := &journalFixture{query: func(query string, _ []driver.NamedValue) ([][]driver.Value, error) {
			if query == journalCountsQuery {
				return [][]driver.Value{{int64(2), int64(1), int64(2), int64(0)}}, nil
			}
			if query != journalAppliedQuery {
				t.Fatal("unexpected current state query")
			}
			return [][]driver.Value{journalTestValues(first), journalTestValues(second)}, nil
		}}
		var got journalState
		err := withTransaction(t.Context(), journalTestDB(t, f), sql.LevelRepeatableRead, false, func(tx *sql.Tx) error {
			var err error
			got, err = readJournalApplied(t.Context(), tx, state)
			return err
		})
		if defect == "" {
			if err != nil || len(got.Applied) != 2 || got.Applied[0] != first || got.Applied[1] != second {
				t.Fatalf("current ordered receipts lost: %v", err)
			}
		} else if !errors.Is(err, ErrControlState) {
			t.Fatalf("corrupt %s accepted: %v", defect, err)
		}
	}
}

func TestJournalControlRejectsReplacementAndTargetDrift(t *testing.T) {
	for _, defect := range []string{"", "target", "history replacement", "extra row"} {
		state := journalTestState()
		values := []driver.Value{int64(1), state.Instance, state.Target, int64(10), int64(11), int64(0)}
		switch defect {
		case "target":
			values[2] = strings.Repeat("0", 64)
		case "history replacement":
			values[4] = int64(12)
		}
		f := &journalFixture{query: func(query string, _ []driver.NamedValue) ([][]driver.Value, error) {
			if query != journalControlQuery {
				t.Fatal("unexpected control query")
			}
			data := [][]driver.Value{values}
			if defect == "extra row" {
				data = append(data, values)
			}
			return data, nil
		}}
		err := withTransaction(t.Context(), journalTestDB(t, f), sql.LevelRepeatableRead, false, func(tx *sql.Tx) error {
			got, found, err := readJournalControl(t.Context(), tx, state.Target, [2]int64{10, 11})
			if err == nil && (!found || got.Instance != state.Instance) {
				t.Fatal("valid control identity was lost")
			}
			return err
		})
		if defect == "" {
			if err != nil {
				t.Fatal(err)
			}
		} else if !errors.Is(err, ErrControlState) {
			t.Fatalf("control %s accepted: %v", defect, err)
		}
	}
}

func TestQueryReceiptUsesBoundedPlanIDLookup(t *testing.T) {
	row := journalTestRecord(101, migrate.Down)
	for _, duplicate := range []bool{false, true} {
		f := &journalFixture{query: func(query string, args []driver.NamedValue) ([][]driver.Value, error) {
			if !strings.HasPrefix(query, "SELECT FIRST 2 ") || !strings.HasSuffix(query, "WHERE PLAN_ID = ?") || len(args) != 1 || args[0].Value != row.PlanID {
				t.Fatal("receipt lookup did not use its bounded indexed plan ID")
			}
			data := [][]driver.Value{journalTestValues(row)}
			if duplicate {
				data = append(data, journalTestValues(row))
			}
			return data, nil
		}}
		var got Receipt
		var found bool
		err := withTransaction(t.Context(), journalTestDB(t, f), sql.LevelRepeatableRead, false, func(tx *sql.Tx) error {
			var err error
			got, found, err = queryReceipt(t.Context(), tx, row.PlanID)
			return err
		})
		if duplicate {
			if !errors.Is(err, ErrControlState) {
				t.Fatalf("ambiguous receipt accepted: %v", err)
			}
		} else if err != nil || !found || got != row {
			t.Fatalf("committed receipt lost: found=%v got=%+v error=%v", found, got, err)
		}
	}
}
