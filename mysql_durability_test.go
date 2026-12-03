// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package migrate

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
)

// This default-suite guard exercises the production MySQL composition without
// a DSN. The server fixture separates durable state from session-local changes,
// which are rolled back when the runner discards its pinned connection.
func TestMySQLNoTxHistoryDurability(t *testing.T) {
	for _, tc := range []struct {
		name, script           string
		wantSuccess, wantDirty bool
		wantWrites             int
	}{
		{name: "autocommit", script: "INSERT INTO probe VALUES (1);", wantSuccess: true, wantWrites: 1},
		{name: "completed transaction", script: "START TRANSACTION; INSERT INTO probe VALUES (1); COMMIT;", wantSuccess: true, wantWrites: 1},
		{name: "unfinished transaction", script: "START TRANSACTION; INSERT INTO probe VALUES (1);", wantDirty: true},
		{name: "autocommit disabled", script: "SET autocommit = 0; INSERT INTO probe VALUES (1);", wantDirty: true},
		{name: "SQL failure", script: "INSERT INTO probe VALUES (1); INSERT INTO missing VALUES (1);", wantDirty: true, wantWrites: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &mysqlHistoryFixture{}
			db := sql.OpenDB(f)
			t.Cleanup(func() { _ = db.Close() })
			m, err := New(db, "mysql", WithFS(files("1_probe.sql", "-- +migrate Up notransaction\n"+tc.script)))
			if err != nil {
				t.Fatal(err)
			}
			result, err := m.Up(t.Context())
			if (err == nil) != tc.wantSuccess || (len(result.Applied) == 1) != tc.wantSuccess || errors.Is(err, ErrDirty) != tc.wantDirty {
				t.Errorf("Up = %+v, %v; want success = %t, dirty = %t", result, err, tc.wantSuccess, tc.wantDirty)
			}
			// Read after lock release on a fresh session: an UPDATE sent inside
			// an abandoned transaction must not count as successful history.
			status, statusErr := m.Status(t.Context())
			if statusErr != nil || status.Dirty != tc.wantDirty {
				t.Fatalf("durable Status = %+v, %v; want dirty = %t", status, statusErr, tc.wantDirty)
			}
			if len(f.history) == 0 || f.history[9] != tc.wantSuccess || f.writes != tc.wantWrites {
				t.Errorf("durable history = %v, writes = %d; want success = %t, writes = %d", f.history, f.writes, tc.wantSuccess, tc.wantWrites)
			}
			if tc.wantDirty {
				if retry, err := m.Up(t.Context()); !errors.Is(err, ErrDirty) || len(retry.Applied) != 0 || f.writes != tc.wantWrites {
					t.Errorf("retry = %+v, %v, writes = %d; dirty history must block replay", retry, err, f.writes)
				}
			}
		})
	}
}

func TestMySQLNoTxRejectsUndurableMarker(t *testing.T) {
	for _, explicit := range []bool{false, true} {
		t.Run(fmt.Sprintf("explicit transaction=%t", explicit), func(t *testing.T) {
			f := &mysqlHistoryFixture{}
			db := sql.OpenDB(f)
			t.Cleanup(func() { _ = db.Close() })
			m, err := New(db, "mysql", WithFS(files("1_probe.sql", "-- +migrate Up notransaction\nINSERT INTO probe VALUES (1);")),
				WithHooks(Hooks{Before: func(ctx context.Context, _ Event) error {
					// A Before hook may change the pinned session before the
					// dirty marker. Model that state at the server boundary.
					f.session.inTx, f.session.auto = explicit, explicit
					return nil
				}}))
			if err != nil {
				t.Fatal(err)
			}
			result, err := m.Up(t.Context())
			if err == nil || len(result.Applied) != 0 || f.markerWrites != 0 || f.writes != 0 {
				t.Fatalf("Up = %+v, %v; marker attempts = %d, durable writes = %d; want rejection before marker or migration", result, err, f.markerWrites, f.writes)
			}
		})
	}
}

type mysqlHistoryFixture struct {
	history              []driver.Value
	table                bool
	writes, markerWrites int
	session              *mysqlHistorySession
}

func (f *mysqlHistoryFixture) Connect(context.Context) (driver.Conn, error) {
	f.session = &mysqlHistorySession{fixture: f, auto: true}
	return f.session, nil
}
func (*mysqlHistoryFixture) Driver() driver.Driver { return nil }

type mysqlHistorySession struct {
	driver.Conn    // All migration SQL uses direct execution, not prepared statements.
	fixture        *mysqlHistoryFixture
	auto, inTx     bool
	pendingHistory []driver.Value
	pendingWrites  int
}

// The production session-lock release calls Close via driver.ErrBadConn.
func (s *mysqlHistorySession) Close() error {
	s.pendingHistory, s.pendingWrites, s.inTx = nil, 0, false
	return nil
}

func (s *mysqlHistorySession) QueryContext(_ context.Context, q string, _ []driver.NamedValue) (driver.Rows, error) {
	switch {
	case q == "SELECT DATABASE()":
		return mysqlHistoryValues("fixture"), nil
	case q == "SELECT GET_LOCK(?, 0)":
		return mysqlHistoryValues(int64(1)), nil
	case q == "SELECT @@session.autocommit":
		return mysqlHistoryValues(s.auto), nil
	case strings.HasPrefix(q, "SELECT COUNT(*) FROM information_schema.tables"):
		var exists int64
		if s.fixture.table {
			exists = 1
		}
		return mysqlHistoryValues(exists), nil
	case strings.HasPrefix(q, "SELECT installed_rank, version,"):
		row := s.fixture.history
		if len(row) != 0 {
			return mysqlHistoryValues(append(append([]driver.Value(nil), row...), nil)...), nil
		}
		return &mysqlHistoryRows{columns: make([]string, 11)}, nil
	default:
		return nil, fmt.Errorf("unexpected MySQL fixture query %q", q)
	}
}

func (s *mysqlHistorySession) ExecContext(_ context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	q = strings.TrimSuffix(strings.TrimSpace(q), ";")
	switch {
	case strings.HasPrefix(q, "CREATE TABLE IF NOT EXISTS "):
		s.fixture.table = true
	case q == "SELECT RELEASE_LOCK(?)":
	case strings.HasPrefix(q, "SAVEPOINT "):
	case strings.HasPrefix(q, "RELEASE SAVEPOINT "):
		if !s.inTx {
			return nil, errors.New("Error 1305 (42000): SAVEPOINT does not exist")
		}
	case q == "START TRANSACTION":
		s.inTx = true
	case q == "SET autocommit = 0":
		s.auto = false
	case q == "COMMIT":
		if s.pendingHistory != nil {
			s.fixture.history = s.pendingHistory
		}
		s.fixture.writes += s.pendingWrites
		s.pendingHistory, s.pendingWrites, s.inTx = nil, 0, false
	case q == "INSERT INTO probe VALUES (1)":
		if !s.auto || s.inTx {
			s.inTx = true
			s.pendingWrites++
		} else {
			s.fixture.writes++
		}
	case q == "INSERT INTO missing VALUES (1)":
		return nil, errors.New("Error 1146 (42S02): Table 'missing' doesn't exist")
	case strings.HasPrefix(q, "INSERT INTO "):
		s.fixture.markerWrites++
		row := make([]driver.Value, len(args))
		for i, a := range args {
			row[i] = a.Value
		}
		s.writeHistory(row)
	case strings.HasPrefix(q, "UPDATE ") && strings.Contains(q, " SET success = "):
		row := append([]driver.Value(nil), s.fixture.history...)
		if len(row) == 0 {
			return nil, errors.New("no durable marker before completion")
		}
		row[9], row[8] = args[0].Value, args[1].Value
		s.writeHistory(row)
	default:
		return nil, fmt.Errorf("unexpected MySQL fixture statement %q", q)
	}
	return driver.RowsAffected(1), nil
}

func (s *mysqlHistorySession) writeHistory(row []driver.Value) {
	if !s.auto || s.inTx {
		s.inTx, s.pendingHistory = true, row
	} else {
		s.fixture.history = row
	}
}

type mysqlHistoryRows struct {
	columns []string
	row     []driver.Value
}

func mysqlHistoryValues(values ...driver.Value) *mysqlHistoryRows {
	return &mysqlHistoryRows{columns: make([]string, len(values)), row: values}
}
func (r *mysqlHistoryRows) Columns() []string { return r.columns }
func (*mysqlHistoryRows) Close() error        { return nil }
func (r *mysqlHistoryRows) Next(dest []driver.Value) error {
	if r.row == nil {
		return io.EOF
	}
	copy(dest, r.row)
	r.row = nil
	return nil
}
