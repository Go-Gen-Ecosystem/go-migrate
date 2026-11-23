// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package firebird

import (
	"database/sql"
	"database/sql/driver"
	"errors"
	"strings"
	"testing"
	"testing/fstest"

	migrate "github.com/go-gen-ecosystem/go-migrate"
)

func TestStatusAndValidateReadOneCommittedSnapshot(t *testing.T) {
	catalog, err := ParseCatalog(fstest.MapFS{
		"0_events.up.sql":   {Data: []byte("CREATE TABLE events(id INTEGER PRIMARY KEY)")},
		"0_events.down.sql": {Data: []byte("DROP TABLE events")},
		"1_future.up.sql":   {Data: []byte("CREATE TABLE future(id INTEGER PRIMARY KEY)")},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	targetTx, _ := evidenceTx(t, []evidenceStep{{query: targetQuery, width: 6, rows: [][]driver.Value{targetValues()}}})
	target, err := readTarget(ctx, targetTx)
	if err != nil {
		t.Fatal(err)
	}
	objectTx, _ := evidenceTx(t, objectSteps())
	actual, err := readObject(ctx, objectTx, "EVENTS")
	if err != nil {
		t.Fatal(err)
	}
	event := journalTestRecord(1, migrate.Up)
	event.Checksum = catalog.entries[0].metadata.Checksum
	event.Incarnation, event.Shape = actual.Incarnation, actual.Shape
	steps := make(map[string]evidenceStep)
	f := &journalFixture{widths: map[string]int{}}
	for _, s := range objectSteps() {
		steps[s.query] = s
		f.widths[s.query] = s.width
	}
	eventsPresent, futurePresent := true, false
	var checked []string
	f.query = func(q string, args []driver.NamedValue) ([][]driver.Value, error) {
		switch q {
		case targetQuery:
			return [][]driver.Value{targetValues()}, nil
		case journalControlQuery:
			return [][]driver.Value{{int64(1), journalTestState().Instance, target.Identity, int64(10), int64(11), int64(1)}}, nil
		case journalCountsQuery:
			return [][]driver.Value{{int64(1), int64(1), int64(1), int64(0)}}, nil
		case journalAppliedQuery:
			return [][]driver.Value{journalTestValues(event)}, nil
		}
		if step, ok := steps[q]; ok {
			if q == objectQuery {
				if len(args) != 1 {
					return nil, errors.New("expected one table argument")
				}
				name, ok := args[0].Value.(string)
				if !ok {
					return nil, errors.New("expected a table name")
				}
				checked = append(checked, name)
				if name == "EVENTS" && !eventsPresent || name == "FUTURE" && !futurePresent {
					return nil, nil
				}
			}
			return step.rows, nil
		}
		return journalTestMetadata(t, q, args), nil
	}
	r, err := NewRunner(journalTestDB(t, f), catalog)
	if err != nil {
		t.Fatal(err)
	}
	status, err := r.Status(ctx)
	if err != nil || status.Dirty || status.Current != "0" || status.Pending != 1 || len(status.Migrations) != 2 ||
		status.Migrations[0].State != migrate.StateApplied || status.Migrations[1].State != migrate.StatePending || len(checked) != 0 {
		t.Fatalf("committed status: %+v, err=%v, tables checked=%v", status, err, checked)
	}
	if err := r.Validate(ctx); err != nil || strings.Join(checked, ",") != "EVENTS,FUTURE" {
		t.Fatalf("physical validation checked %v: %v", checked, err)
	}
	futurePresent = true
	if err := r.Validate(ctx); !errors.Is(err, migrate.ErrPlanChanged) {
		t.Fatalf("accepted an untracked pending table: %v", err)
	}
	eventsPresent, futurePresent = false, false
	if err := r.Validate(ctx); !errors.Is(err, migrate.ErrPlanChanged) {
		t.Fatalf("accepted a missing previously applied table: %v", err)
	}
	event.Checksum = strings.Repeat("1", 64)
	if _, err := r.Status(ctx); !errors.Is(err, migrate.ErrChecksumMismatch) {
		t.Fatalf("ignored a modified applied migration: %v", err)
	}
	if len(f.begins) != 5 || f.commits != 2 || f.inserts != 0 {
		t.Fatalf("unexpected transactions: %+v", f)
	}
	for _, opts := range f.begins {
		if opts.Isolation != driver.IsolationLevel(sql.LevelRepeatableRead) || opts.ReadOnly {
			t.Fatalf("status or validation lost its consistent Firebird snapshot: %+v", opts)
		}
	}
}
