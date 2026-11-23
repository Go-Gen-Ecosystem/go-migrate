// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package firebird

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	migrate "github.com/go-gen-ecosystem/go-migrate"
)

type evidenceStep struct {
	query string
	width int
	rows  [][]driver.Value
	err   error
}

type evidenceFixture struct {
	t       *testing.T
	steps   []evidenceStep
	active  bool
	closed  int
	queries int
}

func (f *evidenceFixture) Connect(context.Context) (driver.Conn, error) { return f, nil }
func (f *evidenceFixture) Driver() driver.Driver                        { return f }
func (f *evidenceFixture) Open(string) (driver.Conn, error)             { return f, nil }
func (f *evidenceFixture) Close() error                                 { return nil }
func (f *evidenceFixture) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("unexpected prepare")
}
func (f *evidenceFixture) Begin() (driver.Tx, error) { f.active = true; return f, nil }
func (f *evidenceFixture) Commit() error             { f.active = false; return nil }
func (f *evidenceFixture) Rollback() error           { f.active = false; return nil }
func (f *evidenceFixture) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !f.active || f.queries >= len(f.steps) {
		f.t.Fatal("metadata query escaped explicit transaction or exceeded its bound")
	}
	s := f.steps[f.queries]
	f.queries++
	if query != s.query {
		f.t.Fatal("unexpected evidence query")
	}
	if query != targetQuery && (len(args) != 1 || args[0].Value != "EVENTS") {
		f.t.Fatal("object name was not bound as data")
	}
	if s.err != nil {
		return nil, s.err
	}
	return &evidenceResult{fixture: f, step: s}, nil
}

type evidenceResult struct {
	fixture *evidenceFixture
	step    evidenceStep
	pos     int
}

func (r *evidenceResult) Columns() []string { return make([]string, r.step.width) }
func (r *evidenceResult) Close() error      { r.fixture.closed++; return nil }
func (r *evidenceResult) Next(dest []driver.Value) error {
	if r.pos == len(r.step.rows) {
		return io.EOF
	}
	copy(dest, r.step.rows[r.pos])
	r.pos++
	return nil
}

func evidenceTx(t *testing.T, steps []evidenceStep) (*sql.Tx, *evidenceFixture) {
	t.Helper()
	f := &evidenceFixture{t: t, steps: steps}
	db := sql.OpenDB(f)
	t.Cleanup(func() { _ = db.Close() })
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback() })
	return tx, f
}

func targetValues() []driver.Value {
	return []driver.Value{"{D864B91D-F167-4D4E-83F0-DC2096361D1F}", "30080000000000007306080000000000", "/private/fixture.fdb", "5.0.4", int64(3), "UTF8"}
}

func TestReadTargetPhysicalProofAndRefusal(t *testing.T) {
	read := func(values []driver.Value) (targetState, error) {
		tx, _ := evidenceTx(t, []evidenceStep{{query: targetQuery, width: 6, rows: [][]driver.Value{values}}})
		return readTarget(t.Context(), tx)
	}
	first, err := read(targetValues())
	if err != nil || len(first.Identity) != 64 {
		t.Fatalf("target proof: %#v %v", first, err)
	}
	for _, column := range []int{0, 1, 2, 5} {
		values := targetValues()
		if column == 5 {
			values[column] = "NONE"
			if _, err := read(values); !errors.Is(err, migrate.ErrApprovalTarget) {
				t.Fatal("unproven charset accepted")
			}
			continue
		}
		values[column] = strings.Replace(values[column].(string), "0", "1", 1)
		if column == 2 {
			values[column] = "/other/fixture.fdb"
		}
		changed, err := read(values)
		if err != nil || changed.Identity == first.Identity {
			t.Fatalf("physical component %d missing from target: %v", column, err)
		}
	}
	for _, change := range []struct {
		col   int
		value driver.Value
	}{
		{0, nil}, {0, "00000000-0000-0000-0000-000000000000"}, {0, "a-000000-0000-0000-0000-00000000000-"},
		{1, strings.Repeat("0", 32)}, {2, ""}, {3, "4.0.7"}, {3, "5."}, {4, int64(1)},
	} {
		values := targetValues()
		values[change.col] = change.value
		if _, err := read(values); !errors.Is(err, migrate.ErrApprovalTarget) {
			t.Fatalf("missing target proof accepted: %d %v", change.col, err)
		}
	}
}

func objectSteps() []evidenceStep {
	header := []driver.Value{[]byte{6, 0, 0, 0, 195, 3, 0, 0}, int64(594), int64(0), int64(0), int64(0), nil, "SYSDBA", false}
	column := make([]driver.Value, 26)
	copy(column, []driver.Value{"ID", int64(0), int64(8), int64(0), int64(0), int64(4), int64(1), "RDB$483", int64(0), int64(1), nil, nil, int64(0), int64(0), nil, nil, int64(0), int64(0)})
	steps := make([]evidenceStep, 1, 1+len(objectQueries))
	steps[0] = evidenceStep{query: objectQuery, width: 8, rows: [][]driver.Value{header}}
	for _, q := range objectQueries {
		steps = append(steps, evidenceStep{query: q.sql, width: q.width})
	}
	steps[1].rows = [][]driver.Value{column}
	steps[2].rows = [][]driver.Value{
		{"PRIMARY KEY", "INTEG_1", "RDB$PRIMARY1", "NO", "NO", "ID", int64(0), nil},
		{"NOT NULL", "INTEG_2", nil, "NO", "NO", nil, nil, "ID"},
	}
	steps[3].rows = [][]driver.Value{{"RDB$PRIMARY1", int64(1), int64(0), int64(0), nil, int64(1), int64(0), nil, nil, nil, nil}}
	return steps
}

func TestReadObjectPhysicalIncarnationAndExactCreate(t *testing.T) {
	read := func(steps []evidenceStep) objectState {
		tx, fixture := evidenceTx(t, steps)
		o, err := readObject(t.Context(), tx, "EVENTS")
		if err != nil {
			t.Fatal(err)
		}
		if fixture.queries != 7 || fixture.closed != 7 {
			t.Fatalf("queries/closed=%d/%d", fixture.queries, fixture.closed)
		}
		return o
	}
	st, err := compileStatement("CREATE TABLE events(id INTEGER PRIMARY KEY)")
	if err != nil {
		t.Fatal(err)
	}
	before, after := read(objectSteps()), read(objectSteps())
	if !before.matchesCreate(st) || before.Incarnation != after.Incarnation || before.Shape != after.Shape {
		t.Fatal("ordinary pre/postcommit evidence changed or exact CREATE did not match")
	}
	replaced := objectSteps()
	replaced[0].rows[0][1] = int64(596)
	if fresh := read(replaced); fresh.Incarnation == before.Incarnation || fresh.Shape != before.Shape {
		t.Fatal("same-shape replacement did not change physical incarnation")
	}
	for _, mutate := range []func([]evidenceStep){
		func(s []evidenceStep) { s[1].rows[0][2] = int64(16); s[1].rows[0][5] = int64(8) },
		func(s []evidenceStep) { s[1].rows[0][18] = []byte("new default") },
		func(s []evidenceStep) { s[1].rows[0][7] = "USER_DOMAIN" },
		func(s []evidenceStep) { s[1].rows[0][8] = int64(1) },
		func(s []evidenceStep) { s[2].rows[0][5] = "OTHER" },
		func(s []evidenceStep) { s[3].rows[0][2] = int64(1) },
		func(s []evidenceStep) {
			s[4].rows = [][]driver.Value{{"new trigger", int64(1), int64(0), int64(0), int64(0), int64(1), nil, nil, nil, nil, false}}
		},
	} {
		steps := objectSteps()
		mutate(steps)
		changed := read(steps)
		if changed.Shape == before.Shape || changed.matchesCreate(st) {
			t.Fatal("schema drift was accepted")
		}
	}
}

func TestReadObjectAbsenceFailuresAndBounds(t *testing.T) {
	tx, f := evidenceTx(t, []evidenceStep{{query: objectQuery, width: 8}})
	if obj, err := readObject(t.Context(), tx, "EVENTS"); err != nil || obj.Exists || obj.Shape != "" || f.closed != 1 {
		t.Fatalf("clean absence: %#v %v", obj, err)
	}
	for _, mutate := range []func([]evidenceStep){
		func(s []evidenceStep) { s[0].rows = append(s[0].rows, s[0].rows[0]) },
		func(s []evidenceStep) { s[0].rows[0][0] = []byte{1} },
		func(s []evidenceStep) { s[0].rows[0][3] = int64(1) },
		func(s []evidenceStep) { s[0].rows[0][4] = int64(1) },
		func(s []evidenceStep) { s[1].rows = nil },
		func(s []evidenceStep) { s[1].width = 25 },
		func(s []evidenceStep) {
			for i := 0; i < 257; i++ {
				s[1].rows = append(s[1].rows, s[1].rows[0])
			}
		},
	} {
		steps := objectSteps()
		mutate(steps)
		tx, _ := evidenceTx(t, steps)
		if _, err := readObject(t.Context(), tx, "EVENTS"); !errors.Is(err, ErrEvidence) {
			t.Fatalf("unproven metadata accepted: %v", err)
		}
	}
	secret := errors.New("private connection and schema detail")
	tx, _ = evidenceTx(t, []evidenceStep{{query: objectQuery, width: 8, err: secret}})
	if _, err := readObject(t.Context(), tx, "EVENTS"); !errors.Is(err, ErrDatabase) || strings.Contains(fmt.Sprint(err), secret.Error()) {
		t.Fatalf("database failure was not sanitized: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	tx, f = evidenceTx(t, nil)
	if _, err := readObject(ctx, tx, "EVENTS"); !errors.Is(err, context.Canceled) || f.queries != 0 {
		t.Fatalf("cancellation lost: %v", err)
	}
}
