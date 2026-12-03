// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cratedb_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/cratedb"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

type crateRunnerFixture struct {
	crateNativeSchema
	catalog *cratedb.Catalog
}

func newCrateRunnerFixture(t *testing.T) crateRunnerFixture {
	t.Helper()
	return crateRunnerFixture{newCrateNativeSchema(t, "gomigrate_control"), crateNativeCatalog(t, "events", "id INTEGER PRIMARY KEY, title TEXT")}
}

func (f crateRunnerFixture) runner(t *testing.T, db *sql.DB, catalog *cratedb.Catalog) *cratedb.Runner {
	t.Helper()
	r, err := cratedb.NewRunner(db, f.name, catalog)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func (f crateRunnerFixture) inspect(t *testing.T, ctx context.Context, want cratedb.ObservationState) cratedb.TableEvidence {
	t.Helper()
	e, err := cratedb.InspectTable(ctx, f.db, f.name, "events")
	if err != nil || e.State != want || e.ClusterID == "" || e.Schema != f.name || e.Table != "events" {
		t.Fatalf("independent physical table observation=%+v err=%v", e, err)
	}
	return e
}

type crateRunnerApplied struct {
	Version, Table, Checksum, Marker string
	Object                           struct {
		StorageID           cratedb.StoragePartitionID `json:"storage_id"`
		Fingerprint, Marker string
	}
}

type crateRunnerPending struct {
	Token     string                     `json:"token"`
	PlanID    string                     `json:"plan_id"`
	SQL       string                     `json:"sql"`
	ControlID cratedb.StoragePartitionID `json:"control_id"`
}

type crateRunnerJournal struct {
	SeqNo, PrimaryTerm, Revision int64
	Target, Incarnation          string
	ControlID                    cratedb.StoragePartitionID
	Raw                          []byte
	Payload                      struct {
		Format    int
		Applied   []crateRunnerApplied
		Pending   *crateRunnerPending
		LastToken string `json:"last_token"`
	}
}

func (f crateRunnerFixture) journal(t *testing.T, ctx context.Context) crateRunnerJournal {
	t.Helper()
	var j crateRunnerJournal
	if err := f.db.QueryRowContext(ctx, "SELECT _seq_no,_primary_term,revision,payload,target,incarnation FROM "+f.table("gomigrate_control")+" WHERE slot=1").Scan(&j.SeqNo, &j.PrimaryTerm, &j.Revision, &j.Raw, &j.Target, &j.Incarnation); err != nil {
		t.Fatalf("independent real coordinator read: %v", err)
	}
	incarnation, err := hex.DecodeString(j.Incarnation)
	if j.SeqNo < 0 || j.PrimaryTerm < 1 || len(j.Target) != 64 || err != nil || len(incarnation) != 32 || hex.EncodeToString(incarnation) != j.Incarnation || json.Unmarshal(j.Raw, &j.Payload) != nil || j.Payload.Format != 1 {
		t.Fatal("invalid independently observed native coordinator")
	}
	var minimum, maximum string
	if err := f.db.QueryRowContext(ctx, "SELECT min(partition_uuid),max(partition_uuid) FROM sys.shards WHERE schema_name=$1 AND table_name='gomigrate_control' AND primary", f.name).Scan(&minimum, &maximum); err != nil || minimum == "" || minimum != maximum {
		t.Fatal("coordinator does not have one independently observed storage incarnation")
	}
	j.ControlID = cratedb.StoragePartitionID(minimum)
	if j.Payload.Pending != nil && j.Payload.Pending.ControlID != j.ControlID {
		t.Fatal("durable pending claim is not bound to its actual coordinator storage incarnation")
	}
	return j
}

func crateSameJournal(a, b crateRunnerJournal) bool {
	return a.SeqNo == b.SeqNo && a.PrimaryTerm == b.PrimaryTerm && a.Revision == b.Revision && a.Target == b.Target && a.Incarnation == b.Incarnation && a.ControlID == b.ControlID && string(a.Raw) == string(b.Raw)
}

func (f crateRunnerFixture) history(t *testing.T, ctx context.Context, revision int64, applied int, e cratedb.TableEvidence) crateRunnerJournal {
	t.Helper()
	j := f.journal(t, ctx)
	if j.Revision != revision || len(j.Payload.Applied) != applied || j.Payload.Pending != nil {
		t.Fatalf("real journal revision=%d applied=%d pending=%t", j.Revision, len(j.Payload.Applied), j.Payload.Pending != nil)
	}
	if applied == 1 {
		row := j.Payload.Applied[0]
		if row.Version != "1" || row.Table != "events" || row.Checksum != f.catalog.Migrations()[0].Checksum || row.Marker != e.PrimaryKeyConstraint || row.Object.StorageID != e.StorageID || row.Object.Fingerprint != e.Fingerprint || row.Object.Marker != row.Marker {
			t.Fatal("published history differs from source checksum and independent physical installation")
		}
	}
	return j
}

// Every operation reaches the real pgx connection. Only the exact emitted
// application DDL is counted, with optional reply loss after the server ACK.
type crateRunnerDDLFault struct {
	statement              string
	loseReply              bool
	attempts, acknowledged atomic.Int32
	claim                  *crateRunnerClaimBarrier
}

// Hold both real sessions immediately before their first claim CAS so the
// database must arbitrate the same expected document version.
type crateRunnerClaimBarrier struct {
	query    string
	ready    chan struct{}
	mu       sync.Mutex
	versions [][2]int64
	results  []int64
	errors   []error
}

func (b *crateRunnerClaimBarrier) exec(ctx context.Context, conn *crateRunnerStdlibConn, query string, args []driver.NamedValue) (driver.Result, error) {
	seq, seqOK := args[2].Value.(int64)
	term, termOK := args[3].Value.(int64)
	if !seqOK || !termOK {
		return nil, errors.New("claim CAS did not bind integer sequence and term")
	}
	b.mu.Lock()
	b.versions = append(b.versions, [2]int64{seq, term})
	if len(b.versions) == 2 {
		close(b.ready)
	}
	b.mu.Unlock()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-b.ready:
	}
	result, err := conn.ExecContext(ctx, query, args)
	var affected int64
	if err == nil {
		affected, err = result.RowsAffected()
	}
	b.mu.Lock()
	b.results = append(b.results, affected)
	b.errors = append(b.errors, err)
	b.mu.Unlock()
	return result, err
}

type crateRunnerConnector struct {
	driver.Connector
	fault *crateRunnerDDLFault
}

type crateRunnerStdlibConn = stdlib.Conn
type crateRunnerConn struct {
	*crateRunnerStdlibConn
	fault *crateRunnerDDLFault
}

func (c crateRunnerConnector) Connect(ctx context.Context) (driver.Conn, error) {
	raw, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &crateRunnerConn{raw.(*stdlib.Conn), c.fault}, nil
}

func (c *crateRunnerConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if b := c.fault.claim; b != nil && query == b.query && len(args) == 4 && args[0].Value == int64(1) {
		return b.exec(ctx, c.crateRunnerStdlibConn, query, args)
	}
	if query != c.fault.statement {
		return c.crateRunnerStdlibConn.ExecContext(ctx, query, args)
	}
	c.fault.attempts.Add(1)
	result, err := c.crateRunnerStdlibConn.ExecContext(ctx, query, args)
	if err != nil {
		return result, err
	}
	c.fault.acknowledged.Add(1)
	if c.fault.loseReply {
		return nil, io.ErrUnexpectedEOF
	}
	return result, nil
}

func crateRunnerConfig(t *testing.T, db *sql.DB) *pgx.ConnConfig {
	t.Helper()
	conn, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var cfg *pgx.ConnConfig
	err = conn.Raw(func(raw any) error { cfg = raw.(*stdlib.Conn).Conn().Config().Copy(); return nil })
	closeErr := conn.Close()
	if err != nil || closeErr != nil || cfg == nil {
		t.Fatal("copy verified loopback pgx configuration")
	}
	return cfg
}

func crateRunnerPool(t *testing.T, db *sql.DB, fault *crateRunnerDDLFault) *sql.DB {
	t.Helper()
	cfg := crateRunnerConfig(t, db)
	pool := sql.OpenDB(crateRunnerConnector{stdlib.GetConnector(*cfg), fault})
	pool.SetMaxOpenConns(1)
	pool.SetMaxIdleConns(1)
	t.Cleanup(func() {
		if err := pool.Close(); err != nil {
			t.Error("close owned real pgx recording pool")
		}
	})
	return pool
}

func crateRunnerSessionAddress(t *testing.T, db *sql.DB) string {
	t.Helper()
	conn, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var address string
	err = conn.Raw(func(raw any) error {
		client, ok := raw.(interface{ Conn() *pgx.Conn })
		if !ok {
			return errors.New("real pgx session required")
		}
		address = client.Conn().PgConn().Conn().LocalAddr().String()
		return nil
	})
	closeErr := conn.Close()
	if err != nil || closeErr != nil || address == "" {
		t.Fatal("inspect real pgx socket identity")
	}
	return address
}

func TestCrateNativeRunnerLifecycleAndApproval(t *testing.T) {
	f, other := newCrateRunnerFixture(t), newCrateRunnerFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	r := f.runner(t, f.db, f.catalog)
	cross := other.runner(t, other.db, other.catalog)
	if _, err := r.Plan(ctx, migrate.Up); !errors.Is(err, cratedb.ErrControlState) {
		t.Fatalf("pre-bootstrap plan outcome: %v", err)
	}
	var controls int
	if err := f.db.QueryRowContext(ctx, "SELECT count(*) FROM information_schema.tables WHERE table_schema=$1 AND table_name='gomigrate_control'", f.name).Scan(&controls); err != nil || controls != 0 {
		t.Fatal("read-only pre-bootstrap plan provisioned control state")
	}
	f.inspect(t, ctx, cratedb.Absent)
	if err := r.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	if err := cross.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	before := f.history(t, ctx, 0, 0, cratedb.TableEvidence{})
	beforeOther := other.history(t, ctx, 0, 0, cratedb.TableEvidence{})
	up, err := r.Plan(ctx, migrate.Up)
	if err != nil || up.Version != "1" || len(up.ID) != 64 || len(up.Marker) != 47 || !strings.Contains(up.SQL, `CONSTRAINT "`+up.Marker+`" PRIMARY KEY`) || !strings.Contains(up.SQL, f.table("events")) {
		t.Fatalf("approved native SQL=%+v err=%v", up, err)
	}
	again, err := r.Plan(ctx, migrate.Up)
	if err != nil || again != up || !crateSameJournal(before, f.journal(t, ctx)) {
		t.Fatal("planning changed actual journal or approval")
	}
	f.inspect(t, ctx, cratedb.Absent)
	if _, err := r.Execute(ctx, migrate.Up, ""); !errors.Is(err, migrate.ErrPlanChanged) {
		t.Fatal("unapproved native execution accepted")
	}
	if _, err := cross.Execute(ctx, migrate.Up, up.ID); !errors.Is(err, migrate.ErrPlanChanged) || !crateSameJournal(beforeOther, other.journal(t, ctx)) {
		t.Fatalf("approval crossed private physical schemas: %v", err)
	}
	other.inspect(t, ctx, cratedb.Absent)
	got, err := r.Execute(ctx, migrate.Up, up.ID)
	if err != nil || got != up {
		t.Fatalf("approved CREATE: %+v %v", got, err)
	}
	installed := f.inspect(t, ctx, cratedb.Present)
	if installed.StorageID == "" || installed.PrimaryKeyConstraint != up.Marker {
		t.Fatal("CREATE lost storage incarnation or reviewed marker")
	}
	f.history(t, ctx, 2, 1, installed)
	if _, err := f.db.ExecContext(ctx, "INSERT INTO "+f.table("events")+" (id,title) VALUES (7,'native runner data')"); err != nil {
		t.Fatal(err)
	}
	var title string
	if err := f.db.QueryRowContext(ctx, "SELECT title FROM "+f.table("events")+" WHERE id=7").Scan(&title); err != nil || title != "native runner data" {
		t.Fatal("real native row did not survive by primary key")
	}
	if observed := f.inspect(t, ctx, cratedb.Present); observed.StorageID != installed.StorageID || observed.Fingerprint != installed.Fingerprint {
		t.Fatal("data write changed physical definition identity")
	}
	if err := r.Validate(ctx); err != nil {
		t.Fatal(err)
	}
	status, err := r.Status(ctx)
	if err != nil || status.Current != "1" || status.Dirty || len(status.Migrations) != 1 || status.Migrations[0].Checksum != up.Checksum || !status.Migrations[0].NoTx {
		t.Fatalf("actual clean native status=%+v err=%v", status, err)
	}
	if _, err := r.Execute(ctx, migrate.Up, up.ID); !errors.Is(err, migrate.ErrPlanChanged) {
		t.Fatal("stale CREATE approval reused")
	}
	clean := f.journal(t, ctx)
	noop, err := r.Plan(ctx, migrate.Up)
	if err != nil || noop.Version != "" {
		t.Fatal("missing bound native no-op")
	}
	if _, err := r.Execute(ctx, migrate.Up, noop.ID); err != nil || !crateSameJournal(clean, f.journal(t, ctx)) {
		t.Fatal("approved no-op republished actual journal")
	}
	down, err := r.Plan(ctx, migrate.Down)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Execute(ctx, migrate.Down, down.ID); err != nil {
		t.Fatalf("DROP original installed incarnation: %v", err)
	}
	f.inspect(t, ctx, cratedb.Absent)
	f.history(t, ctx, 4, 0, cratedb.TableEvidence{})
	if err := r.Validate(ctx); err != nil {
		t.Fatal(err)
	}
	status, err = r.Status(ctx)
	if err != nil || status.Current != "" || status.Dirty {
		t.Fatalf("rolled-back status=%+v err=%v", status, err)
	}
	fresh, err := r.Plan(ctx, migrate.Up)
	if err != nil || fresh.ID == up.ID {
		t.Fatal("native approval suffered CREATE/DROP ABA")
	}
}

func TestCrateNativeRunnerConcurrentPhysicalSessions(t *testing.T) {
	f := newCrateRunnerFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	direct := f.runner(t, f.db, f.catalog)
	if err := direct.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	plan, err := direct.Plan(ctx, migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	barrier := &crateRunnerClaimBarrier{query: "UPDATE " + f.table("gomigrate_control") + " SET revision=$1,payload=$2 WHERE slot=1 AND _seq_no=$3 AND _primary_term=$4", ready: make(chan struct{})}
	fault := &crateRunnerDDLFault{statement: plan.SQL, claim: barrier}
	poolA, poolB := crateRunnerPool(t, f.db, fault), crateRunnerPool(t, f.db, fault)
	addressA, addressB := crateRunnerSessionAddress(t, poolA), crateRunnerSessionAddress(t, poolB)
	if addressA == addressB {
		t.Fatal("concurrent operators did not use distinct physical pgx sessions")
	}
	a, b := f.runner(t, poolA, f.catalog), f.runner(t, poolB, f.catalog)
	start, results := make(chan struct{}), make(chan error, 2)
	for _, operator := range []*cratedb.Runner{a, b} {
		go func(r *cratedb.Runner) {
			<-start
			_, err := r.Execute(ctx, migrate.Up, plan.ID)
			results <- err
		}(operator)
	}
	close(start)
	winners := 0
	for range 2 {
		err := <-results
		if err == nil {
			winners++
		} else if !errors.Is(err, migrate.ErrPlanChanged) && !errors.Is(err, migrate.ErrDirty) {
			t.Fatalf("concurrent real operator outcome: %v", err)
		}
	}
	if winners != 1 || fault.attempts.Load() != 1 || fault.acknowledged.Load() != 1 {
		t.Fatalf("winners=%d physical dispatches=%d acknowledged=%d", winners, fault.attempts.Load(), fault.acknowledged.Load())
	}
	if len(barrier.versions) != 2 || barrier.versions[0] != barrier.versions[1] || len(barrier.results) != 2 || barrier.errors[0] != nil || barrier.errors[1] != nil || barrier.results[0]+barrier.results[1] != 1 || barrier.results[0] < 0 || barrier.results[1] < 0 {
		t.Fatalf("actual competing claim CAS versions=%v affected=%v errors=%v", barrier.versions, barrier.results, barrier.errors)
	}
	installed := f.inspect(t, ctx, cratedb.Present)
	f.history(t, ctx, 2, 1, installed)
	if err := direct.Validate(ctx); err != nil {
		t.Fatal(err)
	}
	t.Logf("project=go-migrate owner=%s real pgx sessions=%s,%s; one CAS winner and one physical DDL dispatch", t.Name(), addressA, addressB)
}

func TestCrateNativeRunnerRefusesCopiedMarkerIncarnation(t *testing.T) {
	f := newCrateRunnerFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	r := f.runner(t, f.db, f.catalog)
	if err := r.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	up, err := r.Plan(ctx, migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Execute(ctx, migrate.Up, up.ID); err != nil {
		t.Fatal(err)
	}
	original := f.inspect(t, ctx, cratedb.Present)
	down, err := r.Plan(ctx, migrate.Down)
	if err != nil {
		t.Fatal(err)
	}
	before := f.history(t, ctx, 2, 1, original)
	for _, statement := range []string{down.SQL, up.SQL, "INSERT INTO " + f.table("events") + " (id,title) VALUES (99,'replacement incarnation')"} {
		if _, err := f.db.ExecContext(ctx, statement); err != nil {
			t.Fatalf("explicit owned replacement setup: %v", err)
		}
	}
	replacement := f.inspect(t, ctx, cratedb.Present)
	if replacement.StorageID == original.StorageID || replacement.Fingerprint == original.Fingerprint || replacement.DefinitionFingerprint != original.DefinitionFingerprint || replacement.PrimaryKeyConstraint != original.PrimaryKeyConstraint {
		t.Fatal("same DDL and copied marker did not yield distinct storage incarnation")
	}
	if _, err := r.Plan(ctx, migrate.Down); !errors.Is(err, cratedb.ErrEvidence) {
		t.Fatalf("replacement allowed DROP preview: %v", err)
	}
	fault := &crateRunnerDDLFault{statement: down.SQL}
	guarded := f.runner(t, crateRunnerPool(t, f.db, fault), f.catalog)
	if _, err := guarded.Execute(ctx, migrate.Down, down.ID); !errors.Is(err, cratedb.ErrEvidence) {
		t.Fatalf("stale DROP did not refuse replaced incarnation: %v", err)
	}
	if err := r.Validate(ctx); !errors.Is(err, cratedb.ErrEvidence) {
		t.Fatalf("validation certified copied marker on replacement: %v", err)
	}
	if fault.attempts.Load() != 0 || !crateSameJournal(before, f.journal(t, ctx)) || f.inspect(t, ctx, cratedb.Present).StorageID != replacement.StorageID {
		t.Fatal("refused DROP dispatched or mutated actual table/history")
	}
	var title string
	if err := f.db.QueryRowContext(ctx, "SELECT title FROM "+f.table("events")+" WHERE id=99").Scan(&title); err != nil || title != "replacement incarnation" {
		t.Fatal("refused DROP lost replacement data")
	}
}

func TestCrateNativeRunnerRefusesCopiedCoordinatorIncarnation(t *testing.T) {
	f := newCrateRunnerFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	r := f.runner(t, f.db, f.catalog)
	if err := r.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	plan, err := r.Plan(ctx, migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	original := f.history(t, ctx, 0, 0, cratedb.TableEvidence{})
	var create string
	if err := f.db.QueryRowContext(ctx, "SHOW CREATE TABLE "+f.table("gomigrate_control")).Scan(&create); err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{"DROP TABLE " + f.table("gomigrate_control"), create} {
		if _, err := f.db.ExecContext(ctx, statement); err != nil {
			t.Fatalf("explicit owned identical coordinator replacement: %v", err)
		}
	}
	if _, err := f.db.ExecContext(ctx, "INSERT INTO "+f.table("gomigrate_control")+" (slot,target,incarnation,revision,payload) VALUES (1,$1,$2,$3,$4)", original.Target, original.Incarnation, original.Revision, string(original.Raw)); err != nil {
		t.Fatal(err)
	}
	copied := f.journal(t, ctx)
	if copied.ControlID == original.ControlID || copied.Incarnation != original.Incarnation || copied.Target != original.Target || string(copied.Raw) != string(original.Raw) {
		t.Fatal("identical coordinator DDL and copied row did not preserve contents on distinct storage")
	}
	fault := &crateRunnerDDLFault{statement: plan.SQL}
	guarded := f.runner(t, crateRunnerPool(t, f.db, fault), f.catalog)
	if _, err := guarded.Execute(ctx, migrate.Up, plan.ID); !errors.Is(err, cratedb.ErrControlState) {
		t.Fatalf("copied coordinator accepted prior approval: %v", err)
	}
	if fault.attempts.Load() != 0 || !crateSameJournal(copied, f.journal(t, ctx)) {
		t.Fatal("copied coordinator rejection dispatched application DDL or changed coordinator")
	}
	f.inspect(t, ctx, cratedb.Absent)
}

func TestCrateNativeRunnerRefusesCoordinatorDurabilityDrift(t *testing.T) {
	f := newCrateRunnerFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	r := f.runner(t, f.db, f.catalog)
	if err := r.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	plan, err := r.Plan(ctx, migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	before := f.history(t, ctx, 0, 0, cratedb.TableEvidence{})
	if _, err := f.db.ExecContext(ctx, "ALTER TABLE "+f.table("gomigrate_control")+` SET ("translog.durability"='ASYNC')`); err != nil {
		t.Fatalf("explicit owned coordinator durability drift: %v", err)
	}
	fault := &crateRunnerDDLFault{statement: plan.SQL}
	guarded := f.runner(t, crateRunnerPool(t, f.db, fault), f.catalog)
	if _, err := guarded.Execute(ctx, migrate.Up, plan.ID); !errors.Is(err, cratedb.ErrControlState) && !errors.Is(err, cratedb.ErrEvidence) {
		t.Fatalf("coordinator durability drift accepted approved execution: %v", err)
	}
	if fault.attempts.Load() != 0 || !crateSameJournal(before, f.journal(t, ctx)) {
		t.Fatal("durability drift rejection dispatched application DDL or changed coordinator")
	}
	f.inspect(t, ctx, cratedb.Absent)
}

func TestCrateNativeRunnerSourceFreeLostReplyRecovery(t *testing.T) {
	f := newCrateRunnerFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	direct := f.runner(t, f.db, f.catalog)
	if err := direct.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	var installed cratedb.TableEvidence
	var previousToken string
	for i, dir := range []migrate.Direction{migrate.Up, migrate.Down} {
		plan, err := direct.Plan(ctx, dir)
		if err != nil {
			t.Fatal(err)
		}
		fault := &crateRunnerDDLFault{statement: plan.SQL, loseReply: true}
		writerPool, readerPool := crateRunnerPool(t, f.db, fault), crateRunnerPool(t, f.db, fault)
		if crateRunnerSessionAddress(t, writerPool) == crateRunnerSessionAddress(t, readerPool) {
			t.Fatal("lost-reply recovery reused the dispatch session")
		}
		writer := f.runner(t, writerPool, f.catalog)
		recovery := f.runner(t, readerPool, nil)
		if _, err := writer.Execute(ctx, dir, plan.ID); !errors.Is(err, migrate.ErrDirty) || !errors.Is(err, migrate.ErrCommitOutcomeUnknown) {
			t.Fatalf("lost acknowledged %s DDL: %v", dir, err)
		}
		physical := cratedb.Absent
		if dir == migrate.Up {
			physical = cratedb.Present
		}
		observed := f.inspect(t, ctx, physical)
		if dir == migrate.Up {
			installed = observed
			if _, err := f.db.ExecContext(ctx, "INSERT INTO "+f.table("events")+" (id,title) VALUES (7,'lost acknowledgement data')"); err != nil {
				t.Fatal(err)
			}
		}
		pending := f.journal(t, ctx)
		if pending.Revision != int64(i*2+1) || pending.Payload.Pending == nil || pending.Payload.Pending.SQL != plan.SQL || pending.Payload.Pending.PlanID != plan.ID {
			t.Fatal("actual accepted DDL did not leave the exact durable pending claim")
		}
		claim, err := recovery.InspectClaim(ctx)
		if err != nil || claim == nil || !claim.Observed || !claim.CanResume || claim.Exists != (dir == migrate.Up) || claim.PlanID != plan.ID || claim.SQL != plan.SQL || claim.Marker != plan.Marker || len(claim.Token) != 32 || claim.ObservedStorageID != observed.StorageID {
			t.Fatalf("source-free physical claim=%+v err=%v", claim, err)
		}
		if dir == migrate.Down && claim.BeforeStorageID != installed.StorageID {
			t.Fatal("DROP claim lost original physical incarnation")
		}
		if _, err := writer.Execute(ctx, dir, plan.ID); !errors.Is(err, migrate.ErrDirty) || !crateSameJournal(pending, f.journal(t, ctx)) {
			t.Fatalf("pending claim permitted repeated application dispatch: %v", err)
		}
		wrong := "0" + claim.Token[1:]
		if claim.Token[0] == '0' {
			wrong = "1" + claim.Token[1:]
		}
		if err := recovery.Resume(ctx, wrong); !errors.Is(err, migrate.ErrPlanChanged) || !crateSameJournal(pending, f.journal(t, ctx)) {
			t.Fatal("wrong recovery token changed actual pending intent")
		}
		if previousToken != "" {
			if err := recovery.Resume(ctx, previousToken); !errors.Is(err, migrate.ErrPlanChanged) || !crateSameJournal(pending, f.journal(t, ctx)) {
				t.Fatal("old terminal receipt changed newer pending intent")
			}
		}
		if err := recovery.Resume(ctx, claim.Token); err != nil {
			t.Fatalf("source-free %s recovery: %v", dir, err)
		}
		wantApplied := 0
		if dir == migrate.Up {
			wantApplied = 1
		}
		published := f.history(t, ctx, int64(i*2+2), wantApplied, observed)
		if published.Payload.LastToken != claim.Token {
			t.Fatal("published receipt lost exact recovered token")
		}
		if err := recovery.Resume(ctx, claim.Token); err != nil || !crateSameJournal(published, f.journal(t, ctx)) {
			t.Fatal("idempotent source-free receipt republished actual journal")
		}
		remaining, err := recovery.InspectClaim(ctx)
		if err != nil || remaining != nil {
			t.Fatalf("recovered claim remains=%+v err=%v", remaining, err)
		}
		if fault.attempts.Load() != 1 || fault.acknowledged.Load() != 1 {
			t.Fatalf("%s DDL replay attempts=%d acknowledged=%d", dir, fault.attempts.Load(), fault.acknowledged.Load())
		}
		if dir == migrate.Up {
			var title string
			if err := f.db.QueryRowContext(ctx, "SELECT title FROM "+f.table("events")+" WHERE id=7").Scan(&title); err != nil || title != "lost acknowledgement data" {
				t.Fatal("source-free recovery changed acknowledged application data")
			}
		}
		if err := direct.Validate(ctx); err != nil {
			t.Fatal(err)
		}
		status, err := direct.Status(ctx)
		if err != nil || status.Dirty || (status.Current == "1") != (dir == migrate.Up) {
			t.Fatalf("reconciled native status=%+v err=%v", status, err)
		}
		t.Logf("project=go-migrate owner=%s direction=%s acknowledged DDL dispatches=1; source-free same token resumed twice with one history publication", t.Name(), dir)
		previousToken = claim.Token
	}
}
