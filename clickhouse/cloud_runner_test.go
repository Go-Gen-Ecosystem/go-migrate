// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package clickhouse

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	goch "github.com/ClickHouse/clickhouse-go/v2"
	migrate "github.com/go-gen-ecosystem/go-migrate"
)

// This stateful database/sql transport exercises the production runner and its
// actual SQL composition. It is deterministic protocol evidence, not Cloud
// conformance; the opt-in managed test owns that separate proof.
type cloudWire struct {
	mu           sync.Mutex
	engine, uuid string
	control      bool
	rows         map[uint64]string
	objects      map[string]cloudRecord
	logs         map[string]cloudRecord
	logMode      string
	loseDDL      bool
	loseClaim    bool
	reads, ddls  int
	claims       int
	ready        chan struct{}
	release      chan struct{}
	afterDDL     func()
}

type cloudWireConnector struct{ wire *cloudWire }
type cloudWireConn struct{ wire *cloudWire }
type cloudWireDriver struct{}

func (cloudWireDriver) Open(string) (driver.Conn, error) { return nil, errors.New("use connector") }
func (c cloudWireConnector) Driver() driver.Driver       { return cloudWireDriver{} }
func (c cloudWireConnector) Connect(context.Context) (driver.Conn, error) {
	return &cloudWireConn{wire: c.wire}, nil
}
func (*cloudWireConn) Close() error { return nil }
func (*cloudWireConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("unexpected prepare")
}
func (*cloudWireConn) Begin() (driver.Tx, error) { return nil, errors.New("unexpected transaction") }

func cloudWireRows(values ...[]driver.Value) driver.Rows {
	count := 1
	if len(values) != 0 {
		count = len(values[0])
	}
	return &evidenceRows{columns: make([]string, count), values: values}
}

func (c *cloudWireConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	w := c.wire
	w.mu.Lock()
	defer w.mu.Unlock()
	w.reads++
	switch {
	case query == cloudIdentity:
		return cloudWireRows([]driver.Value{"app", w.engine, w.uuid}), nil
	case query == cloudCapability:
		return cloudWireRows([]driver.Value{int64(1), int64(1)}), nil
	case query == "SELECT currentUser()"+cloudSettings:
		return cloudWireRows([]driver.Value{"fixture_user"}), nil
	case strings.HasPrefix(query, "SELECT engine, engine_full, primary_key, comment"):
		if !w.control {
			return cloudWireRows(), nil
		}
		path := "/gomigrate/cloud/" + strings.ReplaceAll(w.uuid, "-", "") + "/history"
		return cloudWireRows([]driver.Value{"KeeperMap", "KeeperMap('" + path + "') PRIMARY KEY revision", "revision", cloudJournalComment}), nil
	case query == cloudColumns:
		if args[1].Value == journalTable {
			return cloudWireRows([]driver.Value{"revision", "UInt64", "", "", int64(1)}, []driver.Value{"payload", "String", "", "", int64(2)}), nil
		}
		return cloudWireRows([]driver.Value{"id", "UInt64", "", "", int64(1)}), nil
	case strings.HasPrefix(query, "SELECT revision, payload FROM "):
		values := make([][]driver.Value, 0, len(w.rows))
		for revision := uint64(0); revision < uint64(len(w.rows)); revision++ {
			values = append(values, []driver.Value{int64(revision), w.rows[revision]})
		}
		return cloudWireRows(values...), nil
	case query == cloudObject:
		row, ok := w.objects[args[1].Value.(string)]
		if !ok {
			return cloudWireRows(), nil
		}
		return cloudWireRows([]driver.Value{"SharedMergeTree", row.TableUUID, row.Marker, "id", "id", "", "", row.SQL}), nil
	case query == cloudLogQuery:
		if w.logMode == "denied" {
			return nil, errors.New("private server message SQL credential")
		}
		row, ok := w.logs[args[0].Value.(string)]
		if !ok || w.logMode == "missing" {
			return cloudWireRows(), nil
		}
		statement, user, kind := row.SQL, row.User, "QueryFinish"
		if w.logMode == "wrong SQL" {
			statement += " "
		}
		if w.logMode == "wrong user" {
			user = "another_user"
		}
		if w.logMode == "failed" {
			kind = "ExceptionWhileProcessing"
		}
		values := []driver.Value{kind, statement, "Create", "app", user, row.User, int64(1), row.QueryID, row.QueryID, int64(0), row.Token}
		if w.logMode == "duplicate" {
			return cloudWireRows(values, values), nil
		}
		return cloudWireRows(values), nil
	}
	return nil, errors.New("unexpected Cloud read")
}

func (c *cloudWireConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	w := c.wire
	if strings.HasPrefix(query, "INSERT INTO ") {
		var row cloudRecord
		if len(args) != 2 || json.Unmarshal([]byte(args[1].Value.(string)), &row) != nil {
			return nil, errors.New("unexpected journal parameters")
		}
		w.mu.Lock()
		ready, release := w.ready, w.release
		w.mu.Unlock()
		if row.Kind == "claim" && ready != nil {
			ready <- struct{}{}
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		w.mu.Lock()
		defer w.mu.Unlock()
		if !strings.Contains(query, "keeper_map_strict_mode = 1, async_insert = 0") {
			return nil, errors.New("unsafe journal insert")
		}
		if _, found := w.rows[row.Revision]; found {
			return nil, errors.New("strict duplicate key")
		}
		w.rows[row.Revision] = args[1].Value.(string)
		if row.Kind == "claim" {
			w.claims++
			if w.loseClaim {
				return nil, driver.ErrBadConn
			}
		}
		return driver.RowsAffected(0), nil
	}
	w.mu.Lock()
	if strings.HasPrefix(query, "CREATE TABLE `app`.`gomigrate_history`") {
		defer w.mu.Unlock()
		if w.control || strings.Contains(query, "ON CLUSTER") || !strings.Contains(query, "ENGINE = KeeperMap(") {
			return nil, errors.New("unexpected bootstrap")
		}
		w.control = true
		return driver.RowsAffected(0), nil
	}
	if !strings.HasPrefix(query, "CREATE TABLE `app`.`events` UUID '") || strings.Contains(query, "ON CLUSTER") {
		w.mu.Unlock()
		return nil, errors.New("unexpected mutation")
	}
	w.ddls++
	var claim cloudRecord
	for _, payload := range w.rows {
		var candidate cloudRecord
		if json.Unmarshal([]byte(payload), &candidate) == nil && candidate.Kind == "claim" && candidate.SQL == query {
			claim = candidate
		}
	}
	if claim.QueryID == "" || w.objects[claim.Table].TableUUID != "" || !cloudWireOptionsMatch(ctx, claim) {
		w.mu.Unlock()
		return nil, errors.New("missing claim or existing table")
	}
	w.objects[claim.Table], w.logs[claim.QueryID] = claim, claim
	lose, after := w.loseDDL, w.afterDDL
	w.mu.Unlock()
	if after != nil {
		after()
	}
	if lose {
		return nil, driver.ErrBadConn
	}
	return driver.RowsAffected(0), nil
}

// Observe the options consumed by the pinned official SDK, rather than
// assuming our transport's fabricated log can stand in for query_id binding.
func cloudWireOptionsMatch(ctx context.Context, claim cloudRecord) bool {
	matched := false
	_ = goch.Context(ctx, func(options *goch.QueryOptions) error {
		value := reflect.ValueOf(options).Elem()
		id, settings, async := value.FieldByName("queryID"), value.FieldByName("settings"), value.FieldByName("async")
		if !id.IsValid() || !settings.IsValid() || !async.IsValid() || id.String() != claim.QueryID || async.FieldByName("ok").Bool() {
			return nil
		}
		comment := settings.MapIndex(reflect.ValueOf("log_comment"))
		explicit := settings.MapIndex(reflect.ValueOf("database_replicated_allow_explicit_uuid"))
		if comment.IsValid() && explicit.IsValid() && comment.Elem().Kind() == reflect.String && comment.Elem().String() == claim.Token &&
			explicit.Elem().Kind() == reflect.Int && explicit.Elem().Int() == 1 {
			matched = true
		}
		return nil
	})
	return matched
}

func cloudTestTarget() CloudTarget {
	return CloudTarget{Endpoint: "fixture.us-east-1.aws.clickhouse.cloud:9440", ServiceID: "11111111-1111-4111-8111-111111111111", Database: "app", RestoreGeneration: strings.Repeat("a", 64)}
}

func cloudTestFiles() fstest.MapFS {
	return fstest.MapFS{
		"1_events.up.sql":   {Data: []byte("CREATE TABLE events (id UInt64) ENGINE = MergeTree ORDER BY id")},
		"1_events.down.sql": {Data: []byte("DROP TABLE events")},
	}
}

func newCloudWire(t *testing.T) (*cloudWire, *sql.DB, *CloudRunner) {
	t.Helper()
	w := &cloudWire{engine: "Shared", uuid: "22222222-2222-4222-8222-222222222222", rows: make(map[uint64]string), objects: make(map[string]cloudRecord), logs: make(map[string]cloudRecord)}
	db := sql.OpenDB(cloudWireConnector{w})
	db.SetMaxOpenConns(4)
	t.Cleanup(func() { _ = db.Close() })
	r, err := NewCloudRunner(db, cloudTestTarget(), cloudTestFiles())
	if err != nil {
		t.Fatal(err)
	}
	return w, db, r
}

func cloudTestPlan(t *testing.T, r *CloudRunner) CloudPlan {
	t.Helper()
	if err := r.Initialize(t.Context()); err != nil {
		t.Fatal(err)
	}
	p, err := r.Plan(t.Context(), migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestCloudProductionCompositionAndBoundNoop(t *testing.T) {
	w, db, r := newCloudWire(t)
	p := cloudTestPlan(t, r)
	if p.Reversible || p.ID == "" || !strings.Contains(p.SQL, " UUID '"+p.TableUUID+"'") || !strings.Contains(p.SQL, " COMMENT '"+p.Marker+"'") || p.Binding.DatabaseUUID != w.uuid {
		t.Fatalf("invalid bound CREATE preview: %+v", p)
	}
	ctx := goch.Context(t.Context(), goch.WithAsync(true), goch.WithQueryID("unrelated"), goch.WithSettings(goch.Settings{"log_comment": "wrong"}))
	if _, err := r.Execute(ctx, migrate.Up, p.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Execute(t.Context(), migrate.Up, p.ID); !errors.Is(err, migrate.ErrPlanChanged) {
		t.Fatalf("stale CREATE approval: %v", err)
	}
	if _, err := r.Plan(t.Context(), migrate.Down); !errors.Is(err, migrate.ErrIrreversible) {
		t.Fatalf("DROP must stay irreversible: %v", err)
	}
	sourceFree, _ := NewCloudRunner(db, r.target, nil)
	receipt, err := sourceFree.Receipt(t.Context(), p.ID)
	if err != nil || receipt.TableUUID != p.TableUUID || receipt.Revision != 2 || receipt.JournalEpoch != p.JournalEpoch || receipt.Binding != p.Binding {
		t.Fatalf("receipt=%+v error=%v", receipt, err)
	}
	if _, err := sourceFree.Receipt(t.Context(), strings.Repeat("b", 64)); !errors.Is(err, ErrCloudReceiptMissing) {
		t.Fatalf("absence certified a receipt: %v", err)
	}
	if err := sourceFree.Resume(t.Context()); err != nil {
		t.Fatal(err)
	}
	noop, err := r.Plan(t.Context(), migrate.Up)
	if err != nil || noop.ID == "" || noop.Version != "" || noop.ID == p.ID {
		t.Fatalf("no-op not bound: %+v %v", noop, err)
	}
	if _, err := r.Execute(t.Context(), migrate.Up, noop.ID); err != nil {
		t.Fatal(err)
	}
	if w.ddls != 1 || len(w.rows) != 3 {
		t.Fatal("no-op or stale approval mutated history")
	}
	otherTarget := r.target
	otherTarget.RestoreGeneration = strings.Repeat("b", 64)
	other, _ := NewCloudRunner(db, otherTarget, cloudTestFiles())
	if _, err := other.Execute(t.Context(), migrate.Up, noop.ID); !errors.Is(err, migrate.ErrApprovalTarget) {
		t.Fatalf("cross-generation no-op accepted: %v", err)
	}
	w.uuid = "33333333-3333-4333-8333-333333333333"
	if _, err := r.Execute(t.Context(), migrate.Up, noop.ID); !errors.Is(err, migrate.ErrApprovalTarget) && !errors.Is(err, ErrJournalState) {
		t.Fatalf("replaced database no-op accepted: %v", err)
	}
}

func TestCloudConcurrentPreparedOperatorsHaveOneCASAndDispatch(t *testing.T) {
	w, db, first := newCloudWire(t)
	p := cloudTestPlan(t, first)
	second, _ := NewCloudRunner(db, first.target, cloudTestFiles())
	w.ready, w.release = make(chan struct{}, 2), make(chan struct{})
	errorsOut := make(chan error, 2)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for _, runner := range []*CloudRunner{first, second} {
		go func() { _, err := runner.Execute(ctx, migrate.Up, p.ID); errorsOut <- err }()
	}
	for range 2 {
		select {
		case <-w.ready:
		case <-ctx.Done():
			t.Fatal("operators did not both reach real strict INSERT")
		}
	}
	close(w.release)
	winners := 0
	for range 2 {
		if err := <-errorsOut; err == nil {
			winners++
		} else if !errors.Is(err, ErrJournalConflict) {
			t.Fatalf("unexpected losing CAS result: %v", err)
		}
	}
	if winners != 1 || w.ddls != 1 || w.claims != 1 || len(w.rows) != 3 {
		t.Fatalf("winners=%d dispatches=%d claims=%d rows=%d", winners, w.ddls, w.claims, len(w.rows))
	}
}

func TestCloudLostReplyRequiresExactPositiveEvidenceWithoutRedispatch(t *testing.T) {
	for _, mode := range []string{"missing", "denied", "wrong SQL", "wrong user", "failed", "duplicate"} {
		t.Run(mode, func(t *testing.T) {
			w, db, r := newCloudWire(t)
			p := cloudTestPlan(t, r)
			w.loseDDL, w.logMode = true, mode
			if _, err := r.Execute(t.Context(), migrate.Up, p.ID); !errors.Is(err, ErrCloudUnresolved) || !errors.Is(err, migrate.ErrDirty) || errors.Is(err, driver.ErrBadConn) {
				t.Fatalf("lost native reply error=%v", err)
			}
			recovery, _ := NewCloudRunner(db, r.target, nil)
			if _, err := recovery.Receipt(t.Context(), p.ID); !errors.Is(err, ErrCloudReceiptMissing) {
				t.Fatalf("pending claim has false receipt: %v", err)
			}
			claim, err := recovery.InspectClaim(t.Context())
			if claim == nil || claim.CanResume || !errors.Is(err, ErrCloudUnresolved) || strings.Contains(err.Error(), "private server") {
				t.Fatalf("unproven inspection=%+v err=%v", claim, err)
			}
			if err := recovery.Resume(t.Context()); !errors.Is(err, ErrCloudUnresolved) {
				t.Fatalf("unproven recovery=%v", err)
			}
			if _, err := r.Execute(t.Context(), migrate.Up, p.ID); !errors.Is(err, migrate.ErrDirty) {
				t.Fatalf("pending CREATE approval could replay: %v", err)
			}
			w.logMode = ""
			if err := recovery.Resume(t.Context()); err != nil {
				t.Fatal(err)
			}
			if _, err := recovery.Receipt(t.Context(), p.ID); err != nil || w.ddls != 1 || len(w.rows) != 3 {
				t.Fatalf("positive recovery resubmitted or lost receipt: %v", err)
			}
		})
	}
}

func TestCloudUnknownClaimAppendNeverDispatches(t *testing.T) {
	w, _, r := newCloudWire(t)
	p := cloudTestPlan(t, r)
	w.loseClaim = true
	if _, err := r.Execute(t.Context(), migrate.Up, p.ID); !errors.Is(err, ErrJournalWriteUnknown) || errors.Is(err, driver.ErrBadConn) {
		t.Fatalf("claim response loss: %v", err)
	}
	if w.ddls != 0 || w.claims != 1 || len(w.rows) != 2 {
		t.Fatal("unknown claim retried or dispatched")
	}
	if err := r.Resume(t.Context()); !errors.Is(err, ErrCloudUnresolved) || w.ddls != 0 {
		t.Fatalf("undispatched claim was resubmitted: %v", err)
	}
}

func TestCloudCopiedMarkerOnDifferentUUIDCannotRecover(t *testing.T) {
	w, db, r := newCloudWire(t)
	p := cloudTestPlan(t, r)
	w.loseDDL = true
	if _, err := r.Execute(t.Context(), migrate.Up, p.ID); !errors.Is(err, ErrCloudUnresolved) {
		t.Fatal(err)
	}
	copy := w.objects[p.Table]
	copy.TableUUID = "55555555-5555-4555-8555-555555555555"
	w.objects[p.Table] = copy
	recovery, _ := NewCloudRunner(db, r.target, nil)
	if err := recovery.Resume(t.Context()); !errors.Is(err, ErrCloudUnresolved) || !errors.Is(err, migrate.ErrPlanChanged) {
		t.Fatalf("copied marker certified a new incarnation: %v", err)
	}
	if len(w.rows) != 2 || w.ddls != 1 {
		t.Fatal("unproven replacement was finished or dispatched")
	}
}

func TestCloudConcurrentRecoveryPositiveReceiptIsSuccess(t *testing.T) {
	w, db, r := newCloudWire(t)
	p := cloudTestPlan(t, r)
	recovery, _ := NewCloudRunner(db, r.target, nil)
	w.afterDDL = func() {
		if err := recovery.Resume(t.Context()); err != nil {
			t.Errorf("independent recovery failed: %v", err)
		}
	}
	if _, err := r.Execute(t.Context(), migrate.Up, p.ID); err != nil {
		t.Fatalf("positive competing finish reported dirty: %v", err)
	}
	if w.ddls != 1 || len(w.rows) != 3 {
		t.Fatal("competing recovery appended extra completion")
	}
}

func TestCloudRefusesOSSAndWrongServiceWithoutMutation(t *testing.T) {
	w, db, r := newCloudWire(t)
	w.engine = "Atomic"
	if err := r.Initialize(t.Context()); !errors.Is(err, migrate.ErrApprovalTarget) || w.control {
		t.Fatalf("ordinary OSS target accepted: %v", err)
	}
	w.engine = "Shared"
	_ = cloudTestPlan(t, r)
	for _, change := range []func(*CloudTarget){
		func(target *CloudTarget) { target.ServiceID = "44444444-4444-4444-8444-444444444444" },
		func(target *CloudTarget) { target.Endpoint = "different.us-east-1.aws.clickhouse.cloud:9440" },
		func(target *CloudTarget) { target.RestoreGeneration = strings.Repeat("c", 64) },
	} {
		target := r.target
		change(&target)
		other, _ := NewCloudRunner(db, target, cloudTestFiles())
		if err := other.Initialize(t.Context()); !errors.Is(err, migrate.ErrApprovalTarget) {
			t.Fatalf("changed binding adopted existing journal: %v", err)
		}
	}
	if w.ddls != 0 || len(w.rows) != 1 {
		t.Fatal("identity checks wrote application state")
	}
}

func TestCloudExecutableCatalogAndStructuredKeyBoundaries(t *testing.T) {
	empty, _ := cloudKey("tuple()")
	column, _ := cloudKey("tuple")
	quotedColumn, _ := cloudKey("`tuple`")
	if empty == column || empty == quotedColumn {
		t.Fatal("empty tuple ordering aliases a real tuple column")
	}
	composite, valid := cloudKey("(plusa,b)")
	if !valid || composite != "plusa,b" {
		t.Fatal("restricted composite key was lost")
	}
	for _, expression := range []string{"plus(a,b)", "tuple(plus(a,b))", "((plusa,b))", "plusa b", "tuple(a,)"} {
		if _, ok := cloudKey(expression); ok {
			t.Fatalf("arbitrary observed key expression accepted: %s", expression)
		}
	}
	for _, statement := range []string{
		"CREATE TABLE events (id UInt64, `ttl` UInt64) ENGINE = MergeTree ORDER BY id",
		"CREATE TABLE `projection` (id UInt64) ENGINE = MergeTree ORDER BY id",
		"DROP TABLE events",
	} {
		files := fstest.MapFS{"1_up.sql": {Data: []byte(statement)}}
		if err := ValidateCloudCatalog(files, "app"); err != nil {
			t.Fatalf("broader syntax API changed: %v", err)
		}
		if err := ValidateCloudRunnerCatalog(files, "app"); !errors.Is(err, migrate.ErrInvalidArgument) {
			t.Fatalf("unverifiable executable catalog accepted: %v", err)
		}
	}
	if err := ValidateCloudRunnerCatalog(cloudTestFiles(), ""); err != nil {
		t.Fatalf("offline unqualified strict validation: %v", err)
	}
	for _, endpoint := range []string{"127.0.0.1:9440", "service.clickhouse.cloud:09440", "bad.-label.clickhouse.cloud:9440", "service.clickhouse.cloud:9440?password=secret"} {
		target := cloudTestTarget()
		target.Endpoint = endpoint
		if err := ValidateCloudTarget(target); !errors.Is(err, migrate.ErrInvalidArgument) || strings.Contains(err.Error(), "secret") {
			t.Fatalf("unsafe endpoint validation=%v", err)
		}
	}
}

func TestCloudClaimReservesExactCompletionBytes(t *testing.T) {
	row := cloudRecord{Kind: "claim", Revision: 9, SQL: strings.Repeat("x", 100), Hash: strings.Repeat("a", 64)}
	claim, _ := json.Marshal(row)
	finish := row
	finish.Kind, finish.Revision, finish.Prev = "complete", 10, row.Hash
	finish.Hash = finish.hash()
	completion, _ := json.Marshal(finish)
	want := len(claim) + len(completion) + 2*journalRowOverhead
	if cloudAppendBytes(row) != want || cloudAppendFits(cloudMaxBytes-want+1, row) || !cloudAppendFits(cloudMaxBytes-want, row) {
		t.Fatal("claim did not reserve larger finish payload and revision digit")
	}
	row.SQL = strings.Repeat("x", cloudMaxPayload-len(claim)+len(row.SQL))
	if cloudAppendFits(0, row) {
		t.Fatal("near-limit claim accepted an oversized completion")
	}
}
