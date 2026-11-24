// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package yugabytedb

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"testing/fstest"

	migrate "github.com/go-gen-ecosystem/go-migrate"
)

func nativeYSQLRunner(t *testing.T, f *ysqlNativeFixture) *Runner {
	t.Helper()
	r, err := NewRunner(f.DB, f.Schema, f.Catalog)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Initialize(t.Context()); err != nil {
		t.Fatal(err)
	}
	return r
}

func nativeYSQLTable(f *ysqlNativeFixture) string { return `"` + f.Schema + `"."events"` }

func nativeYSQLOID(t *testing.T, f *ysqlNativeFixture) uint32 {
	t.Helper()
	var oid uint32
	if err := f.DB.QueryRowContext(t.Context(), "SELECT COALESCE(pg_catalog.to_regclass($1)::oid,0)", nativeYSQLTable(f)).Scan(&oid); err != nil {
		t.Fatal("independent physical table identity lookup")
	}
	return oid
}

func nativeYSQLHistory(t *testing.T, f *ysqlNativeFixture, revision int64, applied int) []byte {
	t.Helper()
	var actual int64
	var payload []byte
	var epoch, target string
	var controlOID, actualOID uint32
	if err := f.DB.QueryRowContext(t.Context(), `SELECT revision,payload,epoch,target,control_oid FROM "`+f.Schema+`"."gomigrate_control" WHERE slot=true`).Scan(&actual, &payload, &epoch, &target, &controlOID); err != nil {
		t.Fatal("independent durable journal read")
	}
	var decoded struct {
		Applied []json.RawMessage `json:"applied"`
		Pending json.RawMessage   `json:"pending"`
	}
	if err := f.DB.QueryRowContext(t.Context(), "SELECT pg_catalog.to_regclass($1)::oid", `"`+f.Schema+`"."gomigrate_control"`).Scan(&actualOID); err != nil || controlOID == 0 || controlOID != actualOID || actual != revision || len(epoch) != 32 || len(target) != 64 || json.Unmarshal(payload, &decoded) != nil || len(decoded.Applied) != applied || len(decoded.Pending) != 0 {
		t.Fatal("durable history disagrees with independently observed control identity or expected clean revision")
	}
	return payload
}

func TestYSQLNativeRunnerLifecycleAndTargetApproval(t *testing.T) {
	a, b := newYSQLNativeFixture(t), newYSQLNativeFixture(t)
	r, other := nativeYSQLRunner(t, a), nativeYSQLRunner(t, b)
	ctx := t.Context()
	before := string(nativeYSQLHistory(t, a, 0, 0))
	up, err := r.Plan(ctx, migrate.Up)
	if err != nil || up.Version != "1" || !ownershipPattern.MatchString(up.Marker) || !strings.Contains(up.SQL, `CONSTRAINT "`+up.Marker+`" PRIMARY KEY`) || !strings.Contains(up.SQL, `pg_catalog."int4"`) {
		t.Fatalf("reviewed visible ownership SQL missing: %+v %v", up, err)
	}
	again, err := r.Plan(ctx, migrate.Up)
	if err != nil || up != again || string(nativeYSQLHistory(t, a, 0, 0)) != before || nativeYSQLOID(t, a) != 0 {
		t.Fatal("preview changed durable or physical state")
	}
	if _, err := r.Execute(ctx, migrate.Up, ""); !errors.Is(err, migrate.ErrPlanChanged) {
		t.Fatal("unapproved native execution was accepted")
	}
	if _, err := other.Execute(ctx, migrate.Up, up.ID); !errors.Is(err, migrate.ErrPlanChanged) || nativeYSQLOID(t, b) != 0 {
		t.Fatal("approval crossed physical schema targets")
	}
	changed, err := ParseCatalog(fstest.MapFS{
		"1_events.up.sql":   {Data: []byte("CREATE TABLE events (id INTEGER PRIMARY KEY, title BYTEA)")},
		"1_events.down.sql": {Data: []byte("DROP TABLE events")},
	})
	if err != nil {
		t.Fatal(err)
	}
	changedRunner, err := NewRunner(a.DB, a.Schema, changed)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := changedRunner.Execute(ctx, migrate.Up, up.ID); !errors.Is(err, migrate.ErrPlanChanged) || nativeYSQLOID(t, a) != 0 {
		t.Fatal("approval survived changed physical source")
	}
	if got, err := r.Execute(ctx, migrate.Up, up.ID); err != nil || got != up {
		t.Fatalf("approved native Up: %v", err)
	}
	physical := nativeYSQLOID(t, a)
	if physical == 0 {
		t.Fatal("approved native Up did not create physical table")
	}
	if _, err := a.DB.ExecContext(ctx, "INSERT INTO "+nativeYSQLTable(a)+" (id,title) VALUES (1,'native durable data')"); err != nil {
		t.Fatal("insert independent real data")
	}
	var value, constraint string
	if err := a.DB.QueryRowContext(ctx, "SELECT title FROM "+nativeYSQLTable(a)+" WHERE id=1").Scan(&value); err != nil || value != "native durable data" {
		t.Fatal("native table data did not round trip")
	}
	if err := a.DB.QueryRowContext(ctx, "SELECT conname FROM pg_catalog.pg_constraint WHERE conrelid=$1 AND contype='p'", physical).Scan(&constraint); err != nil || constraint != up.Marker {
		t.Fatal("actual native primary key omitted reviewed marker")
	}
	nativeYSQLHistory(t, a, 2, 1)
	if status, err := r.Status(ctx); err != nil || status.Dirty || status.Current != "1" {
		t.Fatalf("native status: %+v %v", status, err)
	}
	if err := r.Validate(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Execute(ctx, migrate.Up, up.ID); !errors.Is(err, migrate.ErrPlanChanged) {
		t.Fatal("stale native approval was reused")
	}
	noop, err := r.Plan(ctx, migrate.Up)
	if err != nil || noop.Version != "" || noop.ID == up.ID {
		t.Fatal("bound no-op native plan was not produced")
	}
	if _, err := r.Execute(ctx, migrate.Up, noop.ID); err != nil {
		t.Fatal("approved no-op changed history or failed")
	}
	nativeYSQLHistory(t, a, 2, 1)
	down, err := r.Plan(ctx, migrate.Down)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Execute(ctx, migrate.Down, down.ID); err != nil || nativeYSQLOID(t, a) != 0 {
		t.Fatalf("approved exact native Down: %v", err)
	}
	nativeYSQLHistory(t, a, 4, 0)
	if err := r.Validate(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestYSQLNativeRunnerRefusesChangedOwnershipOrShape(t *testing.T) {
	for _, name := range []string{"marker_rename", "marker_removed", "replacement", "copied_wrong_clause", "extra_check", "extra_index", "default", "type", "nullability", "missing"} {
		t.Run(name, func(t *testing.T) {
			f := newYSQLNativeFixture(t)
			r := nativeYSQLRunner(t, f)
			ctx := t.Context()
			up, err := r.Plan(ctx, migrate.Up)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = r.Execute(ctx, migrate.Up, up.ID); err != nil {
				t.Fatal(err)
			}
			original := nativeYSQLOID(t, f)
			down, err := r.Plan(ctx, migrate.Down)
			if err != nil {
				t.Fatal(err)
			}
			qualified := nativeYSQLTable(f)
			var statements []string
			switch name {
			case "marker_rename":
				statements = []string{`ALTER TABLE ` + qualified + ` RENAME CONSTRAINT "` + up.Marker + `" TO changed_primary`}
			case "marker_removed":
				statements = []string{`ALTER TABLE ` + qualified + ` DROP CONSTRAINT "` + up.Marker + `"`}
			case "replacement":
				statements = []string{"DROP TABLE " + qualified, up.SQL}
			case "copied_wrong_clause":
				statements = []string{"DROP TABLE " + qualified, `CREATE TABLE ` + qualified + ` (id INTEGER PRIMARY KEY,title TEXT,CONSTRAINT "` + up.Marker + `" CHECK(id>0))`}
			case "extra_check":
				statements = []string{"ALTER TABLE " + qualified + " ADD CONSTRAINT extra_check CHECK(id>0)"}
			case "extra_index":
				statements = []string{"CREATE INDEX events_extra_idx ON " + qualified + " (title)"}
			case "default":
				statements = []string{"ALTER TABLE " + qualified + " ALTER COLUMN title SET DEFAULT 'native default'"}
			case "type":
				statements = []string{"ALTER TABLE " + qualified + " ALTER COLUMN title TYPE VARCHAR(20)"}
			case "nullability":
				statements = []string{"ALTER TABLE " + qualified + " ALTER COLUMN title SET NOT NULL"}
			case "missing":
				statements = []string{"DROP TABLE " + qualified}
			}
			for _, statement := range statements {
				if _, err := f.DB.ExecContext(ctx, statement); err != nil {
					t.Fatalf("independent deliberate drift %s: %v", name, err)
				}
			}
			observed := nativeYSQLOID(t, f)
			if name == "replacement" && (observed == 0 || observed == original) {
				t.Fatal("replacement did not change physical identity")
			}
			before := string(nativeYSQLHistory(t, f, 2, 1))
			if _, err := r.Plan(ctx, migrate.Down); !errors.Is(err, ErrEvidence) {
				t.Fatal("native drift or changed ownership allowed Down planning")
			}
			if _, err := r.Execute(ctx, migrate.Down, down.ID); err == nil {
				t.Fatal("stale approved Down ignored native drift")
			}
			if nativeYSQLOID(t, f) != observed || string(nativeYSQLHistory(t, f, 2, 1)) != before {
				t.Fatal("refused Down mutated table or clean history")
			}
		})
	}
}

func TestYSQLNativeRunnerConcurrentOperators(t *testing.T) {
	f := newYSQLNativeFixture(t)
	r := nativeYSQLRunner(t, f)
	other, err := NewRunner(f.DB, f.Schema, f.Catalog)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := r.Plan(t.Context(), migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	start, result := make(chan struct{}), make(chan error, 2)
	for _, operator := range []*Runner{r, other} {
		go func() {
			<-start
			_, err := operator.Execute(t.Context(), migrate.Up, plan.ID)
			result <- err
		}()
	}
	close(start)
	winners := 0
	for range 2 {
		err := <-result
		if err == nil {
			winners++
		} else if !errors.Is(err, migrate.ErrPlanChanged) {
			t.Fatalf("concurrent native operator: %v", err)
		}
	}
	if winners != 1 || nativeYSQLOID(t, f) == 0 {
		t.Fatal("concurrent approval did not select exactly one successful native operator")
	}
	nativeYSQLHistory(t, f, 2, 1)
	if err := r.Validate(context.WithoutCancel(t.Context())); err != nil {
		t.Fatal(err)
	}
}
