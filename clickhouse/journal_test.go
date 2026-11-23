// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package clickhouse

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"sync"
	"testing"
)

const testJournalPath = "/gomigrate/app_cluster/app/history"

func claimRecord(token string) journalRecord {
	topology := Topology{cluster: "app_cluster", targets: []Target{{"node-a", 9000, 1, 1}, {"node-b", 9000, 1, 2}}}
	target := digest("go-migrate/clickhouse/database/v1", topologyFingerprint(topology), "app", "33333333-3333-4333-8333-333333333333,44444444-4444-4444-8444-444444444444")
	return journalRecord{"claim", strings.Repeat(token, 32), "1", strings.Repeat("a", 64), "up", strings.Repeat("b", 64), target}
}

func TestJournalSharedBootstrapStrictClaimsAndDirtyPersistence(t *testing.T) {
	f := newJournalFixture(t)
	js := [2]*Journal{f.journal(t, 0), f.journal(t, 1)}
	if _, err := js[0].read(t.Context()); !errors.Is(err, ErrJournalState) || f.writes != 0 {
		t.Fatalf("uninitialized read wrote state: %v, writes=%d", err, f.writes)
	}
	var workers sync.WaitGroup
	results := make(chan error, 2)
	for _, journal := range js {
		workers.Go(func() { results <- journal.Initialize(t.Context()) })
	}
	workers.Wait()
	for range 2 {
		if err := <-results; err != nil {
			t.Fatalf("concurrent bootstrap: %v", err)
		}
	}
	a, err := js[0].read(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	b, err := js[1].read(t.Context())
	if err != nil || a.Identity == "" || a.Identity != b.Identity || a.Revision != 0 {
		t.Fatalf("split genesis: %+v %+v %v", a, b, err)
	}
	for i, journal := range js {
		record := claimRecord(string(rune('a' + i)))
		workers.Go(func() { results <- journal.append(t.Context(), a.Identity, 1, record) })
	}
	workers.Wait()
	var won, conflicted int
	for range 2 {
		err := <-results
		switch {
		case err == nil:
			won++
		case errors.Is(err, ErrJournalConflict):
			conflicted++
		default:
			t.Fatalf("claim race: %v", err)
		}
	}
	if won != 1 || conflicted != 1 {
		t.Fatalf("claim winners=%d conflicts=%d", won, conflicted)
	}
	// A new Journal/client sees the permanent dirty claim after the claimant's
	// lifetime, and cannot append a second claim or overwrite the first revision.
	reopened := f.journal(t, 1)
	state, err := reopened.read(t.Context())
	if err != nil || state.Identity != a.Identity || state.Revision != 1 || len(state.Records) != 1 {
		t.Fatalf("reopened dirty claim = %+v, %v", state, err)
	}
	if err := reopened.append(t.Context(), state.Identity, 2, claimRecord("d")); !errors.Is(err, ErrJournalState) {
		t.Fatalf("dirty claim released: %v", err)
	}
	if err := reopened.append(t.Context(), state.Identity, 1, state.Records[0]); !errors.Is(err, ErrJournalConflict) {
		t.Fatalf("existing claim accepted for redispatch: %v", err)
	}
	complete := state.Records[0]
	complete.Kind = "complete"
	if err := reopened.append(t.Context(), state.Identity, 2, complete); err != nil {
		t.Fatal(err)
	}
	if err := reopened.append(t.Context(), state.Identity, 3, state.Records[0]); !errors.Is(err, ErrJournalState) {
		t.Fatalf("old token replay accepted: %v", err)
	}
	if err := reopened.append(t.Context(), state.Identity, 3, claimRecord("d")); err != nil {
		t.Fatal(err)
	}
	if err := reopened.append(t.Context(), state.Identity, 2, complete); err != nil {
		t.Fatalf("concurrent completion after a newer claim is not idempotent: %v", err)
	}
	state.Records[0].Token = "mutated"
	final, err := js[0].read(t.Context())
	if err != nil || final.Revision != 3 || !journalToken.MatchString(final.Records[0].Token) {
		t.Fatalf("readback mutated durable state: %+v, %v", final, err)
	}
}

func TestJournalRejectsForeignSchemaAndSplitKeeperBeforeUse(t *testing.T) {
	for _, failure := range []string{"local engine", "remote engine", "remote path", "remote path whitespace", "remote primary key", "remote primary punctuation", "remote columns", "foreign rows", "split genesis"} {
		t.Run(failure, func(t *testing.T) {
			f := newJournalFixture(t)
			j := f.journal(t, 0)
			f.created = [2]bool{true, true}
			switch failure {
			case "local engine":
				f.engines[0] = "Memory"
			case "remote engine":
				f.engines[1] = "Memory"
			case "remote path":
				f.paths[1] = "/gomigrate/other/app/history"
			case "remote path whitespace":
				f.paths[1] = "/go migrate/app_cluster/app/history"
			case "remote primary key":
				f.primary[1] = "payload"
			case "remote primary punctuation":
				f.primary[1] = "`revision``"
			case "remote columns":
				f.badColumns = true
			case "foreign rows":
				f.records[1] = `{"private":"foreign"}`
			case "split genesis":
				if err := j.Initialize(t.Context()); err != nil {
					t.Fatal(err)
				}
				f.splitGenesis = true
			}
			before := f.writes
			if err := j.Initialize(t.Context()); !errors.Is(err, ErrJournalState) || f.writes != before {
				t.Fatalf("foreign control state used: err=%v writes before=%d after=%d", err, before, f.writes)
			}
		})
	}
}

func TestJournalAppendBindsIdentityAndCurrentMembership(t *testing.T) {
	for _, changed := range []string{"identity", "membership"} {
		t.Run(changed, func(t *testing.T) {
			f := newJournalFixture(t)
			j := f.journal(t, 0)
			if err := j.Initialize(t.Context()); err != nil {
				t.Fatal(err)
			}
			approved, err := j.read(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if changed == "identity" {
				f.records = make(map[uint64]string)
				if err := j.Initialize(t.Context()); err != nil {
					t.Fatal(err)
				}
			} else {
				f.changedPort = true
			}
			before := f.writes
			if err := j.append(t.Context(), approved.Identity, 1, claimRecord("a")); !errors.Is(err, ErrJournalConflict) || f.writes != before {
				t.Fatalf("changed target admitted: %v writes before/after %d/%d", err, before, f.writes)
			}
		})
	}
}

func TestJournalClaimReservesCompletionCapacity(t *testing.T) {
	claim := claimRecord("a")
	complete := claim
	complete.Kind = "complete"
	claimBytes, completeBytes := len(recordPayload(claim)), len(recordPayload(complete))
	boundary := journalMaxBytes - claimBytes - completeBytes - 2*journalRowOverhead
	if journalAppendFits(boundary+1, 1, claim, claimBytes) || !journalAppendFits(boundary, 1, claim, claimBytes) {
		t.Fatal("claim does not reserve the exact future completion payload")
	}
	if journalAppendFits(0, journalMaxRecords, claim, claimBytes) || !journalAppendFits(0, journalMaxRecords-1, claim, claimBytes) {
		t.Fatal("claim does not reserve the final completion revision")
	}
	if !journalAppendFits(journalMaxBytes-completeBytes-journalRowOverhead, journalMaxRecords, complete, completeBytes) {
		t.Fatal("reserved final completion was rejected")
	}
}

func TestJournalLostWriteResponseIsVerifiedWithoutRetry(t *testing.T) {
	for _, tc := range []struct {
		name                string
		committed, canceled bool
	}{
		{"committed response lost", true, false},
		{"no observed write", false, false},
		{"committed then canceled", true, true},
		{"unobserved then canceled", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newJournalFixture(t)
			j := f.journal(t, 0)
			if err := j.Initialize(t.Context()); err != nil {
				t.Fatal(err)
			}
			state, err := j.read(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.canceled {
				f.cancelLostReply = cancel
			}
			f.loseReply, f.commitLostWrite = true, tc.committed
			before := f.writes
			err = j.append(ctx, state.Identity, 1, claimRecord("a"))
			if tc.committed && err != nil {
				t.Fatalf("durable claim not recognized: %v", err)
			}
			if !tc.committed && !errors.Is(err, ErrJournalWriteUnknown) {
				t.Fatalf("unobserved write = %v", err)
			}
			if tc.canceled && (!errors.Is(ctx.Err(), context.Canceled) || (!tc.committed && !errors.Is(err, context.Canceled))) {
				t.Fatalf("lost cancellation identity: ctx=%v err=%v", ctx.Err(), err)
			}
			if f.writes != before+1 || (err != nil && strings.Contains(err.Error(), "private")) {
				t.Fatalf("insert retried or diagnostic leaked: attempts=%d err=%v", f.writes-before, err)
			}
		})
	}
}

func TestJournalRejectsNoncanonicalConfigurationAndCorruptChains(t *testing.T) {
	f := newJournalFixture(t)
	db := f.db(t, 0)
	for _, tc := range []struct{ database, cluster, path string }{
		{"system", "app_cluster", "/gomigrate/app_cluster/system/history"},
		{"app", "app_cluster", testJournalPath + "/other"},
		{"app", "app_cluster", "/gomigrate/app_cluster/../app/history"},
		{"app", "app_cluster", "/arbitrary/app_cluster/app/history"},
		{"app`", "app_cluster", testJournalPath},
	} {
		if _, err := NewJournal(db, tc.database, tc.cluster, tc.path); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("invalid configuration accepted: %v", err)
		}
	}
	j := f.journal(t, 0)
	if err := j.Initialize(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		rows map[uint64]string
	}{
		{"gap", map[uint64]string{2: recordPayload(claimRecord("a"))}},
		{"unpaired completion", map[uint64]string{1: strings.Replace(recordPayload(claimRecord("a")), "claim", "complete", 1)}},
		{"unknown field", map[uint64]string{1: strings.Replace(recordPayload(claimRecord("a")), "{", `{"extra":0,`, 1)}},
		{"oversize", map[uint64]string{1: strings.Repeat("x", journalMaxPayload+1)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.records = map[uint64]string{0: f.records[0]}
			for revision, payload := range tc.rows {
				f.records[revision] = payload
			}
			if _, err := j.read(t.Context()); !errors.Is(err, ErrJournalState) {
				t.Fatalf("corrupt chain accepted: %v", err)
			}
		})
	}
}

func recordPayload(record journalRecord) string {
	data, _ := json.Marshal(record)
	return string(data)
}

// A stateful database/sql boundary exercises production bootstrap, schema reads,
// strict INSERT text, append verification and reopen behavior without a service.
type journalFixture struct {
	mu                         sync.Mutex
	t                          *testing.T
	created                    [2]bool
	engines, paths, primary    [2]string
	records                    map[uint64]string
	writes                     int
	badColumns, splitGenesis   bool
	changedPort                bool
	loseReply, commitLostWrite bool
	cancelLostReply            context.CancelFunc
}

func newJournalFixture(t *testing.T) *journalFixture {
	return &journalFixture{t: t, engines: [2]string{"KeeperMap", "KeeperMap"}, paths: [2]string{testJournalPath, testJournalPath},
		primary: [2]string{"revision", "revision"}, records: make(map[uint64]string)}
}

func (f *journalFixture) db(t *testing.T, node int) *sql.DB {
	t.Helper()
	db := sql.OpenDB(&journalConnector{fixture: f, node: node})
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func (f *journalFixture) journal(t *testing.T, node int) *Journal {
	t.Helper()
	j, err := NewJournal(f.db(t, node), "app", "app_cluster", testJournalPath)
	if err != nil {
		t.Fatal(err)
	}
	return j
}

type journalConnector struct {
	fixture *journalFixture
	node    int
}

func (c *journalConnector) Connect(context.Context) (driver.Conn, error) { return c, nil }
func (c *journalConnector) Driver() driver.Driver                        { return evidenceDriver{} }
func (c *journalConnector) Close() error                                 { return nil }
func (c *journalConnector) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("unexpected prepare")
}
func (c *journalConnector) Begin() (driver.Tx, error) {
	return nil, errors.New("unexpected transaction")
}

func (c *journalConnector) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	f := c.fixture
	f.mu.Lock()
	defer f.mu.Unlock()
	currentDatabase := strings.HasPrefix(query, "SELECT currentDatabase()")
	for _, setting := range []string{"use_query_cache = 0", "read_overflow_mode = 'throw'", "timeout_overflow_mode = 'throw'", "sort_overflow_mode = 'throw'"} {
		if currentDatabase && setting != "use_query_cache = 0" {
			continue
		}
		if !strings.Contains(query, setting) {
			f.t.Errorf("unsafe journal read lacks %s", setting)
		}
	}
	var values [][]driver.Value
	columns := []string{"a", "b", "c", "d"}
	remote := strings.Contains(query, "clusterAllReplicas")
	nodes := []int{c.node}
	if remote {
		nodes = []int{0, 1}
	}
	switch {
	case currentDatabase:
		columns = []string{"currentDatabase()"}
		values = [][]driver.Value{{"app"}}
	case strings.Contains(query, "system.databases"):
		columns = []string{"source", "engine", "uuid"}
		values = [][]driver.Value{
			{int64(1), "Atomic", "33333333-3333-4333-8333-333333333333"},
			{int64(2), "Atomic", "44444444-4444-4444-8444-444444444444"},
		}
	case strings.Contains(query, "system.clusters"):
		values = clusterRows()
		if f.changedPort {
			values[0][2] = int64(9440)
		}
		if c.node == 1 {
			for _, row := range values {
				row[0] = "22222222-2222-4222-8222-222222222222"
			}
		}
		columns = []string{"server", "host", "port", "shard", "replica"}
	case strings.Contains(query, "system.tables"):
		for _, node := range nodes {
			if !f.created[node] {
				continue
			}
			shard := int64(0)
			if remote {
				shard = int64(node + 1)
			}
			values = append(values, []driver.Value{shard, f.engines[node], "KeeperMap('" + f.paths[node] + "') PRIMARY KEY revision", f.primary[node]})
		}
	case strings.Contains(query, "system.columns"):
		columns = []string{"source", "name", "type", "kind", "expression", "position"}
		for _, node := range nodes {
			if !f.created[node] {
				continue
			}
			shard := int64(0)
			if remote {
				shard = int64(node + 1)
			}
			payloadType := "String"
			if f.badColumns && node == 1 {
				payloadType = "UInt64"
			}
			values = append(values, []driver.Value{shard, "revision", "UInt64", "", "", int64(1)}, []driver.Value{shard, "payload", payloadType, "", "", int64(2)})
		}
	case remote:
		columns = []string{"source", "revision", "payload"}
		if genesis, ok := f.records[0]; ok {
			for _, node := range nodes {
				payload := genesis
				if f.splitGenesis && node == 1 {
					payload = strings.Replace(genesis, `"identity":"`, `"identity":"f`, 1)
				}
				values = append(values, []driver.Value{int64(node + 1), int64(0), payload})
			}
		}
	default:
		columns = []string{"revision", "payload"}
		keys := make([]int, 0, len(f.records))
		for key := range f.records {
			keys = append(keys, int(key))
		}
		sort.Ints(keys)
		for _, key := range keys {
			values = append(values, []driver.Value{int64(key), f.records[uint64(key)]})
		}
	}
	return &evidenceRows{columns: columns, values: values}, nil
}

func (c *journalConnector) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	f := c.fixture
	f.mu.Lock()
	defer f.mu.Unlock()
	if strings.HasPrefix(query, "CREATE TABLE IF NOT EXISTS") {
		f.created = [2]bool{true, true}
		return driver.RowsAffected(0), nil
	}
	f.writes++
	if !strings.Contains(query, "keeper_map_strict_mode = 1, async_insert = 0") || !strings.Contains(query, "(revision, payload)") {
		f.t.Error("journal insert lacks strict synchronous explicit columns")
	}
	revision := uint64(args[0].Value.(int64))
	payload := args[1].Value.(string)
	if _, exists := f.records[revision]; exists {
		return nil, errors.New("private duplicate key")
	}
	if f.loseReply {
		f.loseReply = false
		if f.commitLostWrite {
			f.records[revision] = payload
		}
		if f.cancelLostReply != nil {
			f.cancelLostReply()
		}
		return nil, errors.New("private response lost")
	}
	f.records[revision] = payload
	return driver.RowsAffected(1), nil
}
