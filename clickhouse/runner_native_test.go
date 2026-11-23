// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package clickhouse_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	goch "github.com/ClickHouse/clickhouse-go/v2"
	migrate "github.com/go-gen-ecosystem/go-migrate"
	native "github.com/go-gen-ecosystem/go-migrate/clickhouse"
)

func nativeRunnerClient(t *testing.T, f nativeDDLFixture, database string, node int, wrap ...func(net.Conn) net.Conn) *sql.DB {
	t.Helper()
	db := goch.OpenDB(&goch.Options{Protocol: goch.Native, Addr: []string{f.addresses[node]}, Auth: goch.Auth{Database: database, Username: f.user, Password: f.password}, DialTimeout: 5 * time.Second,
		DialContext: func(ctx context.Context, address string) (net.Conn, error) {
			if !nativeLoopbackAddress(address) {
				return nil, errors.New("fixture refuses non-loopback destination")
			}
			conn, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "tcp", address)
			if err == nil && len(wrap) == 1 {
				conn = wrap[0](conn)
			}
			return conn, err
		},
	})
	db.SetMaxOpenConns(2)
	db.SetMaxIdleConns(2)
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error("close owned native runner client failed")
		}
	})
	return db
}

func nativeRunner(t *testing.T, f nativeDDLFixture, database, table string, node int) *native.Runner {
	t.Helper()
	return nativeRunnerWithClient(t, f, database, table, nativeRunnerClient(t, f, database, node))
}

func nativeRunnerWithClient(t *testing.T, f nativeDDLFixture, database, table string, db *sql.DB) *native.Runner {
	t.Helper()
	path := "/gomigrate/" + f.cluster + "/" + database + "/history"
	t.Logf("owned KeeperMap path=%s; database=%s; owner=%s; cleanup=drop owned database on both nodes", path, database, t.Name())
	migrations := fstest.MapFS{
		"001_table.up.sql":   {Data: []byte(fmt.Sprintf("CREATE TABLE `%s` ON CLUSTER `%s` (id UInt64) ENGINE = MergeTree ORDER BY id", table, f.cluster))},
		"001_table.down.sql": {Data: []byte(fmt.Sprintf("DROP TABLE `%s` ON CLUSTER `%s`", table, f.cluster))},
	}
	runner, err := native.NewRunner(db, database, f.cluster, path, migrations)
	if err != nil {
		t.Fatal("construct public native runner failed")
	}
	return runner
}

// This fixture intercepts only the first post-dispatch evidence response on one
// uncompressed native client. It never affects the shared server or its peers.
type nativeEvidenceGate struct {
	mu      sync.Mutex
	ctx     context.Context
	tail    []byte
	blocked bool
	hit     chan struct{}
}

type nativeEvidenceConn struct {
	net.Conn
	gate *nativeEvidenceGate
}

func (c *nativeEvidenceConn) Write(data []byte) (int, error) {
	n, err := c.Conn.Write(data)
	c.gate.mu.Lock()
	defer c.gate.mu.Unlock()
	if c.gate.ctx != nil && !c.gate.blocked {
		c.gate.tail = append(c.gate.tail, data[:n]...)
		if bytes.Contains(c.gate.tail, []byte("system.distributed_ddl_queue")) {
			c.gate.blocked = true
			close(c.gate.hit)
		}
		if len(c.gate.tail) > 128 {
			c.gate.tail = append([]byte(nil), c.gate.tail[len(c.gate.tail)-128:]...)
		}
	}
	return n, err
}

func (c *nativeEvidenceConn) Read(data []byte) (int, error) {
	c.gate.mu.Lock()
	blocked, ctx := c.gate.blocked, c.gate.ctx
	c.gate.mu.Unlock()
	if blocked {
		<-ctx.Done()
		return 0, ctx.Err()
	}
	return c.Conn.Read(data)
}

func TestNativeClickHouseRunnerResumeInterruptedEvidence(t *testing.T) {
	f := nativeDDLClients(t)
	database := nativeDDLDatabase(t, f)
	table := "interrupted_" + nativeDDLToken(t)
	gate := &nativeEvidenceGate{hit: make(chan struct{})}
	db := nativeRunnerClient(t, f, database, 0, func(conn net.Conn) net.Conn {
		return &nativeEvidenceConn{Conn: conn, gate: gate}
	})
	runner := nativeRunnerWithClient(t, f, database, table, db)
	nativeRunnerInitialize(t, runner, f, database)
	plan, err := runner.Plan(t.Context(), migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	gate.mu.Lock()
	gate.ctx = ctx
	gate.mu.Unlock()
	result := make(chan error, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, err := runner.Execute(ctx, migrate.Up, plan.ID)
		result <- err
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("interrupted native client did not terminate after cancellation")
		}
	})
	select {
	case <-gate.hit:
	case <-done:
		t.Fatal("native execution ended before the post-dispatch evidence response")
	case <-ctx.Done():
		t.Fatal("post-dispatch evidence response was not observed before deadline")
	}
	var entry string
	if err := f.nodes[0].QueryRowContext(ctx, "SELECT any(entry) FROM system.distributed_ddl_queue WHERE cluster = ? AND query LIKE ? HAVING uniqExact(entry) = 1", f.cluster, "%"+table+"%").Scan(&entry); err != nil {
		t.Fatal("interrupted execution did not establish one exact queued task")
	}
	topology, err := native.SnapshotCluster(ctx, f.nodes[0], f.cluster)
	if err != nil {
		t.Fatal("freeze independent evidence topology failed")
	}
	awaitNativeDDL(t, f.nodes[0], topology, entry, native.Complete)
	nativeRunnerTableCount(t, f, database, table, 1)
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, migrate.ErrDirty) {
			t.Fatal("interrupted evidence did not preserve an unresolved durable claim")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("interrupted execution did not return after cancellation")
	}
	reopened := nativeRunner(t, f, database, table, 1)
	if err := reopened.Resume(t.Context()); err != nil {
		t.Fatal("positive exact retained evidence could not reconcile the interrupted claim")
	}
	if claim, err := reopened.InspectClaim(t.Context()); err != nil || claim != nil {
		t.Fatal("successful reconciliation left an outstanding durable claim")
	}
	next, err := reopened.Plan(t.Context(), migrate.Up)
	if err != nil || next.Version != "" {
		t.Fatal("reconciled successful migration was not recorded in history")
	}
	var entries uint64
	if err := f.nodes[0].QueryRowContext(t.Context(), "SELECT uniqExact(entry) FROM system.distributed_ddl_queue WHERE cluster = ? AND query LIKE ?", f.cluster, "%"+table+"%").Scan(&entries); err != nil || entries != 1 {
		t.Fatal("reconciliation submitted another distributed task")
	}
}

func nativeRunnerTableCount(t *testing.T, f nativeDDLFixture, database, table string, want uint64) {
	t.Helper()
	for i, db := range f.nodes {
		var count uint64
		if err := db.QueryRowContext(t.Context(), "SELECT count() FROM system.tables WHERE database = ? AND name = ?", database, table).Scan(&count); err != nil || count != want {
			t.Fatalf("owned native application table count differs: node=%d want=%d", i+1, want)
		}
	}
}

func nativeRunnerInitialize(t *testing.T, runner *native.Runner, f nativeDDLFixture, database string) {
	t.Helper()
	if err := runner.Initialize(t.Context()); err != nil {
		for i, db := range f.nodes {
			for _, query := range []string{
				"SELECT name,engine,engine_full,primary_key FROM system.tables WHERE database = ? ORDER BY name",
				"SELECT table,name,type,default_kind,default_expression,position FROM system.columns WHERE database = ? ORDER BY table,position",
			} {
				rows, readErr := db.QueryContext(t.Context(), query, database)
				if readErr != nil {
					t.Logf("owned initialization metadata read failed node=%d", i+1)
					continue
				}
				columns, columnsErr := rows.Columns()
				if columnsErr != nil {
					_ = rows.Close()
					continue
				}
				count := 0
				for rows.Next() {
					values := make([]any, len(columns))
					pointers := make([]any, len(columns))
					for j := range values {
						pointers[j] = &values[j]
					}
					if scanErr := rows.Scan(pointers...); scanErr != nil {
						t.Logf("owned initialization metadata scan failed node=%d", i+1)
						break
					}
					count++
					encoded, _ := json.Marshal(values)
					t.Logf("owned initialization metadata node=%d columns=%v values=%s", i+1, columns, encoded)
				}
				if readErr := errors.Join(rows.Err(), rows.Close()); readErr != nil {
					t.Logf("owned initialization metadata stream failed node=%d", i+1)
				}
				t.Logf("owned initialization metadata node=%d columns=%v count=%d", i+1, columns, count)
			}
		}
		t.Fatalf("initialize public native runner failed: %v", err)
	}
}

func TestNativeClickHouseRunnerLifecycle(t *testing.T) {
	f := nativeDDLClients(t)
	database := nativeDDLDatabase(t, f)
	table := "runner_" + nativeDDLToken(t)
	a := nativeRunner(t, f, database, table, 0)
	b := nativeRunner(t, f, database, table, 1)
	if _, err := a.Plan(t.Context(), migrate.Up); !errors.Is(err, migrate.ErrApprovalTarget) {
		t.Fatal("uninitialized read-only prediction did not reject missing identity")
	}
	for _, db := range f.nodes {
		var count uint64
		if err := db.QueryRowContext(t.Context(), "SELECT count() FROM system.tables WHERE database = ?", database).Scan(&count); err != nil || count != 0 {
			t.Fatal("read-only prediction created tables")
		}
	}
	for _, runner := range []*native.Runner{a, b, a} {
		nativeRunnerInitialize(t, runner, f, database)
	}
	plan, err := a.Plan(t.Context(), migrate.Up)
	if err != nil || plan.ID == "" || plan.Version == "" || plan.SQL == "" || plan.Checksum == "" || plan.Direction != migrate.Up {
		t.Fatal("native prediction did not expose a complete approved migration")
	}
	other, err := b.Plan(t.Context(), migrate.Up)
	if err != nil || other.ID != plan.ID {
		t.Fatal("same logical target has different approval IDs across ingress endpoints")
	}
	nativeRunnerTableCount(t, f, database, table, 0)
	start := make(chan struct{})
	results := make(chan error, 2)
	var wg sync.WaitGroup
	for _, runner := range []*native.Runner{a, b} {
		wg.Go(func() {
			<-start
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			_, err := runner.Execute(ctx, migrate.Up, plan.ID)
			results <- err
		})
	}
	close(start)
	wg.Wait()
	close(results)
	successes := 0
	for err := range results {
		if err == nil {
			successes++
		} else if !errors.Is(err, migrate.ErrPlanChanged) && !errors.Is(err, migrate.ErrLockTimeout) && !errors.Is(err, migrate.ErrDirty) && !errors.Is(err, native.ErrJournalConflict) {
			t.Fatalf("concurrent native executor returned unexpected classification: %v", err)
		}
	}
	if successes != 1 {
		t.Fatal("concurrent endpoints did not produce exactly one successful migration")
	}
	nativeRunnerTableCount(t, f, database, table, 1)
	if _, err := b.Execute(t.Context(), migrate.Up, plan.ID); !errors.Is(err, migrate.ErrPlanChanged) {
		t.Fatal("stale approved apply was accepted")
	}
	status, err := b.Status(t.Context())
	if err != nil || status.Current != plan.Version || status.Dirty || status.Pending != 0 || len(status.Migrations) != 1 || status.Migrations[0].State != migrate.StateApplied {
		t.Fatal("public native status did not read back applied clean history")
	}
	reopened := nativeRunner(t, f, database, table, 1)
	next, err := reopened.Plan(t.Context(), migrate.Up)
	if err != nil || next.Version != "" || next.SQL != "" {
		t.Fatal("reopened runner lost applied migration history")
	}
	down, err := reopened.Plan(t.Context(), migrate.Down)
	if err != nil || down.Version != plan.Version || down.SQL == "" {
		t.Fatal("native history did not predict the paired rollback")
	}
	if _, err := reopened.Execute(t.Context(), migrate.Down, down.ID); err != nil {
		t.Fatal("approved native rollback failed")
	}
	nativeRunnerTableCount(t, f, database, table, 0)
	if _, err := a.Execute(t.Context(), migrate.Down, down.ID); !errors.Is(err, migrate.ErrPlanChanged) {
		t.Fatal("stale approved rollback was accepted")
	}
	next, err = a.Plan(t.Context(), migrate.Up)
	if err != nil || next.Version != plan.Version || next.ID == plan.ID {
		t.Fatal("rollback did not restore pending migration with a new approval identity")
	}
	if claim, err := a.InspectClaim(t.Context()); err != nil || claim != nil {
		t.Fatal("completed rollback left an active claim before owned target replacement")
	}
	var originalUUID, replacementUUID string
	if err := f.nodes[1].QueryRowContext(t.Context(), "SELECT toString(uuid) FROM system.databases WHERE name = ?", database).Scan(&originalUUID); err != nil {
		t.Fatal("read owned remote database identity failed")
	}
	t.Logf("replacing exclusively owned database=%s node=2 original_uuid=%s after completed rollback; cleanup retains exact owned name", database, originalUUID)
	if _, err := f.nodes[1].ExecContext(t.Context(), "DROP DATABASE `"+database+"` SYNC"); err != nil {
		t.Fatal("drop exclusively owned remote database for replacement failed")
	}
	if _, err := f.nodes[1].ExecContext(t.Context(), "CREATE DATABASE `"+database+"` ENGINE = Atomic"); err != nil {
		t.Fatal("recreate exclusively owned remote database failed")
	}
	if err := f.nodes[1].QueryRowContext(t.Context(), "SELECT toString(uuid) FROM system.databases WHERE name = ?", database).Scan(&replacementUUID); err != nil || replacementUUID == originalUUID {
		t.Fatal("owned remote database replacement did not change physical identity")
	}
	nativeRunnerInitialize(t, a, f, database)
	if _, err := a.Execute(t.Context(), migrate.Up, next.ID); !errors.Is(err, migrate.ErrPlanChanged) {
		t.Fatal("approval survived replacement of one physical target database")
	}
	nativeRunnerTableCount(t, f, database, table, 0)
	replacementPlan, err := b.Plan(t.Context(), migrate.Up)
	if err != nil || replacementPlan.ID == next.ID || replacementPlan.Version != next.Version {
		t.Fatal("new target identity did not produce a distinct pending approval")
	}
}

func TestNativeClickHouseRunnerRejectsOtherTarget(t *testing.T) {
	f := nativeDDLClients(t)
	table := "scoped_" + nativeDDLToken(t)
	databaseA, databaseB := nativeDDLDatabase(t, f), nativeDDLDatabase(t, f)
	a, b := nativeRunner(t, f, databaseA, table, 0), nativeRunner(t, f, databaseB, table, 1)
	nativeRunnerInitialize(t, a, f, databaseA)
	nativeRunnerInitialize(t, b, f, databaseB)
	pa, err := a.Plan(t.Context(), migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	pb, err := b.Plan(t.Context(), migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Execute(t.Context(), migrate.Up, pa.ID); !errors.Is(err, migrate.ErrPlanChanged) {
		t.Fatal("approval for another database authorized apply")
	}
	nativeRunnerTableCount(t, f, databaseB, table, 0)
	unchanged, err := b.Plan(t.Context(), migrate.Up)
	if err != nil || unchanged.ID != pb.ID {
		t.Fatal("rejected other-target approval changed the destination journal")
	}
	for _, runner := range []*native.Runner{a, b} {
		plan, err := runner.Plan(t.Context(), migrate.Up)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := runner.Execute(t.Context(), migrate.Up, plan.ID); err != nil {
			t.Fatal("independently approved target apply failed")
		}
	}
	down, err := a.Plan(t.Context(), migrate.Down)
	if err != nil {
		t.Fatal(err)
	}
	before, err := b.Plan(t.Context(), migrate.Down)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.Execute(t.Context(), migrate.Down, down.ID); !errors.Is(err, migrate.ErrPlanChanged) {
		t.Fatal("approval for another equally applied database authorized rollback")
	}
	nativeRunnerTableCount(t, f, databaseB, table, 1)
	still, err := b.Plan(t.Context(), migrate.Down)
	if err != nil || still.Version != down.Version || still.SQL == "" || still.ID != before.ID {
		t.Fatal("rejected other-target rollback changed history")
	}
}

func TestNativeClickHouseRunnerPartialFailureStaysDirty(t *testing.T) {
	f := nativeDDLClients(t)
	database := nativeDDLDatabase(t, f)
	table := "partial_" + nativeDDLToken(t)
	if _, err := f.nodes[1].ExecContext(t.Context(), fmt.Sprintf("CREATE TABLE `%s`.`%s` (id String) ENGINE = MergeTree ORDER BY id", database, table)); err != nil {
		t.Fatal("seed owned conflicting table failed")
	}
	runner := nativeRunner(t, f, database, table, 0)
	nativeRunnerInitialize(t, runner, f, database)
	plan, err := runner.Plan(t.Context(), migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if _, err := runner.Execute(ctx, migrate.Up, plan.ID); !errors.Is(err, migrate.ErrDirty) {
		t.Fatal("actual partial DDL failure did not retain a dirty claim")
	}
	for i, db := range f.nodes {
		var kind string
		if err := db.QueryRowContext(t.Context(), "SELECT type FROM system.columns WHERE database = ? AND table = ? AND name = 'id'", database, table).Scan(&kind); err != nil || kind != []string{"UInt64", "String"}[i] {
			t.Fatal("partial DDL did not preserve asymmetric application state")
		}
	}
	countEntries := func() uint64 {
		var count uint64
		if err := f.nodes[0].QueryRowContext(t.Context(), "SELECT uniqExact(entry) FROM system.distributed_ddl_queue WHERE cluster = ? AND query LIKE ?", f.cluster, "%"+table+"%").Scan(&count); err != nil {
			t.Fatal("read exact failed migration queue entries failed")
		}
		return count
	}
	if countEntries() != 1 {
		t.Fatal("failed migration did not retain exactly one distributed task")
	}
	claim, err := runner.InspectClaim(t.Context())
	if err != nil || claim == nil || claim.Token == "" || claim.Version != plan.Version || claim.Direction != migrate.Up.String() || claim.DDL.State != native.Failed {
		t.Fatal("partial failure inspection did not identify the durable failed claim")
	}
	successes, failures := 0, 0
	for _, host := range claim.DDL.Hosts {
		if host.ExceptionCode == nil {
			continue
		}
		if *host.ExceptionCode == 0 {
			successes++
		} else {
			failures++
		}
	}
	if successes != 1 || failures != 1 {
		t.Fatal("partial claim inspection did not retain one successful and one failed target")
	}
	status, err := runner.Status(t.Context())
	if err != nil || !status.Dirty || status.Current != "" || len(status.Migrations) != 1 || status.Migrations[0].Version != plan.Version || status.Migrations[0].State != migrate.StateFailed {
		t.Fatal("public native status did not expose the failed durable migration")
	}
	reopened := nativeRunner(t, f, database, table, 1)
	otherClaim, err := reopened.InspectClaim(t.Context())
	if err != nil || otherClaim == nil || otherClaim.Token != claim.Token || otherClaim.DDL.Entry != claim.DDL.Entry {
		t.Fatal("opposite endpoint did not observe the same durable claim token and entry")
	}
	if _, err := reopened.Execute(t.Context(), migrate.Up, plan.ID); !errors.Is(err, migrate.ErrDirty) {
		t.Fatal("dirty migration was blindly replayed")
	}
	if err := reopened.Resume(t.Context()); !errors.Is(err, migrate.ErrDirty) {
		t.Fatal("failed all-target evidence was reconciled as success")
	}
	if countEntries() != 1 {
		t.Fatal("dirty rejection or resume submitted another distributed task")
	}
}
