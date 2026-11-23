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
	"testing/fstest"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/nakagami/firebirdsql"
)

type replyLost struct {
	begins, commits, rollbacks, closes int
}

func (c *replyLost) Connect(context.Context) (driver.Conn, error) { return c, nil }
func (c *replyLost) Driver() driver.Driver                        { return c }
func (c *replyLost) Open(string) (driver.Conn, error)             { return c, nil }
func (c *replyLost) Close() error                                 { c.closes++; return nil }
func (*replyLost) Prepare(string) (driver.Stmt, error)            { return nil, errors.ErrUnsupported }
func (c *replyLost) Begin() (driver.Tx, error)                    { c.begins++; return c, nil }
func (c *replyLost) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return c.Begin()
}
func (c *replyLost) Commit() error   { c.commits++; return io.EOF }
func (c *replyLost) Rollback() error { c.rollbacks++; return nil }

func TestRunnerRejectsInvalidApprovalBeforeConnecting(t *testing.T) {
	fault := &replyLost{}
	db := sql.OpenDB(fault)
	t.Cleanup(func() { _ = db.Close() })
	runner, err := NewRunner(db, &Catalog{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runner.Execute(t.Context(), migrate.Up, ""); !errors.Is(err, migrate.ErrPlanChanged) {
		t.Fatalf("empty approval: %v", err)
	}
	if _, err := runner.Execute(t.Context(), migrate.Direction(7), strings.Repeat("a", 64)); !errors.Is(err, migrate.ErrInvalidArgument) {
		t.Fatalf("invalid direction: %v", err)
	}
	if _, _, err := runner.Receipt(t.Context(), "invalid"); !errors.Is(err, migrate.ErrInvalidArgument) || fault.begins != 0 {
		t.Fatalf("invalid receipt: err=%v begins=%d", err, fault.begins)
	}
}

func TestRunnerRefusesUnverifiedDatabaseBeforeDDL(t *testing.T) {
	f := &journalFixture{query: func(query string, _ []driver.NamedValue) ([][]driver.Value, error) {
		if query != targetQuery {
			t.Fatalf("queried the journal before identifying the database: %s", query)
		}
		return [][]driver.Value{{"{13456789-1234-4234-8234-123456789abc}", strings.Repeat("a", 32),
			"fixture", "5.0.4", int64(1), "UTF8"}}, nil
	}}
	r, err := NewRunner(journalTestDB(t, f), &Catalog{})
	if err != nil {
		t.Fatal(err)
	}
	id := strings.Repeat("a", 64)
	if err := r.Initialize(t.Context()); !errors.Is(err, migrate.ErrApprovalTarget) {
		t.Fatalf("initialized a Dialect 1 database: %v", err)
	}
	if _, err := r.Plan(t.Context(), migrate.Up); !errors.Is(err, migrate.ErrApprovalTarget) {
		t.Fatalf("planned for an unverified target: %v", err)
	}
	if _, err := r.Execute(t.Context(), migrate.Up, id); !errors.Is(err, migrate.ErrApprovalTarget) {
		t.Fatalf("executed on an unverified target: %v", err)
	}
	if f.commits != 0 || f.inserts != 0 || f.rollbacks != 3 {
		t.Fatalf("target refusal changed state: %+v", f)
	}
}

func TestTransactionNeverResendsAfterCommitOrOperationFailure(t *testing.T) {
	fault := &replyLost{}
	db := sql.OpenDB(fault)
	t.Cleanup(func() { _ = db.Close() })
	calls := 0
	err := withTransaction(t.Context(), db, sql.LevelReadCommitted, true, func(*sql.Tx) error {
		calls++
		return nil
	})
	if !errors.Is(err, migrate.ErrCommitOutcomeUnknown) || calls != 1 || fault.begins != 1 || fault.commits != 1 || fault.closes != 1 {
		t.Fatalf("lost reply: err=%v calls=%d state=%+v", err, calls, fault)
	}
	err = withTransaction(t.Context(), db, sql.LevelReadCommitted, true, func(*sql.Tx) error {
		return migrate.ErrPlanChanged
	})
	if !errors.Is(err, migrate.ErrPlanChanged) || errors.Is(err, migrate.ErrCommitOutcomeUnknown) ||
		fault.commits != 1 || fault.rollbacks != 1 {
		t.Fatalf("stale approval: err=%v state=%+v", err, fault)
	}
}

func TestRunnerDiscardsAttachmentAfterMetadataQueryFails(t *testing.T) {
	f := &journalFixture{query: func(string, []driver.NamedValue) ([][]driver.Value, error) {
		return nil, io.EOF
	}}
	r, err := NewRunner(journalTestDB(t, f), &Catalog{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = r.Plan(t.Context(), migrate.Up); !errors.Is(err, ErrDatabase) || f.rollbacks != 1 || f.closes != 1 {
		t.Fatalf("failed metadata query: %v, rollbacks=%d, discarded=%d", err, f.rollbacks, f.closes)
	}
}

func TestExecuteClassifiesContentionOnlyAtTheCoordinator(t *testing.T) {
	conflict := &firebirdsql.FbError{SQLCode: -913, GDSCodes: []int{firebirdsql.ISCDeadlock, firebirdsql.ISCRandom}}
	for _, failedQuery := range []string{targetQuery, journalLockQuery} {
		f := &journalFixture{query: func(query string, args []driver.NamedValue) ([][]driver.Value, error) {
			if query == failedQuery {
				return nil, conflict
			}
			if query == targetQuery {
				return [][]driver.Value{targetValues()}, nil
			}
			return journalTestMetadata(t, query, args), nil
		}}
		r, err := NewRunner(journalTestDB(t, f), &Catalog{})
		if err != nil {
			t.Fatal(err)
		}
		_, err = r.Execute(t.Context(), migrate.Down, strings.Repeat("a", 64))
		if !errors.Is(err, ErrDatabase) || errors.Is(err, ErrCoordinatorBusy) != (failedQuery == journalLockQuery) ||
			errors.Is(err, migrate.ErrPlanChanged) || f.rollbacks != 1 || f.closes != 1 || f.inserts != 0 {
			t.Fatalf("incorrect conflict classification: %v, rollbacks=%d closes=%d inserts=%d", err, f.rollbacks, f.closes, f.inserts)
		}
	}
}

func TestDatabaseErrorExposesNumericDiagnosticsOnly(t *testing.T) {
	raw := &firebirdsql.FbError{SQLCode: -607, GDSCodes: []int{335544351}, Message: "private-connection-value"}
	err := databaseError(t.Context(), raw)
	if !errors.Is(err, ErrDatabase) || errors.Is(err, raw) || strings.Contains(err.Error(), raw.Message) ||
		!strings.Contains(err.Error(), "335544351") {
		t.Fatalf("unexpected sanitized diagnostic: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := databaseError(ctx, raw); !errors.Is(err, context.Canceled) || !errors.Is(err, ErrDatabase) {
		t.Fatalf("cancellation lost: %v", err)
	}
}

func TestExecuteDownPinsTheNamedRelationBeforeCheckingItsIdentity(t *testing.T) {
	cat, err := ParseCatalog(fstest.MapFS{
		"0_events.up.sql":   {Data: []byte("CREATE TABLE events(id INTEGER PRIMARY KEY)")},
		"0_events.down.sql": {Data: []byte("DROP TABLE events")},
	})
	if err != nil {
		t.Fatal(err)
	}
	targetTx, _ := evidenceTx(t, []evidenceStep{{query: targetQuery, width: 6, rows: [][]driver.Value{targetValues()}}})
	target, err := readTarget(t.Context(), targetTx)
	if err != nil {
		t.Fatal(err)
	}
	row := journalTestRecord(1, migrate.Up)
	row.Checksum = cat.Migrations()[0].Checksum
	pinned := false
	f := &journalFixture{query: func(query string, args []driver.NamedValue) ([][]driver.Value, error) {
		switch query {
		case targetQuery:
			return [][]driver.Value{targetValues()}, nil
		case journalLockQuery:
			return [][]driver.Value{{int64(1)}}, nil
		case journalControlQuery:
			return [][]driver.Value{{int64(1), journalTestState().Instance, target.Identity, int64(10), int64(11), int64(1)}}, nil
		case journalCountsQuery:
			return [][]driver.Value{{int64(1), int64(1), int64(1), int64(0)}}, nil
		case journalAppliedQuery:
			return [][]driver.Value{journalTestValues(row)}, nil
		case `SELECT FIRST 0 1 FROM "EVENTS"`:
			pinned = true
			return nil, nil // An empty relation still participates in the transaction.
		case objectQuery:
			if !pinned {
				t.Error("physical identity checked without holding the application relation")
			}
			// An administrator replaced the approved table with a view before it was pinned.
			return [][]driver.Value{{[]byte{1, 0, 0, 0, 0, 0, 0, 0}, int64(17), int64(0), int64(1), int64(1), nil, "SYSDBA", false}}, nil
		default:
			return journalTestMetadata(t, query, args), nil
		}
	}}
	r, err := NewRunner(journalTestDB(t, f), cat)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Execute(t.Context(), migrate.Down, strings.Repeat("a", 64)); !errors.Is(err, ErrEvidence) ||
		!pinned || f.rollbacks != 1 || f.commits != 0 {
		t.Fatalf("replacement reached execution: %v, pinned=%v rollbacks=%d commits=%d", err, pinned, f.rollbacks, f.commits)
	}
	if len(f.begins) != 1 || f.begins[0].Isolation != driver.IsolationLevel(sql.LevelSerializable) || f.begins[0].ReadOnly {
		t.Fatalf("Down verified metadata without Firebird table stability: %+v", f.begins)
	}
}

func TestPinDropRelationDistinguishesMissingTableFromReadFailure(t *testing.T) {
	for _, tc := range []struct {
		name              string
		driverError, want error
	}{
		{"missing relation", &firebirdsql.FbError{GDSCodes: []int{firebirdsql.ISCDsqlRelationErr}}, migrate.ErrPlanChanged},
		{"broken connection", io.EOF, ErrDatabase},
		{"canceled", context.Canceled, context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &journalFixture{query: func(string, []driver.NamedValue) ([][]driver.Value, error) {
				return nil, tc.driverError
			}}
			err := withTransaction(t.Context(), journalTestDB(t, f), sql.LevelReadCommitted, true, func(tx *sql.Tx) error {
				return pinDropRelation(t.Context(), tx, "EVENTS")
			})
			if !errors.Is(err, tc.want) || f.commits != 0 || f.rollbacks != 1 {
				t.Fatalf("pin returned %v, commits=%d rollbacks=%d", err, f.commits, f.rollbacks)
			}
		})
	}
}
