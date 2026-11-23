// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package clickhouse

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
)

const testEntry = "query-0000000123"

func clusterRows() [][]driver.Value {
	return [][]driver.Value{
		{"11111111-1111-4111-8111-111111111111", "node-b", int64(9000), int64(1), int64(2)},
		{"11111111-1111-4111-8111-111111111111", "node-a", int64(9000), int64(1), int64(1)},
	}
}

func finishedRows() [][]driver.Value {
	return [][]driver.Value{
		{testEntry, "app_cluster", "node-b", int64(9000), "Finished", int64(0)},
		{testEntry, "app_cluster", "node-a", int64(9000), "Finished", int64(0)},
	}
}

func TestInspectDDLPublicEvidence(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func([][]driver.Value) [][]driver.Value
		want   DDLState
	}{
		{"complete", func(rows [][]driver.Value) [][]driver.Value { return rows }, Complete},
		{"active", func(rows [][]driver.Value) [][]driver.Value { rows[0][4], rows[0][5] = "Active", nil; return rows }, Pending},
		{"inactive", func(rows [][]driver.Value) [][]driver.Value { rows[0][4] = "Inactive"; return rows }, Pending},
		{"failed", func(rows [][]driver.Value) [][]driver.Value { rows[0][5] = int64(60); return rows }, Failed},
		{"missing", func(rows [][]driver.Value) [][]driver.Value { return rows[:1] }, Unknown},
		{"expired", func([][]driver.Value) [][]driver.Value { return nil }, Unknown},
		{"duplicate", func(rows [][]driver.Value) [][]driver.Value { return append(rows, rows[0]) }, Unknown},
		{"unexpected host", func(rows [][]driver.Value) [][]driver.Value { rows[0][2] = "node-c"; return rows }, Unknown},
		{"wrong native port", func(rows [][]driver.Value) [][]driver.Value { rows[0][3] = int64(9440); return rows }, Unknown},
		{"null host", func(rows [][]driver.Value) [][]driver.Value { rows[0][2] = nil; return rows }, Unknown},
		{"null port", func(rows [][]driver.Value) [][]driver.Value { rows[0][3] = nil; return rows }, Unknown},
		{"null status", func(rows [][]driver.Value) [][]driver.Value { rows[0][4] = nil; return rows }, Unknown},
		{"null finished code", func(rows [][]driver.Value) [][]driver.Value { rows[0][5] = nil; return rows }, Unknown},
		{"removing", func(rows [][]driver.Value) [][]driver.Value { rows[0][4] = "Removing"; return rows }, Unknown},
		{"unknown status", func(rows [][]driver.Value) [][]driver.Value { rows[0][4] = "Unknown"; return rows }, Unknown},
		{"wrong entry", func(rows [][]driver.Value) [][]driver.Value { rows[0][0] = "query-0000000124"; return rows }, Unknown},
		{"wrong cluster", func(rows [][]driver.Value) [][]driver.Value { rows[0][1] = "other_cluster"; return rows }, Unknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := evidenceDB(t, topologyReply(clusterRows()), topologyReply(clusterRows()),
				queueReply(tc.change(finishedRows())), topologyReply(clusterRows()))
			topology, err := SnapshotCluster(t.Context(), db, "app_cluster")
			if err != nil {
				t.Fatal(err)
			}
			// Mutating public readback must never alter the frozen membership.
			readback := topology.Targets()
			if topology.Cluster() != "app_cluster" || readback[0].Host != "node-a" {
				t.Fatalf("unordered topology: %+v", readback)
			}
			readback[0].Host = "node-c"
			report, err := InspectDDL(t.Context(), db, topology, testEntry)
			if err != nil || report.State != tc.want || report.Cluster != "app_cluster" || report.Entry != testEntry {
				t.Fatalf("InspectDDL = %+v, %v; want %s", report, err, tc.want)
			}
			if len(report.Hosts) < 2 || topology.Targets()[0].Host != "node-a" {
				t.Fatalf("lost expected host evidence or changed frozen membership: %+v", report)
			}
		})
	}
}

func TestInspectDDLRejectsTopologyChanges(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func([][]driver.Value) [][]driver.Value
	}{
		{"server identity", func(rows [][]driver.Value) [][]driver.Value {
			for _, row := range rows {
				row[0] = "22222222-2222-4222-8222-222222222222"
			}
			return rows
		}},
		{"native port", func(rows [][]driver.Value) [][]driver.Value { rows[0][2] = int64(9440); return rows }},
		{"shard position", func(rows [][]driver.Value) [][]driver.Value { rows[0][3] = int64(2); return rows }},
		{"member removed", func(rows [][]driver.Value) [][]driver.Value { return rows[:1] }},
		{"cluster removed", func([][]driver.Value) [][]driver.Value { return nil }},
	} {
		for _, afterQueue := range []bool{false, true} {
			stage := "before queue"
			if afterQueue {
				stage = "after queue"
			}
			t.Run(tc.name+"/"+stage, func(t *testing.T) {
				script := []evidenceReply{topologyReply(clusterRows())}
				if afterQueue {
					script = append(script, topologyReply(clusterRows()), queueReply(finishedRows()))
				}
				script = append(script, topologyReply(tc.change(clusterRows())))
				db := evidenceDB(t, script...)
				topology, err := SnapshotCluster(t.Context(), db, "app_cluster")
				if err != nil {
					t.Fatal(err)
				}
				report, err := InspectDDL(t.Context(), db, topology, testEntry)
				if err != nil || report.State != Unknown || report.Reason != "topology_changed" {
					t.Fatalf("changed topology certified: %+v, %v", report, err)
				}
			})
		}
	}
}

func TestEvidenceRejectsInvalidInputAndTopology(t *testing.T) {
	db := evidenceDB(t)
	for _, cluster := range []string{"", "cluster;SELECT", "a.b", strings.Repeat("x", 129)} {
		if _, err := SnapshotCluster(t.Context(), db, cluster); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("invalid cluster accepted: %v", err)
		}
	}
	if _, err := InspectDDL(t.Context(), db, Topology{}, testEntry); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("uninitialized topology accepted: %v", err)
	}
	validDB := evidenceDB(t, topologyReply(clusterRows()))
	topology, err := SnapshotCluster(t.Context(), validDB, "app_cluster")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := InspectDDL(t.Context(), db, topology, testEntry); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("cross-DB topology accepted: %v", err)
	}
	for _, entry := range []string{"", "query-1", "query-0000000123/finished", "query-0000000123'"} {
		if _, err := InspectDDL(t.Context(), validDB, topology, entry); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("invalid entry accepted: %v", err)
		}
	}
	duplicate := clusterRows()
	duplicate[1] = duplicate[0]
	if _, err := SnapshotCluster(t.Context(), evidenceDB(t, topologyReply(duplicate)), "app_cluster"); !errors.Is(err, ErrTopology) {
		t.Fatalf("duplicate topology accepted: %v", err)
	}
}

func TestInspectDDLReadFailureIsUnknownAndRedacted(t *testing.T) {
	for _, cause := range []error{errors.New("password=private SQL document secret"), context.Canceled, context.DeadlineExceeded} {
		t.Run(cause.Error(), func(t *testing.T) {
			reply := queueReply(finishedRows())
			reply.tailError = cause // Failure after apparently complete rows.
			db := evidenceDB(t, topologyReply(clusterRows()), topologyReply(clusterRows()), reply)
			topology, err := SnapshotCluster(t.Context(), db, "app_cluster")
			if err != nil {
				t.Fatal(err)
			}
			report, err := InspectDDL(t.Context(), db, topology, testEntry)
			if !errors.Is(err, ErrRead) || report.State != Unknown || strings.Contains(err.Error(), "private") {
				t.Fatalf("read failure = %+v, %v", report, err)
			}
			if (cause == context.Canceled || cause == context.DeadlineExceeded) && !errors.Is(err, cause) {
				t.Fatalf("lost context identity: %v", err)
			}
		})
	}
}

func TestInspectDDLDoesNotExposeMalformedEndpointOrStatus(t *testing.T) {
	for _, tc := range []struct {
		name   string
		host   driver.Value
		port   driver.Value
		status driver.Value
	}{
		{"large port", "node-b", int64(74536), "Finished"}, // Narrowing to uint16 would alias native port 9000.
		{"negative port", "node-b", int64(-56536), "Finished"},
		{"hostname control text", "private\nserver\ttext", int64(9000), "Finished"},
		{"status server text", "node-b", int64(9000), "private\nserver\ttext"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows := finishedRows()
			rows[0][2], rows[0][3], rows[0][4] = tc.host, tc.port, tc.status
			db := evidenceDB(t, topologyReply(clusterRows()), topologyReply(clusterRows()), queueReply(rows), topologyReply(clusterRows()))
			topology, err := SnapshotCluster(t.Context(), db, "app_cluster")
			if err != nil {
				t.Fatal(err)
			}
			report, err := InspectDDL(t.Context(), db, topology, testEntry)
			if err != nil || report.State != Unknown {
				t.Fatalf("malformed evidence = %+v, %v", report, err)
			}
			for _, evidence := range report.Hosts {
				if strings.Contains(evidence.Target.Host, "private") || strings.Contains(evidence.Status, "private") {
					t.Fatalf("unvetted server text exposed: %+v", evidence)
				}
				if tc.name != "status server text" && evidence.Status != "Missing" && evidence.Target.Host != "node-a" {
					if evidence.Expected || (tc.name != "hostname control text" && evidence.Target.NativePort != 0) {
						t.Fatalf("malformed endpoint aliased expected target: %+v", evidence)
					}
				}
			}
		})
	}
}

func TestEvidenceBounds(t *testing.T) {
	cluster := make([][]driver.Value, maxTargets+1)
	queue := make([][]driver.Value, maxTargets+1)
	for i := range cluster {
		cluster[i] = []driver.Value{"11111111-1111-4111-8111-111111111111", "node-a", int64(9000 + i), int64(1), int64(i + 1)}
		queue[i] = finishedRows()[0]
	}
	if _, err := SnapshotCluster(t.Context(), evidenceDB(t, topologyReply(cluster)), "app_cluster"); !errors.Is(err, ErrTopology) {
		t.Fatalf("oversized topology accepted: %v", err)
	}
	db := evidenceDB(t, topologyReply(clusterRows()), topologyReply(clusterRows()), queueReply(queue), topologyReply(clusterRows()))
	topology, err := SnapshotCluster(t.Context(), db, "app_cluster")
	if err != nil {
		t.Fatal(err)
	}
	report, err := InspectDDL(t.Context(), db, topology, testEntry)
	if err != nil || report.State != Unknown || report.Reason != "queue_limit" || len(report.Hosts) != maxTargets {
		t.Fatalf("oversized queue = state %s, reason %s, hosts %d, err %v", report.State, report.Reason, len(report.Hosts), err)
	}
}

func TestMetadataQueriesDisableCachingAndPartialResults(t *testing.T) {
	// The public path must override these user/profile settings on every query,
	// including both topology reads. Otherwise stale or truncated membership can
	// agree with an incomplete queue and falsely certify completion.
	db := evidenceDB(t, topologyReply(clusterRows()), topologyReply(clusterRows()),
		queueReply(finishedRows()), topologyReply(clusterRows()))
	topology, err := SnapshotCluster(t.Context(), db, "app_cluster")
	if err != nil {
		t.Fatal(err)
	}
	report, err := InspectDDL(t.Context(), db, topology, testEntry)
	if err != nil || report.State != Complete {
		t.Fatalf("safe metadata reads = %+v, %v", report, err)
	}
}

type evidenceReply struct {
	topology  bool
	values    [][]driver.Value
	tailError error
}

func topologyReply(rows [][]driver.Value) evidenceReply {
	return evidenceReply{topology: true, values: rows}
}
func queueReply(rows [][]driver.Value) evidenceReply { return evidenceReply{values: rows} }

func evidenceDB(t *testing.T, replies ...evidenceReply) *sql.DB {
	t.Helper()
	c := &evidenceConnector{t: t, replies: replies}
	db := sql.OpenDB(c)
	db.SetMaxOpenConns(1)
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close evidence DB: %v", err)
		}
		if len(c.replies) != 0 {
			t.Errorf("%d expected evidence reads were omitted", len(c.replies))
		}
	})
	return db
}

type evidenceConnector struct {
	t       *testing.T
	replies []evidenceReply
}

func (c *evidenceConnector) Connect(context.Context) (driver.Conn, error) { return c, nil }
func (c *evidenceConnector) Driver() driver.Driver                        { return evidenceDriver{} }
func (c *evidenceConnector) Close() error                                 { return nil }
func (c *evidenceConnector) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("unexpected prepare")
}
func (c *evidenceConnector) Begin() (driver.Tx, error) {
	return nil, errors.New("unexpected write transaction")
}

func (c *evidenceConnector) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if len(c.replies) == 0 {
		c.t.Error("unexpected evidence query")
		return nil, errors.New("unexpected query")
	}
	reply := c.replies[0]
	c.replies = c.replies[1:]
	wantArgs := []driver.NamedValue{{Ordinal: 1, Value: testEntry}, {Ordinal: 2, Value: "app_cluster"}}
	wantQuery := ddlQuery
	columns := []string{"entry", "cluster", "host", "port", "status", "exception_code"}
	if reply.topology {
		wantQuery = topologyQuery
		wantArgs = []driver.NamedValue{{Ordinal: 1, Value: "app_cluster"}}
		columns = []string{"server", "host_name", "port", "shard_num", "replica_num"}
	}
	if query != wantQuery || !reflect.DeepEqual(args, wantArgs) {
		c.t.Errorf("query or bound identifiers changed: %q, %+v", query, args)
	}
	if strings.Contains(query, "exception_text") || strings.Contains(query, "SELECT *") ||
		!strings.Contains(query, "LIMIT 4097") || !strings.Contains(query, "result_overflow_mode = 'throw'") {
		c.t.Errorf("unsafe or unbounded metadata selection: %q", query)
	}
	for _, setting := range []string{
		"use_query_cache = 0",
		"result_overflow_mode = 'throw'",
		"read_overflow_mode = 'throw'",
		"read_overflow_mode_leaf = 'throw'",
		"timeout_overflow_mode = 'throw'",
		"timeout_overflow_mode_leaf = 'throw'",
		"sort_overflow_mode = 'throw'",
	} {
		if !strings.Contains(query, setting) {
			c.t.Errorf("metadata query inherits unsafe profile setting: missing %s", setting)
		}
	}
	return &evidenceRows{columns: columns, values: reply.values, tailError: reply.tailError}, nil
}

type evidenceDriver struct{}

func (evidenceDriver) Open(string) (driver.Conn, error) { return nil, errors.New("use connector") }

type evidenceRows struct {
	columns   []string
	values    [][]driver.Value
	tailError error
}

func (r *evidenceRows) Columns() []string { return r.columns }
func (r *evidenceRows) Close() error      { return nil }
func (r *evidenceRows) Next(dest []driver.Value) error {
	if len(r.values) == 0 {
		if r.tailError != nil {
			return r.tailError
		}
		return io.EOF
	}
	copy(dest, r.values[0])
	r.values = r.values[1:]
	return nil
}
