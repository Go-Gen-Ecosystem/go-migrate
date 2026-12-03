// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cratedb

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"strings"
	"testing"

	migrate "github.com/go-gen-ecosystem/go-migrate"
)

type controlFixture struct {
	*evidenceFixture
	doc      []driver.Value
	writes   int
	writeErr error
	affected int64
}

const controlMarker = "gm_control_0123456789abcdef0123456789abcdef"
const controlRelation = `"App"."gomigrate_control"`

func newControlFixture(t *testing.T) *controlFixture {
	t.Helper()
	f := newEvidenceFixture()
	f.table = controlName
	f.data[evidenceTableSQL][0][1] = controlName
	f.data[evidenceTableSQL][0][6] = "slot"
	f.data[evidenceColumnsSQL] = [][]driver.Value{
		{"slot", "integer", "NO", int64(1), true, true, "NEVER", false, nil},
		{"target", "text", "NO", int64(2), true, true, "NEVER", false, nil},
		{"incarnation", "text", "NO", int64(3), true, true, "NEVER", false, nil},
		{"revision", "bigint", "NO", int64(4), true, true, "NEVER", false, nil},
		{"payload", "text", "NO", int64(5), true, true, "NEVER", false, nil},
	}
	f.data[evidenceConstraintsSQL] = [][]driver.Value{{controlMarker, "PRIMARY KEY"}}
	f.data[evidenceKeysSQL] = [][]driver.Value{{controlMarker, "slot", int64(1)}}
	f.data["SHOW CREATE TABLE "+controlRelation] = [][]driver.Value{{`CREATE TABLE "App"."gomigrate_control" ("slot" INTEGER NOT NULL, "target" TEXT NOT NULL, "incarnation" TEXT NOT NULL, "revision" BIGINT NOT NULL, "payload" TEXT NOT NULL, CONSTRAINT "` + controlMarker + `" PRIMARY KEY ("slot")) CLUSTERED INTO 1 SHARDS`}}
	db := evidencePool(t, f)
	conn, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	e, err := inspectTableSession(t.Context(), conn, f.schema, f.table)
	if closeErr := conn.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	if err != nil {
		t.Fatal(err)
	}
	return &controlFixture{evidenceFixture: f, affected: 1, doc: []driver.Value{
		int64(7), int64(2), int64(0), targetFingerprint(e.ClusterID, e.NodeID, e.Schema), e.Fingerprint, `{"format":1,"applied":[]}`,
	}}
}

type controlConnector struct{ f *controlFixture }

func (c controlConnector) Driver() driver.Driver { return evidenceDriver{c.f.evidenceFixture} }
func (c controlConnector) Connect(context.Context) (driver.Conn, error) {
	return &controlConn{evidenceConn: &evidenceConn{c.f.evidenceFixture}, state: c.f}, nil
}

type controlConn struct {
	*evidenceConn
	state *controlFixture
}

func (c *controlConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	if !strings.HasPrefix(q, "SELECT _seq_no,") {
		return c.evidenceConn.QueryContext(ctx, q, args)
	}
	if !strings.HasSuffix(q, " FROM "+controlRelation+" WHERE slot=1") || !strings.Contains(q, "CASE WHEN octet_length(payload)<=$1 THEN payload END") || len(args) != 1 || args[0].Value != int64(maxJournalBytes) {
		return nil, errors.New("unbounded or non-key journal read")
	}
	var rows [][]driver.Value
	if c.state.doc != nil {
		rows = [][]driver.Value{c.state.doc}
	}
	return &evidenceRows{f: c.f, width: 6, values: rows}, nil
}
func (c *controlConn) ExecContext(_ context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	f := c.state
	f.writes++
	if q != "UPDATE "+controlRelation+" SET revision=$1,payload=$2 WHERE slot=1 AND _seq_no=$3 AND _primary_term=$4" || len(args) != 4 || args[2].Value != f.doc[0] || args[3].Value != f.doc[1] {
		return nil, errors.New("unexpected statement or missing OCC predicate")
	}
	if f.writeErr != nil {
		return nil, f.writeErr
	}
	if f.affected == 1 {
		f.doc[0] = f.doc[0].(int64) + 3
		f.doc[2], f.doc[5] = args[0].Value, args[1].Value
	}
	return driver.RowsAffected(f.affected), nil
}

func controlPool(t *testing.T, f *controlFixture) *sql.DB {
	t.Helper()
	db := sql.OpenDB(controlConnector{f})
	db.SetMaxOpenConns(1)
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	return db
}

func TestRunnerInitializeRefusesUnprovenControlRows(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*controlFixture)
	}{
		{"empty existing table", func(f *controlFixture) { f.doc = nil }},
		{"asynchronous coordinator", func(f *controlFixture) {
			f.data[evidenceTableSQL][0][9] = "ASYNC"
		}},
		{"unknown durability", func(f *controlFixture) { f.data[evidenceTableSQL][0][9] = nil }},
		{"multiple coordinator shards", func(f *controlFixture) { f.data[evidenceTableSQL][0][5] = int64(2) }},
		{"copied row from earlier control incarnation", func(f *controlFixture) { f.doc[4] = strings.Repeat("c", 64) }},
		{"different target", func(f *controlFixture) { f.doc[3] = strings.Repeat("d", 64) }},
		{"unbounded journal", func(f *controlFixture) { f.doc[5] = nil }},
		{"unreadable journal", func(f *controlFixture) { f.doc[5] = `{"format":2,"applied":[]}` }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newControlFixture(t)
			tc.edit(f)
			r, err := NewRunner(controlPool(t, f), "App", nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := r.Initialize(t.Context()); !errors.Is(err, ErrControlState) || f.writes != 0 {
				t.Fatalf("initialize=%v writes=%d", err, f.writes)
			}
		})
	}
}

func TestControlCASRequiresAcknowledgementAndReadsExactRevision(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		affected              int64
		driverErr, errorClass error
	}{
		{"winner", 1, nil, nil},
		{"lost race", 0, nil, migrate.ErrPlanChanged},
		{"invalid affected count", 2, nil, migrate.ErrCommitOutcomeUnknown},
		{"lost acknowledgement", 0, errors.New("password=private-diagnostic"), migrate.ErrCommitOutcomeUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newControlFixture(t)
			f.affected, f.writeErr = tc.affected, tc.driverErr
			db := controlPool(t, f)
			r, err := NewRunner(db, "App", nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := r.Initialize(t.Context()); err != nil {
				t.Fatal(err)
			}
			err = r.backend.withSession(t.Context(), func(s backendSession) error {
				before, err := s.load(t.Context())
				if err != nil {
					return err
				}
				next := before.Payload
				next.LastToken = strings.Repeat("d", 32)
				after, err := s.save(t.Context(), before, next)
				if err == nil && (after.Revision != 1 || after.SeqNo != 10 || after.PrimaryTerm != 2 || after.Payload.LastToken != next.LastToken) {
					t.Fatalf("unexpected acknowledged state %+v", after)
				}
				return err
			})
			if !errors.Is(err, tc.errorClass) || f.writes != 1 || err != nil && strings.Contains(err.Error(), "private-diagnostic") {
				t.Fatalf("err=%v writes=%d", err, f.writes)
			}
		})
	}
}
