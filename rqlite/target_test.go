// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package rqlite_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"testing"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/rqlite"
	_ "modernc.org/sqlite"
)

// targetWire runs the production client's parameterized SQL against SQLite.
// It models the atomic /execute batch contract, including HTTP 200 SQL errors;
// it provides no Raft, installed-runtime or native rqlite durability evidence.
type targetWire struct {
	t             *testing.T
	db            *sql.DB
	writes        int
	loseReply     bool
	bound         map[string]bool
	beforeExecute func()
	afterExecute  func(*sql.Tx) error
	requests      int
}

func newTargetWire(t *testing.T) *targetWire {
	t.Helper()
	t.Logf("project=go-migrate owner=%s run=%s resource=private SQLite :memory: max1 connection; termination=Cleanup closes database; no files, listeners or processes", t.Name(), t.Name())
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() {
		t.Log("closing test-owned in-memory target database")
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	return &targetWire{t: t, db: db, bound: make(map[string]bool)}
}

func (w *targetWire) client(endpoint string) *rqlite.Client {
	w.t.Helper()
	c, err := rqlite.NewClient(endpoint, &http.Client{Transport: w})
	if err != nil {
		w.t.Fatal(err)
	}
	return c
}

func (w *targetWire) RoundTrip(req *http.Request) (*http.Response, error) {
	w.requests++
	if req.Method != http.MethodPost || req.Header.Get("Content-Type") != "application/json" {
		w.t.Errorf("unexpected target request method/content type: %s %s", req.Method, req.Header.Get("Content-Type"))
	}
	write := req.URL.Path == "/db/execute"
	if !write && (req.URL.Path != "/db/query" || req.URL.Query().Get("level") != "strong") {
		return nil, fmt.Errorf("target read must use strong query endpoint")
	}
	if write && !req.URL.Query().Has("transaction") {
		return nil, fmt.Errorf("target mutation omitted transaction")
	}
	var raw []json.RawMessage
	if err := json.NewDecoder(req.Body).Decode(&raw); err != nil {
		return nil, err
	}
	if write && w.beforeExecute != nil {
		hook := w.beforeExecute
		w.beforeExecute = nil
		hook()
	}
	conn, err := w.db.Conn(req.Context())
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close() }()
	var tx *sql.Tx
	if write || req.URL.Query().Has("transaction") {
		tx, err = conn.BeginTx(req.Context(), nil)
		if err != nil {
			return nil, err
		}
		defer func() { _ = tx.Rollback() }()
	}
	var q interface {
		QueryContext(context.Context, string, ...any) (*sql.Rows, error)
		ExecContext(context.Context, string, ...any) (sql.Result, error)
	} = conn
	if tx != nil {
		q = tx
	}
	results := make([]any, 0, len(raw))
	failed := false
	for _, item := range raw {
		var stmt []any
		decoder := json.NewDecoder(strings.NewReader(string(item)))
		decoder.UseNumber()
		if err := decoder.Decode(&stmt); err != nil || len(stmt) == 0 {
			return nil, fmt.Errorf("expected SQL with bound parameters")
		}
		query, ok := stmt[0].(string)
		if !ok {
			return nil, fmt.Errorf("non-string SQL")
		}
		args := stmt[1:]
		for i, v := range args {
			if n, ok := v.(json.Number); ok {
				args[i], err = n.Int64()
				if err != nil {
					return nil, err
				}
			}
			if s, ok := v.(string); ok {
				w.bound[s] = true
			}
		}
		if write {
			var result sql.Result
			result, err = q.ExecContext(req.Context(), query, args...)
			if err == nil {
				rows, _ := result.RowsAffected()
				id, _ := result.LastInsertId()
				results = append(results, map[string]any{"rows_affected": rows, "last_insert_id": id})
			}
		} else {
			var rows *sql.Rows
			rows, err = q.QueryContext(req.Context(), query, args...)
			if err == nil {
				var result map[string]any
				result, err = targetRows(rows)
				if err == nil {
					results = append(results, result)
				}
			}
		}
		if err != nil {
			results = append(results, map[string]any{"error": err.Error()})
			failed = true
			break
		}
	}
	if write && !failed && w.afterExecute != nil {
		hook := w.afterExecute
		w.afterExecute = nil
		if err := hook(tx); err != nil {
			results = append(results, map[string]any{"error": err.Error()})
			failed = true
		}
	}
	if tx != nil {
		if failed {
			err = tx.Rollback()
		} else {
			err = tx.Commit()
		}
		if err != nil {
			return nil, err
		}
	}
	if write {
		w.writes++
		if w.loseReply {
			w.loseReply = false
			return nil, errors.New("test lost reply after batch completion")
		}
	}
	body, err := json.Marshal(map[string]any{"results": results})
	if err != nil {
		return nil, err
	}
	return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(string(body)))}, nil
}

func targetRows(rows *sql.Rows) (map[string]any, error) {
	defer func() { _ = rows.Close() }()
	columns, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	metadata, err := rows.ColumnTypes()
	if err != nil {
		return nil, err
	}
	types := make([]string, len(metadata))
	for i, m := range metadata {
		types[i] = strings.ToLower(m.DatabaseTypeName())
	}
	values := make([][]any, 0)
	for rows.Next() {
		row := make([]any, len(columns))
		ptr := make([]any, len(columns))
		for i := range row {
			ptr[i] = &row[i]
		}
		if err := rows.Scan(ptr...); err != nil {
			return nil, err
		}
		values = append(values, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	result := map[string]any{"columns": columns, "types": types}
	if len(values) > 0 {
		result["values"] = values
	}
	return result, nil
}

func (w *targetWire) snapshot() string {
	w.t.Helper()
	rows, err := w.db.QueryContext(w.t.Context(), `SELECT name,sql FROM main.sqlite_schema WHERE type='table' AND name NOT LIKE 'sqlite_%' ORDER BY name`)
	if err != nil {
		w.t.Fatal(err)
	}
	var tables [][2]string
	for rows.Next() {
		var table [2]string
		if err := rows.Scan(&table[0], &table[1]); err != nil {
			w.t.Fatal(err)
		}
		tables = append(tables, table)
	}
	if err := rows.Err(); err != nil {
		w.t.Fatal(err)
	}
	if err := rows.Close(); err != nil {
		w.t.Fatal(err)
	}
	snapshot := make([]string, 0, 3*len(tables))
	for _, table := range tables {
		rows, err := w.db.QueryContext(w.t.Context(), `SELECT * FROM main."`+strings.ReplaceAll(table[0], `"`, `""`)+`"`)
		if err != nil {
			w.t.Fatal(err)
		}
		result, err := targetRows(rows)
		if err != nil {
			w.t.Fatal(err)
		}
		var records []string
		if values, ok := result["values"].([][]any); ok {
			for _, row := range values {
				b, _ := json.Marshal(row)
				records = append(records, string(b))
			}
		}
		sort.Strings(records)
		snapshot = append(snapshot, table[0], table[1], strings.Join(records, "\n"))
	}
	return strings.Join(snapshot, "\n")
}

func targetForTest() rqlite.Target {
	return rqlite.Target{DeploymentID: "stage-a", RestoreGeneration: strings.Repeat("a", 64)}
}

func TestTargetRequiresIndependentOperatorIdentity(t *testing.T) {
	w := newTargetWire(t)
	c := w.client("https://stage.invalid")
	valid := targetForTest()
	for _, target := range []rqlite.Target{
		{},
		{DeploymentID: "Stage-A", RestoreGeneration: valid.RestoreGeneration},
		{DeploymentID: valid.DeploymentID, RestoreGeneration: "a"},
		{DeploymentID: valid.DeploymentID, RestoreGeneration: strings.Repeat("A", 64)},
	} {
		if _, err := c.Enroll(t.Context(), target); !errors.Is(err, migrate.ErrInvalidArgument) {
			t.Fatalf("invalid enrollment identity accepted: %v", err)
		}
		if _, err := c.InspectBinding(t.Context(), target); !errors.Is(err, migrate.ErrInvalidArgument) {
			t.Fatalf("invalid expected identity accepted: %v", err)
		}
	}
	if w.requests != 0 {
		t.Fatal("invalid target reached HTTP")
	}
	if _, err := c.InspectBinding(t.Context(), valid); err == nil {
		t.Fatal("missing coordinator was silently adopted")
	}
	if w.writes != 0 || w.snapshot() != "" {
		t.Fatal("read-only inspection provisioned target identity")
	}
}

func TestTargetEnrollmentRotationAndStaleBindings(t *testing.T) {
	w := newTargetWire(t)
	c := w.client("https://stage.invalid")
	target := targetForTest()
	b, err := c.Enroll(t.Context(), target)
	if err != nil {
		t.Fatal(err)
	}
	if b.Target != target || b.Revision != 1 || len(b.Instance) != 64 || b.Endpoint != "https://stage.invalid" {
		t.Fatalf("invalid enrollment binding: %+v", b)
	}
	before := w.snapshot()
	if _, err := c.Enroll(t.Context(), target); err == nil || w.snapshot() != before {
		t.Fatalf("existing coordinator was enrolled again: %v", err)
	}
	got, err := c.InspectBinding(t.Context(), target)
	if err != nil || got != b {
		t.Fatalf("inspect enrolled binding: %+v %v", got, err)
	}
	wrong := target
	wrong.RestoreGeneration = strings.Repeat("b", 64)
	if _, err := c.InspectBinding(t.Context(), wrong); !errors.Is(err, migrate.ErrApprovalTarget) {
		t.Fatalf("wrong generation accepted: %v", err)
	}
	if _, err := w.client("https://clone.invalid").Rebind(t.Context(), b, wrong); err == nil {
		t.Fatal("binding crossed configured endpoint")
	}
	if w.snapshot() != before {
		t.Fatal("refused target operation changed coordinator")
	}
	rotated, err := c.Rebind(t.Context(), b, wrong)
	if err != nil || rotated.Target != wrong || rotated.Instance != b.Instance || rotated.Endpoint != b.Endpoint || rotated.Revision != b.Revision+1 {
		t.Fatalf("generation rotation: %+v %v", rotated, err)
	}
	after := w.snapshot()
	if _, err := c.Rebind(t.Context(), rotated, target); err == nil || w.snapshot() != after {
		t.Fatalf("old generation became current again: %v", err)
	}
	competing := target
	competing.RestoreGeneration = strings.Repeat("e", 64)
	if _, err := c.Rebind(t.Context(), b, competing); err == nil || w.snapshot() != after {
		t.Fatalf("stale revision mutated coordinator: %v", err)
	}
	var singletonCount, previousRevision int64
	var previousGeneration string
	if err := w.db.QueryRowContext(t.Context(), `SELECT count(*),previous_generation,previous_revision FROM main.gomigrate_target`).Scan(&singletonCount, &previousGeneration, &previousRevision); err != nil || singletonCount != 1 || previousGeneration != target.RestoreGeneration || previousRevision != b.Revision {
		t.Fatalf("rotation predecessor evidence is not unique/exact: rows=%d generation=%s revision=%d err=%v", singletonCount, previousGeneration, previousRevision, err)
	}
	if _, err := c.Enroll(t.Context(), target); err == nil || w.snapshot() != after {
		t.Fatalf("enrollment silently adopted obsolete generation: %v", err)
	}
	if _, err := c.Rebind(t.Context(), rotated, wrong); err == nil || w.snapshot() != after {
		t.Fatalf("same generation was reused: %v", err)
	}
	if _, err := c.InspectBinding(t.Context(), target); !errors.Is(err, migrate.ErrApprovalTarget) {
		t.Fatalf("obsolete generation remained current: %v", err)
	}
	if got, err := c.InspectBinding(t.Context(), wrong); err != nil || got != rotated {
		t.Fatalf("current fence not observed: %+v %v", got, err)
	}
	if !w.bound[target.DeploymentID] || !w.bound[target.RestoreGeneration] || !w.bound[wrong.RestoreGeneration] {
		t.Fatal("operator target values were not SQL parameters")
	}
	other := newTargetWire(t)
	independent, err := other.client("https://stage.invalid").Enroll(t.Context(), target)
	if err != nil || independent.Instance == b.Instance {
		t.Fatalf("independent coordinator reused identity: %+v %v", independent, err)
	}
}

func TestTargetLostRotationReplyRequiresInspection(t *testing.T) {
	w := newTargetWire(t)
	c := w.client("https://stage.invalid")
	b, err := c.Enroll(t.Context(), targetForTest())
	if err != nil {
		t.Fatal(err)
	}
	next := b.Target
	next.RestoreGeneration = strings.Repeat("c", 64)
	w.loseReply = true
	writes := w.writes
	if _, err := c.Rebind(t.Context(), b, next); !errors.Is(err, migrate.ErrCommitOutcomeUnknown) {
		t.Fatalf("lost committed reply certified outcome: %v", err)
	}
	if w.writes != writes+1 {
		t.Fatal("ambiguous mutation was automatically retried")
	}
	observed, err := c.InspectBinding(t.Context(), next)
	if err != nil || observed.Revision != b.Revision+1 || observed.Instance != b.Instance {
		t.Fatalf("committed rotation missing after lost reply: %+v %v", observed, err)
	}
	before := w.snapshot()
	resolved, err := c.Rebind(t.Context(), b, next)
	if err != nil || resolved != observed || w.writes != writes+1 || w.snapshot() != before {
		t.Fatalf("retry did not resolve the original transition without resubmitting it: %+v %v", resolved, err)
	}
}

func TestTargetMalformedCommitReplyRequiresInspection(t *testing.T) {
	for name, body := range map[string]string{
		"null result":       `{"results":[null,{"rows_affected":1},{}]}`,
		"missing row count": `{"results":[{},{},{}]}`,
		"malformed error":   `{"results":[{"error":null}]}`,
		"extra results":     `{"results":[{},{},{"error":"unexpected"},{}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			w := newTargetWire(t)
			const endpoint = "https://stage.invalid"
			reader := w.client(endpoint)
			b, err := reader.Enroll(t.Context(), targetForTest())
			if err != nil {
				t.Fatal(err)
			}
			// Commit on the underlying wire, then corrupt only the acknowledgement.
			client, err := rqlite.NewClient(endpoint, &http.Client{Transport: readTransport(func(r *http.Request) (*http.Response, error) {
				res, err := w.RoundTrip(r)
				if err != nil || r.URL.Path != "/db/execute" {
					return res, err
				}
				_ = res.Body.Close()
				return reply(http.StatusOK, body), nil
			})})
			if err != nil {
				t.Fatal(err)
			}
			next := b.Target
			next.RestoreGeneration = strings.Repeat("b", 64)
			if _, err := client.Rebind(t.Context(), b, next); !errors.Is(err, migrate.ErrCommitOutcomeUnknown) {
				t.Fatalf("malformed reply certified outcome: %v", err)
			}
			if got, err := reader.InspectBinding(t.Context(), next); err != nil || got.Revision != b.Revision+1 {
				t.Fatalf("independent read missed committed rotation: %+v, %v", got, err)
			}
		})
	}
}

func TestTargetRejectsCoordinatorTriggerAndShapeDrift(t *testing.T) {
	for _, hazard := range []string{"trigger", "column"} {
		t.Run(hazard, func(t *testing.T) {
			w := newTargetWire(t)
			c := w.client("https://stage.invalid")
			b, err := c.Enroll(t.Context(), targetForTest())
			if err != nil {
				t.Fatal(err)
			}
			query := `CREATE TRIGGER target_attack AFTER UPDATE ON main.gomigrate_target BEGIN UPDATE gomigrate_target SET revision=revision+50; END`
			if hazard == "column" {
				query = `ALTER TABLE main.gomigrate_target ADD COLUMN unreviewed TEXT`
			}
			if _, err := w.db.ExecContext(t.Context(), query); err != nil {
				t.Fatal(err)
			}
			before := w.snapshot()
			writes := w.writes
			if _, err := c.InspectBinding(t.Context(), b.Target); err == nil {
				t.Fatal("malformed coordinator certified")
			}
			next := b.Target
			next.RestoreGeneration = strings.Repeat("d", 64)
			if _, err := c.Rebind(t.Context(), b, next); err == nil {
				t.Fatal("malformed coordinator authorized rotation")
			}
			if w.snapshot() != before {
				t.Fatal("untrusted coordinator was changed")
			}
			if w.writes != writes {
				t.Fatal("known coordinator drift reached mutation endpoint")
			}
		})
	}
}

func TestTargetFencesRaceInsideMutationTransaction(t *testing.T) {
	for _, race := range []string{"competing generation", "trigger after inspection"} {
		t.Run(race, func(t *testing.T) {
			w := newTargetWire(t)
			c := w.client("https://stage.invalid")
			b, err := c.Enroll(t.Context(), targetForTest())
			if err != nil {
				t.Fatal(err)
			}
			next := b.Target
			next.RestoreGeneration = strings.Repeat("f", 64)
			var winner rqlite.Binding
			w.beforeExecute = func() {
				if race == "competing generation" {
					competing := b.Target
					competing.RestoreGeneration = strings.Repeat("e", 64)
					winner, err = c.Rebind(t.Context(), b, competing)
					if err != nil {
						t.Fatalf("competing real rebind failed: %v", err)
					}
				} else if _, err := w.db.ExecContext(t.Context(), `CREATE TRIGGER target_late_attack AFTER UPDATE ON main.gomigrate_target BEGIN UPDATE gomigrate_target SET revision=revision+50; END`); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := c.Rebind(t.Context(), b, next); err == nil {
				t.Fatal("preflight-only guard accepted changed live coordinator")
			}
			if race == "trigger after inspection" {
				if _, err := w.db.ExecContext(t.Context(), `DROP TRIGGER target_late_attack`); err != nil {
					t.Fatal(err)
				}
				winner = b
			}
			observed, err := c.InspectBinding(t.Context(), winner.Target)
			if err != nil || observed != winner {
				t.Fatalf("rejected request changed winner or partially committed: %+v %v; want %+v", observed, err, winner)
			}
		})
	}
}
