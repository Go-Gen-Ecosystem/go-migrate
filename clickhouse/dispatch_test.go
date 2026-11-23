// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package clickhouse

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	goch "github.com/ClickHouse/clickhouse-go/v2"
)

const dispatchToken = "0123456789abcdef0123456789abcdef"
const dispatchHash = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
const dispatchStatement = "CREATE TABLE app.items ON CLUSTER app_cluster (id UInt64) ENGINE = MergeTree ORDER BY id"

type dispatchRead struct {
	query   string
	args    []driver.NamedValue
	columns []string
	values  [][]driver.Value
	tail    error
}

func dispatchTopology(rows [][]driver.Value) dispatchRead {
	return dispatchRead{query: topologyQuery, args: []driver.NamedValue{{Ordinal: 1, Value: "app_cluster"}}, columns: []string{"server", "host_name", "port", "shard_num", "replica_num"}, values: rows}
}
func dispatchAssociation(rows ...[]driver.Value) dispatchRead {
	values := make([][]driver.Value, len(rows))
	for i, row := range rows {
		values[i] = append([]driver.Value(nil), row...)
		if len(values[i]) == 3 {
			values[i] = append(values[i], dispatchHash)
		}
	}
	return dispatchRead{query: submissionQuery, args: []driver.NamedValue{{Ordinal: 1, Value: "app_cluster"}, {Ordinal: 2, Value: "go-migrate:" + dispatchToken}}, columns: []string{"entry", "cluster", "marker", "sql_hash"}, values: values}
}
func dispatchHashRead(digest driver.Value) dispatchRead {
	return dispatchRead{query: canonicalHashQuery, args: []driver.NamedValue{{Ordinal: 1, Value: dispatchStatement}}, columns: []string{"sql_hash"}, values: [][]driver.Value{{digest}}}
}
func dispatchQueue(rows [][]driver.Value) dispatchRead {
	return dispatchRead{query: ddlQuery, args: []driver.NamedValue{{Ordinal: 1, Value: testEntry}, {Ordinal: 2, Value: "app_cluster"}}, columns: []string{"entry", "cluster", "host", "port", "status", "exception_code"}, values: rows}
}
func associationRow() []driver.Value {
	return []driver.Value{testEntry, "app_cluster", "go-migrate:" + dispatchToken}
}

type dispatchConnector struct {
	t                                                       *testing.T
	reads                                                   []dispatchRead
	connects, execs, lastTopologyConnection, execConnection int
	execErr                                                 error
	checkContext                                            func(context.Context)
}

type dispatchConnection struct {
	owner *dispatchConnector
	id    int
}

func (c *dispatchConnector) Connect(context.Context) (driver.Conn, error) {
	c.connects++
	return &dispatchConnection{owner: c, id: c.connects}, nil
}
func (c *dispatchConnector) Driver() driver.Driver { return evidenceDriver{} }
func (c *dispatchConnection) Close() error         { return nil }
func (c *dispatchConnection) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("unexpected prepared path")
}
func (c *dispatchConnection) Begin() (driver.Tx, error) {
	return nil, errors.New("unexpected transaction")
}
func (c *dispatchConnection) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(c.owner.reads) == 0 {
		c.owner.t.Error("unexpected dispatch metadata query")
		return nil, errors.New("unexpected query")
	}
	read := c.owner.reads[0]
	c.owner.reads = c.owner.reads[1:]
	if query != read.query || !reflect.DeepEqual(args, read.args) {
		c.owner.t.Errorf("unexpected dispatch metadata selectors: query=%s args=%v", query, args)
	}
	if query == topologyQuery {
		c.owner.lastTopologyConnection = c.id
	}
	for _, required := range []string{"use_query_cache = 0", "result_overflow_mode = 'throw'", "read_overflow_mode = 'throw'", "timeout_overflow_mode = 'throw'"} {
		if !strings.Contains(query, required) {
			c.owner.t.Errorf("dispatch metadata inherits unsafe setting: missing %s", required)
		}
	}
	if strings.Contains(query, "exception_text") || strings.Contains(query, "SELECT *") {
		c.owner.t.Error("dispatch selected sensitive/unbounded metadata")
	}
	if query == submissionQuery && (strings.Contains(query, "DISTINCT") || !strings.Contains(query, "LIMIT 4097") || !strings.Contains(query, "SHA256(formatQuerySingleLine(query))")) {
		c.owner.t.Error("association must inspect bounded per-host SQL hashes without DISTINCT overflow")
	}
	return &evidenceRows{columns: read.columns, values: read.values, tailError: read.tail}, nil
}
func (c *dispatchConnection) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	c.owner.execs++
	c.owner.execConnection = c.id
	if query != dispatchStatement || len(args) != 0 {
		c.owner.t.Error("dispatch rewrote the restricted statement")
	}
	if c.owner.checkContext != nil {
		c.owner.checkContext(ctx)
	}
	if c.owner.execErr != nil {
		return nil, c.owner.execErr
	}
	return driver.RowsAffected(0), nil
}

func dispatchFixture(t *testing.T, reads ...dispatchRead) (*sql.DB, *dispatchConnector, Topology) {
	t.Helper()
	owner := &dispatchConnector{t: t, reads: append([]dispatchRead{dispatchTopology(clusterRows())}, reads...)}
	db := sql.OpenDB(owner)
	db.SetMaxOpenConns(1)
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
		if len(owner.reads) != 0 {
			t.Errorf("dispatch omitted %d expected metadata reads", len(owner.reads))
		}
	})
	topology, err := SnapshotCluster(t.Context(), db, "app_cluster")
	if err != nil {
		t.Fatal(err)
	}
	return db, owner, topology
}

func TestSubmitDDLPinsOneAttemptAndBoundsContext(t *testing.T) {
	for _, cause := range []error{nil, driver.ErrBadConn, errors.New("fixture-private-statement password=fixture-secret"), context.Canceled, context.DeadlineExceeded} {
		t.Run(func() string {
			if cause == nil {
				return "acknowledged"
			}
			if cause == driver.ErrBadConn {
				return "bad connection"
			}
			if cause == context.Canceled {
				return "canceled"
			}
			if cause == context.DeadlineExceeded {
				return "deadline"
			}
			return "redacted"
		}(), func(t *testing.T) {
			db, owner, topology := dispatchFixture(t, dispatchTopology(clusterRows()))
			// A DB.ExecContext regression has capacity to retry on fresh
			// connections; the production Conn.ExecContext must attempt once.
			db.SetMaxOpenConns(4)
			owner.execErr = cause
			type callerKey struct{}
			sdkKey := &goch.QueryOptions{}
			ctx := context.WithValue(context.WithValue(t.Context(), callerKey{}, "kept"), sdkKey, "must not propagate")
			ctx = goch.Context(ctx, goch.WithAsync(true), goch.WithSettings(goch.Settings{"log_comment": "wrong-token", "insert_deduplicate": 1}))
			owner.checkContext = func(ctx context.Context) {
				deadline, bounded := ctx.Deadline()
				if !bounded || time.Until(deadline) > dispatchTimeout || ctx.Value(callerKey{}) != "kept" || ctx.Value(sdkKey) != nil {
					t.Error("dispatch lost cancellation/deadline/value boundary")
				}
				assertSDKSubmissionOptions(t, ctx)
			}
			err := submitDDL(ctx, db, topology, dispatchToken, dispatchStatement)
			if owner.execs != 1 || owner.connects != 1 || owner.execConnection != owner.lastTopologyConnection {
				t.Fatalf("write replay or unpinned admission: execs=%d connections=%d", owner.execs, owner.connects)
			}
			if cause == nil {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if !errors.Is(err, ErrSubmit) || errors.Is(err, driver.ErrBadConn) || strings.Contains(err.Error(), "fixture-") {
				t.Fatalf("unsafe submission diagnostic: %v", err)
			}
			if errors.Is(cause, context.Canceled) && !errors.Is(err, context.Canceled) || errors.Is(cause, context.DeadlineExceeded) && !errors.Is(err, context.DeadlineExceeded) {
				t.Fatal("submission lost context error identity")
			}
		})
	}
}

// Observe the actual options consumed by the pinned official SDK through its
// public Context callback. Test-only reflection reads its private option fields;
// this deliberately fails if an SDK upgrade changes that context contract.
func assertSDKSubmissionOptions(t *testing.T, ctx context.Context) {
	t.Helper()
	_ = goch.Context(ctx, func(options *goch.QueryOptions) error {
		value := reflect.ValueOf(options).Elem()
		id := value.FieldByName("queryID")
		async := value.FieldByName("async")
		settings := value.FieldByName("settings")
		if !id.IsValid() || !async.IsValid() || !settings.IsValid() {
			t.Error("official SDK option layout changed")
			return nil
		}
		if id.String() != dispatchToken || async.FieldByName("ok").Bool() {
			t.Error("submission lost token or inherited async INSERT")
		}
		for key, want := range map[string]string{"log_comment": "go-migrate:" + dispatchToken, "distributed_ddl_output_mode": "none"} {
			got := settings.MapIndex(reflect.ValueOf(key))
			if !got.IsValid() || got.Elem().Kind() != reflect.String || got.Elem().String() != want {
				t.Errorf("official SDK lost bound setting %s", key)
			}
		}
		timeout := settings.MapIndex(reflect.ValueOf("distributed_ddl_task_timeout"))
		if !timeout.IsValid() || timeout.Elem().Kind() != reflect.Int || timeout.Elem().Int() != 0 || settings.MapIndex(reflect.ValueOf("insert_deduplicate")).IsValid() {
			t.Error("submission inherited caller settings or lost asynchronous DDL mode")
		}
		return nil
	})
}

func TestSubmitDDLRejectsChangedTopologyBeforeWrite(t *testing.T) {
	changed := clusterRows()[:1]
	db, owner, topology := dispatchFixture(t, dispatchTopology(changed))
	if err := submitDDL(t.Context(), db, topology, dispatchToken, dispatchStatement); !errors.Is(err, ErrTopology) || owner.execs != 0 {
		t.Fatalf("changed admission wrote: error=%v execs=%d", err, owner.execs)
	}
}

func TestSubmissionRejectsInvalidInputsWithoutIO(t *testing.T) {
	for _, token := range []string{"", strings.Repeat("A", 32), strings.Repeat("a", 31), "private-token-secret"} {
		db, owner, topology := dispatchFixture(t)
		if err := submitDDL(t.Context(), db, topology, token, dispatchStatement); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("invalid token error=%v", err)
		}
		if report, err := inspectSubmission(t.Context(), db, topology, token, dispatchHash); !errors.Is(err, ErrInvalidInput) || report.State != Unknown {
			t.Fatalf("invalid correlation result=%+v error=%v", report, err)
		}
		if owner.execs != 0 {
			t.Fatal("invalid token wrote SQL")
		}
	}
	db, owner, topology := dispatchFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := submitDDL(ctx, db, topology, dispatchToken, dispatchStatement); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled submission=%v", err)
	}
	if _, err := inspectSubmission(ctx, db, topology, dispatchToken, dispatchHash); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled reconciliation=%v", err)
	}
	if _, err := canonicalSQLHash(ctx, db, topology, dispatchStatement); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled SQL hash=%v", err)
	}
	if report, err := inspectSubmission(t.Context(), db, topology, dispatchToken, "private-invalid-hash"); !errors.Is(err, ErrInvalidInput) || report.State != Unknown || strings.Contains(err.Error(), "private-") {
		t.Fatal("invalid SQL digest reached reconciliation or escaped diagnostics")
	}
	if err := submitDDL(t.Context(), db, topology, dispatchToken, " "); !errors.Is(err, ErrInvalidInput) || owner.execs != 0 {
		t.Fatal("empty SQL reached dispatch")
	}
	other, _, _ := dispatchFixture(t)
	if _, err := inspectSubmission(t.Context(), other, topology, dispatchToken, dispatchHash); !errors.Is(err, ErrInvalidInput) {
		t.Fatal("correlation accepted another DB's topology")
	}
}

func TestInspectSubmissionCertifiesOnlyStableUniqueAssociation(t *testing.T) {
	for _, failed := range []bool{false, true} {
		rows := finishedRows()
		want := Complete
		if failed {
			rows[0][5] = int64(57)
			want = Failed
		}
		db, owner, topology := dispatchFixture(t,
			dispatchTopology(clusterRows()), dispatchAssociation(associationRow()),
			dispatchTopology(clusterRows()), dispatchQueue(rows), dispatchTopology(clusterRows()),
			dispatchAssociation(associationRow()), dispatchTopology(clusterRows()))
		report, err := inspectSubmission(t.Context(), db, topology, dispatchToken, dispatchHash)
		if err != nil || report.State != want || report.Entry != testEntry || owner.execs != 0 {
			t.Fatalf("stable token reconciliation=%+v error=%v", report, err)
		}
	}
}

func TestInspectSubmissionNeverGuessesMissingAmbiguousOrWrongToken(t *testing.T) {
	for _, tc := range []struct {
		name   string
		rows   [][]driver.Value
		reason string
	}{
		{name: "not observed", reason: "submission_not_observed"},
		{name: "two entries", rows: [][]driver.Value{associationRow(), {"query-0000000124", "app_cluster", "go-migrate:" + dispatchToken}}, reason: "submission_ambiguous"},
		{name: "wrong token", rows: [][]driver.Value{{testEntry, "app_cluster", "go-migrate:" + strings.Repeat("a", 32)}}, reason: "submission_correlation_invalid"},
		{name: "wrong cluster", rows: [][]driver.Value{{testEntry, "other_cluster", "go-migrate:" + dispatchToken}}, reason: "submission_correlation_invalid"},
		{name: "invalid entry", rows: [][]driver.Value{{"latest", "app_cluster", "go-migrate:" + dispatchToken}}, reason: "submission_correlation_invalid"},
		{name: "token reused for different SQL", rows: [][]driver.Value{{testEntry, "app_cluster", "go-migrate:" + dispatchToken, strings.Repeat("b", 64)}}, reason: "submission_sql_mismatch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, owner, topology := dispatchFixture(t, dispatchTopology(clusterRows()), dispatchAssociation(tc.rows...))
			report, err := inspectSubmission(t.Context(), db, topology, dispatchToken, dispatchHash)
			if err != nil || report.State != Unknown || report.Reason != tc.reason || owner.execs != 0 {
				t.Fatalf("unsafe association result=%+v error=%v", report, err)
			}
		})
	}
}

func TestInspectSubmissionRejectsExpiryExtraEntryAndPostReadTopologyChange(t *testing.T) {
	for _, tc := range []struct {
		name     string
		post     dispatchRead
		topology [][]driver.Value
		reason   string
	}{
		{name: "expired after queue read", post: dispatchAssociation(), reason: "submission_association_changed"},
		{name: "reused after queue read", post: dispatchAssociation(associationRow(), []driver.Value{"query-0000000124", "app_cluster", "go-migrate:" + dispatchToken}), reason: "submission_association_changed"},
		{name: "SQL changed after queue read", post: dispatchAssociation([]driver.Value{testEntry, "app_cluster", "go-migrate:" + dispatchToken, strings.Repeat("b", 64)}), reason: "submission_association_changed"},
		{name: "changed after association", post: dispatchAssociation(associationRow()), topology: clusterRows()[:1], reason: "topology_changed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reads := []dispatchRead{dispatchTopology(clusterRows()), dispatchAssociation(associationRow()), dispatchTopology(clusterRows()), dispatchQueue(finishedRows()), dispatchTopology(clusterRows()), tc.post}
			if tc.topology != nil {
				reads = append(reads, dispatchTopology(tc.topology))
			}
			db, owner, topology := dispatchFixture(t, reads...)
			report, err := inspectSubmission(t.Context(), db, topology, dispatchToken, dispatchHash)
			if err != nil || report.State != Unknown || report.Reason != tc.reason || owner.execs != 0 {
				t.Fatalf("changed terminal proof=%+v error=%v", report, err)
			}
		})
	}
}

func TestInspectSubmissionPreservesReadCancellationAndRedactsTailErrors(t *testing.T) {
	for _, cause := range []error{context.Canceled, context.DeadlineExceeded, errors.New("fixture-private-statement password=fixture-secret")} {
		association := dispatchAssociation(associationRow())
		association.tail = cause
		db, _, topology := dispatchFixture(t, dispatchTopology(clusterRows()), association)
		report, err := inspectSubmission(t.Context(), db, topology, dispatchToken, dispatchHash)
		if !errors.Is(err, ErrRead) || report.State != Unknown || strings.Contains(err.Error(), "fixture-") {
			t.Fatalf("unsafe read failure=%+v %v", report, err)
		}
		if errors.Is(cause, context.Canceled) && !errors.Is(err, context.Canceled) || errors.Is(cause, context.DeadlineExceeded) && !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal("reconciliation lost context error identity")
		}
	}
}

func TestCanonicalSQLHashBindsVerifiedServerAndRejectsInvalidEvidence(t *testing.T) {
	db, owner, topology := dispatchFixture(t, dispatchTopology(clusterRows()), dispatchHashRead(dispatchHash), dispatchTopology(clusterRows()))
	digest, err := canonicalSQLHash(t.Context(), db, topology, dispatchStatement)
	if err != nil || digest != dispatchHash || owner.execs != 0 {
		t.Fatalf("canonical SQL hash=%s error=%v writes=%d", digest, err, owner.execs)
	}
	for _, bad := range []driver.Value{nil, "", strings.Repeat("A", 64), "fixture-private-SQL"} {
		db, _, topology := dispatchFixture(t, dispatchTopology(clusterRows()), dispatchHashRead(bad))
		if _, err := canonicalSQLHash(t.Context(), db, topology, dispatchStatement); !errors.Is(err, ErrRead) || strings.Contains(err.Error(), "fixture-") {
			t.Fatalf("invalid canonical hash evidence error=%v", err)
		}
	}
	db, _, topology = dispatchFixture(t, dispatchTopology(clusterRows()), dispatchHashRead(dispatchHash), dispatchTopology(clusterRows()[:1]))
	if _, err := canonicalSQLHash(t.Context(), db, topology, dispatchStatement); !errors.Is(err, ErrTopology) {
		t.Fatalf("changed canonical server topology error=%v", err)
	}
}

func TestSubmissionAssociationRowBoundDoesNotUseDistinct(t *testing.T) {
	rows := make([][]driver.Value, maxTargets+1)
	for i := range rows {
		rows[i] = associationRow()
	}
	db, owner, topology := dispatchFixture(t, dispatchTopology(clusterRows()), dispatchAssociation(rows...))
	report, err := inspectSubmission(t.Context(), db, topology, dispatchToken, dispatchHash)
	if err != nil || report.State != Unknown || report.Reason != "submission_ambiguous" || owner.execs != 0 {
		t.Fatalf("oversized association=%+v error=%v", report, err)
	}
}
