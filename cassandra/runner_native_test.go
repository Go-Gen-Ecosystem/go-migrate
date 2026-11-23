// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cassandra_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	gocql "github.com/apache/cassandra-gocql-driver/v2"
	migrate "github.com/go-gen-ecosystem/go-migrate"
	native "github.com/go-gen-ecosystem/go-migrate/cassandra"
)

const runnerCQLTable = "RunnerEvents"

type runnerCQLFixture struct {
	addresses []string
	nodes     []*gocql.Session
	ids       [2]gocql.UUID
}

func runnerCQLSetup(t *testing.T) runnerCQLFixture {
	t.Helper()
	addresses, err := localCQLAddresses(os.Getenv("GOMIGRATE_TEST_CASSANDRA_HOSTS"), os.Getenv("GOMIGRATE_TEST_CASSANDRA_DISPOSABLE"))
	if err != nil {
		t.Fatal(err)
	}
	if addresses == nil {
		t.Skip("owned two-node Cassandra fixture not configured")
	}
	f := runnerCQLFixture{addresses: addresses, nodes: []*gocql.Session{nativeCQLSession(t, addresses[0], ""), nativeCQLSession(t, addresses[1], "")}}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	for i, node := range f.nodes {
		f.ids[i], _, err = nativeCQLIdentity(ctx, node)
		if err != nil || f.ids[i] == (gocql.UUID{}) {
			t.Fatal("owned CQL node identity unavailable")
		}
	}
	if f.ids[0] == f.ids[1] {
		t.Fatal("runner fixture must contain two physical nodes")
	}
	return f
}

func runnerCQLCatalog(t *testing.T) *native.Catalog {
	t.Helper()
	catalog, err := native.ParseCatalog(fstest.MapFS{
		"001_events.up.cql":   {Data: []byte(`CREATE TABLE "RunnerEvents" ("Tenant" uuid, "Bucket" int, "EventTime" timestamp, "Sequence" bigint, "Payload" text, PRIMARY KEY (("Tenant", "Bucket"), "EventTime", "Sequence"))`)},
		"001_events.down.cql": {Data: []byte(`DROP TABLE "RunnerEvents"`)},
	})
	if err != nil {
		t.Fatal(err)
	}
	return catalog
}

func (f runnerCQLFixture) keyspace(t *testing.T) string {
	t.Helper()
	return f.keyspaceRF(t, 2)
}

func (f runnerCQLFixture) keyspaceRF(t *testing.T, replicas int) string {
	t.Helper()
	if replicas != 1 && replicas != 2 {
		t.Fatal("owned two-node keyspace requires RF1 or RF2")
	}
	var entropy [16]byte
	if _, err := rand.Read(entropy[:]); err != nil {
		t.Fatal(err)
	}
	owner := hex.EncodeToString(entropy[:])
	keyspace := "gm_cql_runner_" + owner
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	for _, node := range f.nodes {
		var name string
		if err := node.Query("SELECT keyspace_name FROM system_schema.keyspaces WHERE keyspace_name = ?", keyspace).ScanContext(ctx, &name); !errors.Is(err, gocql.ErrNotFound) {
			t.Fatal("random runner namespace is not proven absent")
		}
	}
	t.Logf("project=go-migrate owner=%s run=%s resources=keyspace:%s RF%d/NTS, fixture_owner/gomigrate_history/%s; nodes=%v; cleanup=verified exact owned keyspace after clients close", t.Name(), owner, keyspace, replicas, runnerCQLTable, f.ids)
	created := false
	var ownerID gocql.UUID
	t.Cleanup(func() {
		cleanupNativeCQL(t, f.nodes, f.ids, keyspace, owner, "fixture_owner", runnerCQLTable, created, ownerID, "gomigrate_history")
	})
	if err := f.nodes[0].Query(`CREATE KEYSPACE "` + keyspace + `" WITH replication={'class':'NetworkTopologyStrategy','datacenter1':` + strconv.Itoa(replicas) + `} AND durable_writes=true`).ExecContext(ctx); err != nil {
		t.Fatal(err)
	}
	created = true
	if err := f.nodes[0].Query(`CREATE TABLE "` + keyspace + `"."fixture_owner" (id int PRIMARY KEY) WITH comment='` + owner + `'`).ExecContext(ctx); err != nil {
		t.Fatal(err)
	}
	if err := waitNativeCQL(ctx, func(attempt context.Context) error {
		for _, node := range f.nodes {
			var id gocql.UUID
			var comment string
			if err := node.Query("SELECT id,comment FROM system_schema.tables WHERE keyspace_name=? AND table_name='fixture_owner'", keyspace).ScanContext(attempt, &id, &comment); err != nil {
				return err
			}
			if comment != owner || id == (gocql.UUID{}) || ownerID != (gocql.UUID{}) && ownerID != id {
				return errors.New("runner keyspace ownership differs across nodes")
			}
			ownerID = id
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return keyspace
}

func runnerCQLSession(t *testing.T, f runnerCQLFixture, keyspace string, routes *nativeCQLRoutes) *gocql.Session {
	t.Helper()
	hosts := make([]string, 0, len(f.addresses))
	port := 0
	for _, address := range f.addresses {
		host, text, err := net.SplitHostPort(address)
		if err != nil {
			t.Fatal(err)
		}
		n, err := strconv.Atoi(text)
		if err != nil || port != 0 && port != n {
			t.Fatal("cluster fixture requires a shared native port")
		}
		port = n
		hosts = append(hosts, host)
	}
	if routes == nil {
		routes = nativeCQLNewRoutes(f.addresses)
	}
	cfg := gocql.NewCluster(hosts...)
	cfg.Port, cfg.Keyspace, cfg.NumConns, cfg.ProtoVersion = port, keyspace, 1, 4
	cfg.Timeout, cfg.ConnectTimeout, cfg.MaxWaitSchemaAgreement = 10*time.Second, 5*time.Second, 15*time.Second
	cfg.Consistency = gocql.Quorum
	cfg.RetryPolicy = &gocql.SimpleRetryPolicy{NumRetries: 0}
	cfg.Metadata.CacheMode = gocql.Disabled
	cfg.Dialer = routes
	cfg.HostFilter = gocql.HostFilterFunc(func(h *gocql.HostInfo) bool {
		return slices.Contains(f.addresses, net.JoinHostPort(h.ConnectAddress().String(), strconv.Itoa(h.Port())))
	})
	s, err := cfg.CreateSession()
	if err != nil {
		t.Fatalf("open actual cluster-aware runner session failed: %v", err)
	}
	t.Cleanup(s.Close)
	return s
}

type runnerCQLSchemas struct{ Local, Peer [2]gocql.UUID }

func (s runnerCQLSchemas) ready() bool {
	return s.Local[0] != (gocql.UUID{}) && s.Local[0] == s.Local[1] && s.Local[0] == s.Peer[0] && s.Local[0] == s.Peer[1]
}

func (f runnerCQLFixture) schemas(ctx context.Context) (runnerCQLSchemas, error) {
	var sample runnerCQLSchemas
	for i, node := range f.nodes {
		if err := node.Query("SELECT schema_version FROM system.local WHERE key='local'").ScanContext(ctx, &sample.Local[i]); err != nil {
			return sample, err
		}
		var peerID gocql.UUID
		if err := node.Query("SELECT host_id,schema_version FROM system.peers_v2").ScanContext(ctx, &peerID, &sample.Peer[i]); err != nil {
			return sample, err
		}
		if peerID != f.ids[1-i] {
			return sample, errors.New("independent peer identity changed")
		}
	}
	return sample, nil
}

func (f runnerCQLFixture) inspectReady(t *testing.T, ctx context.Context, journal *native.Journal) *native.ClaimStatus {
	t.Helper()
	before, err := f.schemas(ctx)
	if err != nil {
		t.Fatal("read independent pre-inspection schemas failed")
	}
	claim, inspectionErr := journal.InspectClaim(ctx)
	after, err := f.schemas(ctx)
	if err != nil {
		t.Fatal("read independent post-inspection schemas failed")
	}
	t.Logf("first read-only inspection schema snapshots: before local=%v peer=%v; after local=%v peer=%v; topologyRefused=%t", before.Local, before.Peer, after.Local, after.Peer, errors.Is(inspectionErr, native.ErrTopology))
	if inspectionErr == nil {
		return claim
	}
	if !errors.Is(inspectionErr, native.ErrTopology) || (before.ready() && after.ready()) {
		t.Fatalf("fresh source-free claim inspection failed without observed schema disagreement: %v", inspectionErr)
	}
	// Losing the DDL response bypasses the driver's normal agreement wait.
	// Retry only the operator's read after observing actual gossip convergence.
	if err := waitNativeCQL(ctx, func(attempt context.Context) error {
		sample, err := f.schemas(attempt)
		if err != nil {
			return err
		}
		if !sample.ready() {
			return errors.New("peer schema gossip has not converged")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	claim, err = journal.InspectClaim(ctx)
	if err != nil {
		t.Fatalf("source-free inspection failed after observed schema convergence: %v", err)
	}
	t.Log("operator retried read-only inspection after independently observed peer schema convergence; no application DDL was retried")
	return claim
}

func runnerCQLOpen(t *testing.T, s *gocql.Session, keyspace string, catalog *native.Catalog) *native.Runner {
	t.Helper()
	runner, err := native.NewRunner(s, keyspace, catalog)
	if err != nil {
		t.Fatal(err)
	}
	return runner
}

func runnerCQLPlan(t *testing.T, r *native.Runner, dir migrate.Direction) native.Plan {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	plan, err := r.Plan(ctx, dir)
	if err != nil {
		t.Fatalf("native CQL prediction failed: %v", err)
	}
	return plan
}

func runnerCQLExecute(t *testing.T, r *native.Runner, plan native.Plan) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	done, err := r.Execute(ctx, plan.Direction, plan.ID)
	if err != nil || done.Version != plan.Version || done.CQL != plan.CQL {
		t.Fatalf("approved native CQL execution failed: %v", err)
	}
}

func (f runnerCQLFixture) table(t *testing.T, keyspace string, want bool) gocql.UUID {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
	defer cancel()
	var actual gocql.UUID
	expected := map[string]nativeCQLColumn{"Tenant": {Kind: "partition_key", Position: 0, Type: "uuid", Order: "none"}, "Bucket": {Kind: "partition_key", Position: 1, Type: "int", Order: "none"}, "EventTime": {Kind: "clustering", Position: 0, Type: "timestamp", Order: "asc"}, "Sequence": {Kind: "clustering", Position: 1, Type: "bigint", Order: "asc"}, "Payload": {Kind: "regular", Position: -1, Type: "text", Order: "none"}}
	if err := waitNativeCQL(ctx, func(attempt context.Context) error {
		var schemas [2]gocql.UUID
		for i, node := range f.nodes {
			host, schema, err := nativeCQLIdentity(attempt, node)
			if err != nil || host != f.ids[i] {
				return errors.New("independent CQL node identity changed")
			}
			schemas[i] = schema
			id, columns, err := nativeCQLTable(attempt, node, keyspace, runnerCQLTable)
			if !want {
				if !errors.Is(err, gocql.ErrNotFound) {
					return errors.New("application table still present or unreadable")
				}
				if err := runnerCQLRuntimeTable(attempt, node, keyspace, ""); err != nil {
					return err
				}
				continue
			}
			if err != nil {
				return err
			}
			if id == (gocql.UUID{}) || actual != (gocql.UUID{}) && id != actual || !reflect.DeepEqual(columns, expected) {
				return errors.New("actual table UUID/shape differs across physical nodes")
			}
			actual = id
			if err := runnerCQLRuntimeTable(attempt, node, keyspace, actual.String()); err != nil {
				return err
			}
		}
		if schemas[0] != schemas[1] {
			return errors.New("physical nodes disagree on schema version")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return actual
}

func runnerCQLRuntimeTable(ctx context.Context, node *gocql.Session, keyspace, id string) error {
	row := make(map[string]any)
	err := node.Query(`DESCRIBE TABLE "`+keyspace+`"."RunnerEvents" WITH INTERNALS`).MapScanContext(ctx, row)
	if id == "" {
		var missing *gocql.RequestErrInvalid
		if !errors.As(err, &missing) || missing.Message() != "Table 'RunnerEvents' not found in keyspace '"+keyspace+"'" {
			return errors.New("runtime table absence is not independently proved")
		}
		return nil
	}
	statement, ok := row["create_statement"].(string)
	if err != nil || row["keyspace_name"] != keyspace || row["name"] != `"`+runnerCQLTable+`"` || row["type"] != "table" || !ok || !strings.Contains(statement, id) {
		return errors.New("runtime descriptor differs from raw table identity")
	}
	return nil
}

func TestCassandraRunnerNativeLifecycleAndApprovalTarget(t *testing.T) {
	f := runnerCQLSetup(t)
	a, b := f.keyspace(t), f.keyspace(t)
	catalog := runnerCQLCatalog(t)
	r := runnerCQLOpen(t, runnerCQLSession(t, f, a, nil), a, catalog)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	if _, err := r.Plan(ctx, migrate.Up); !errors.Is(err, migrate.ErrApprovalTarget) {
		t.Fatal("read-only uninitialized Plan did not reject unavailable approval target")
	}
	for _, node := range f.nodes {
		var name string
		if err := node.Query("SELECT table_name FROM system_schema.tables WHERE keyspace_name=? AND table_name='gomigrate_history'", a).ScanContext(ctx, &name); !errors.Is(err, gocql.ErrNotFound) {
			t.Fatal("Plan bootstrapped native journal")
		}
	}
	if err := r.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	first := runnerCQLPlan(t, r, migrate.Up)
	if err := r.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	if again := runnerCQLPlan(t, r, migrate.Up); again.ID != first.ID {
		t.Fatal("idempotent Initialize changed approval")
	}
	if first.Version != "1" || len(first.ID) != 64 || !strings.Contains(first.CQL, `"`+a+`"."RunnerEvents"`) || !strings.Contains(first.CQL, " WITH ID = ") {
		t.Fatal("native plan lacks qualified exact CQL and explicit table identity")
	}
	f.table(t, a, false)
	for _, invalid := range []string{"", "invalid"} {
		if _, err := r.Execute(ctx, migrate.Up, invalid); !errors.Is(err, migrate.ErrPlanChanged) {
			t.Fatal("missing or malformed expected approval lost plan-changed classification")
		}
	}
	other := runnerCQLOpen(t, runnerCQLSession(t, f, b, nil), b, catalog)
	if err := other.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := other.Execute(ctx, migrate.Up, first.ID); !errors.Is(err, migrate.ErrPlanChanged) {
		t.Fatal("cross-keyspace approval accepted")
	}
	f.table(t, b, false)
	runnerCQLExecute(t, r, first)
	id := f.table(t, a, true)
	if !strings.HasSuffix(first.CQL, id.String()) {
		t.Fatal("actual UUID differs from exact approved CREATE WITH ID")
	}
	tenant, err := gocql.ParseUUID("11111111-1111-4111-8111-111111111111")
	if err != nil {
		t.Fatal(err)
	}
	eventTime := time.Unix(1700000000, 0).UTC()
	if err := f.nodes[0].Query(`INSERT INTO "`+a+`"."RunnerEvents" ("Tenant","Bucket","EventTime","Sequence","Payload") VALUES (?,?,?,?,?)`, tenant, 7, eventTime, int64(1), "owned-native-fixture").Consistency(gocql.All).ExecContext(ctx); err != nil {
		t.Fatal("approved application table is not usable for a real ALL write")
	}
	readRow := `SELECT "Payload" FROM "` + a + `"."RunnerEvents" WHERE "Tenant"=? AND "Bucket"=? AND "EventTime"=? AND "Sequence"=?`
	var payload string
	if err := f.nodes[1].Query(readRow, tenant, 7, eventTime, int64(1)).Consistency(gocql.All).ScanContext(ctx, &payload); err != nil || payload != "owned-native-fixture" {
		t.Fatal("approved application table is not usable for a cross-node ALL read")
	}
	if claim, err := r.InspectClaim(ctx); err != nil || claim != nil {
		t.Fatal("successful native migration retained claim")
	}
	if status, err := r.Status(ctx); err != nil || status.Current != "1" || status.Dirty || status.Pending != 0 {
		t.Fatal("public native Status lost applied clean history")
	}
	if empty := runnerCQLPlan(t, r, migrate.Up); empty.Version != "" || empty.CQL != "" {
		t.Fatal("completed version remains pending")
	}
	if _, err := r.Execute(ctx, migrate.Up, first.ID); !errors.Is(err, migrate.ErrPlanChanged) {
		t.Fatal("stale Up approval was accepted")
	}
	reopened := runnerCQLOpen(t, runnerCQLSession(t, f, a, nil), a, catalog)
	down := runnerCQLPlan(t, reopened, migrate.Down)
	if down.Version != "1" || down.CQL != `DROP TABLE "`+a+`"."RunnerEvents"` {
		t.Fatal("reopened durable history lost exact Down")
	}
	runnerCQLExecute(t, reopened, down)
	f.table(t, a, false)
	var invalid *gocql.RequestErrInvalid
	if err := f.nodes[1].Query(readRow, tenant, 7, eventTime, int64(1)).Consistency(gocql.All).ScanContext(ctx, &payload); !errors.As(err, &invalid) {
		t.Fatal("Down did not make the actual application table unusable")
	}
	if status, err := reopened.Status(ctx); err != nil || status.Current != "" || status.Dirty || status.Pending != 1 {
		t.Fatal("public native Status lost rolled-back pending history")
	}
	if _, err := reopened.Execute(ctx, migrate.Down, down.ID); !errors.Is(err, migrate.ErrPlanChanged) || !errors.Is(err, migrate.ErrNotEnoughApplied) {
		t.Fatal("stale Down approval lost plan-changed or insufficient-history cause")
	}
	if fresh := runnerCQLPlan(t, reopened, migrate.Up); fresh.ID == first.ID || fresh.Version != "1" {
		t.Fatal("rollback failed to bind changed history revision")
	}
}

func TestCassandraRunnerNativeSingleReplicaStillChecksBothNodes(t *testing.T) {
	f := runnerCQLSetup(t)
	keyspace := f.keyspaceRF(t, 1)
	r := runnerCQLOpen(t, runnerCQLSession(t, f, keyspace, nil), keyspace, runnerCQLCatalog(t))
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	if err := r.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	up := runnerCQLPlan(t, r, migrate.Up)
	runnerCQLExecute(t, r, up)
	id := f.table(t, keyspace, true)
	if !strings.HasSuffix(up.CQL, id.String()) {
		t.Fatal("RF1 migration failed exact all-node table identity proof")
	}
	down := runnerCQLPlan(t, r, migrate.Down)
	runnerCQLExecute(t, r, down)
	f.table(t, keyspace, false)
}

func TestCassandraRunnerNativeConcurrentClaims(t *testing.T) {
	f := runnerCQLSetup(t)
	keyspace := f.keyspace(t)
	catalog := runnerCQLCatalog(t)
	a := runnerCQLOpen(t, runnerCQLSession(t, f, keyspace, nil), keyspace, catalog)
	b := runnerCQLOpen(t, runnerCQLSession(t, f, keyspace, nil), keyspace, catalog)
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	initialStart := make(chan struct{})
	initialResults := make(chan error, 2)
	var initialWorkers sync.WaitGroup
	initialWorkers.Add(2)
	for _, r := range []*native.Runner{a, b} {
		go func() { defer initialWorkers.Done(); <-initialStart; initialResults <- r.Initialize(ctx) }()
	}
	t.Cleanup(func() {
		cancel()
		done := make(chan struct{})
		go func() { initialWorkers.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("concurrent native initializers did not terminate")
		}
	})
	close(initialStart)
	initialized := 0
	for range 2 {
		select {
		case err := <-initialResults:
			if err == nil {
				initialized++
			}
		case <-ctx.Done():
			t.Fatal("concurrent native initializers did not return")
		}
	}
	if initialized == 0 {
		t.Fatal("neither concurrent initializer established healthy control state")
	}
	plan := runnerCQLPlan(t, a, migrate.Up)
	if other := runnerCQLPlan(t, b, migrate.Up); other.ID != plan.ID {
		t.Fatal("same cluster independent clients produced different approvals")
	}
	var controlID gocql.UUID
	var identity, payload string
	for _, node := range f.nodes {
		id, _, err := nativeCQLTable(ctx, node, keyspace, "gomigrate_history")
		if err != nil || id == (gocql.UUID{}) || controlID != (gocql.UUID{}) && id != controlID {
			t.Fatal("concurrent initializers produced different control UUIDs")
		}
		controlID = id
		var foundIdentity, foundPayload string
		var revision int64
		if err := node.Query(`SELECT identity,revision,payload FROM "`+keyspace+`"."gomigrate_history" WHERE slot='state'`).Consistency(gocql.All).ScanContext(ctx, &foundIdentity, &revision, &foundPayload); err != nil || revision != 0 || identity != "" && (foundIdentity != identity || foundPayload != payload) {
			t.Fatal("concurrent initializers did not converge on one genesis singleton")
		}
		identity, payload = foundIdentity, foundPayload
	}
	t.Logf("concurrent initializers successful=%d; independent control UUID=%s revision=0 on both nodes", initialized, controlID)
	start := make(chan struct{})
	results := make(chan error, 2)
	var workers sync.WaitGroup
	workers.Add(2)
	for _, r := range []*native.Runner{a, b} {
		go func() { defer workers.Done(); <-start; _, err := r.Execute(ctx, migrate.Up, plan.ID); results <- err }()
	}
	t.Cleanup(func() {
		cancel()
		done := make(chan struct{})
		go func() { workers.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("native concurrent executors did not terminate before cleanup")
		}
	})
	close(start)
	successes := 0
	outcomes := make([]error, 0, 2)
	for range 2 {
		select {
		case err := <-results:
			outcomes = append(outcomes, err)
		case <-ctx.Done():
			t.Fatal("concurrent native executors did not terminate")
		}
	}
	for _, err := range outcomes {
		if err == nil {
			successes++
		} else if !errors.Is(err, migrate.ErrDirty) && !errors.Is(err, migrate.ErrPlanChanged) {
			t.Fatalf("concurrent claim returned unexpected outcome: %v", err)
		}
	}
	if successes != 1 {
		t.Fatal("LWT race did not produce exactly one applied migration")
	}
	f.table(t, keyspace, true)
	if claim, err := a.InspectClaim(ctx); err != nil || claim != nil {
		t.Fatal("winning claim did not finish cleanly")
	}
	if next := runnerCQLPlan(t, b, migrate.Up); next.Version != "" {
		t.Fatal("independent loser did not observe winner history")
	}
}

func TestCassandraRunnerNativeRejectsReplacedTable(t *testing.T) {
	f := runnerCQLSetup(t)
	keyspace := f.keyspace(t)
	catalog := runnerCQLCatalog(t)
	r := runnerCQLOpen(t, runnerCQLSession(t, f, keyspace, nil), keyspace, catalog)
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	if err := r.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	up := runnerCQLPlan(t, r, migrate.Up)
	runnerCQLExecute(t, r, up)
	before := f.table(t, keyspace, true)
	down := runnerCQLPlan(t, r, migrate.Down)
	if err := f.nodes[0].Query(`DROP TABLE "` + keyspace + `"."RunnerEvents"`).ExecContext(ctx); err != nil {
		t.Fatal(err)
	}
	stmt, err := catalog.Statement("1", migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	writer := nativeCQLSession(t, f.addresses[0], keyspace)
	if err := writer.Query(stmt.CQL).ExecContext(ctx); err != nil {
		t.Fatal(err)
	}
	replacement := f.table(t, keyspace, true)
	if before == replacement {
		t.Fatal("replacement fixture failed to change physical table UUID")
	}
	if _, err := r.Execute(ctx, migrate.Down, down.ID); !errors.Is(err, migrate.ErrPlanChanged) {
		t.Fatal("approved DROP accepted replacement table")
	}
	if f.table(t, keyspace, true) != replacement {
		t.Fatal("refused DROP changed replacement table")
	}
}

func TestCassandraRunnerNativeRejectsMissingClientPeer(t *testing.T) {
	f := runnerCQLSetup(t)
	keyspace := f.keyspace(t)
	catalog := runnerCQLCatalog(t)
	routes := nativeCQLNewRoutes(f.addresses)
	s := runnerCQLSession(t, f, keyspace, routes)
	r := runnerCQLOpen(t, s, keyspace, catalog)
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	if err := r.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	plan := runnerCQLPlan(t, r, migrate.Up)
	filtered := runnerCQLOpen(t, nativeCQLSession(t, f.addresses[0], keyspace), keyspace, catalog)
	if _, err := filtered.Plan(ctx, migrate.Up); err == nil {
		t.Fatal("filtered one-node session certified complete real cluster")
	}
	t.Log("blocking only this caller's second-node TCP route; both server processes stay healthy")
	routes.block(f.addresses[1])
	short, stop := context.WithTimeout(t.Context(), 4*time.Second)
	_, err := r.Execute(short, migrate.Up, plan.ID)
	stop()
	if err == nil {
		t.Fatal("frozen approval ignored unavailable peer observation")
	}
	f.table(t, keyspace, false)
	complete := runnerCQLOpen(t, runnerCQLSession(t, f, keyspace, nil), keyspace, catalog)
	if claim, err := complete.InspectClaim(ctx); err != nil || claim != nil {
		t.Fatal("missing client peer route dispatched or retained a claim")
	}
	if fresh := runnerCQLPlan(t, complete, migrate.Up); fresh.ID != plan.ID {
		t.Fatal("missing route rejection mutated durable approval state")
	}
}

func runnerCQLFaultExecute(t *testing.T, ctx context.Context, r *native.Runner, fault *nativeCQLFault, plan native.Plan) {
	t.Helper()
	fault.arm(plan.CQL)
	_, err := r.Execute(ctx, plan.Direction, plan.ID)
	select {
	case <-fault.hit:
	default:
		t.Fatal("actual approved DDL SCHEMA_CHANGE success response was not intercepted")
	}
	if !errors.Is(err, migrate.ErrDirty) || !errors.Is(err, migrate.ErrCommitOutcomeUnknown) || fault.count() != 1 {
		t.Fatal("lost successful DDL response was not one unknown dirty attempt")
	}
}

func TestCassandraRunnerNativeLostDDLResponseResumesWithoutReplay(t *testing.T) {
	f := runnerCQLSetup(t)
	keyspace := f.keyspace(t)
	catalog := runnerCQLCatalog(t)
	fault := &nativeCQLFault{}
	routes := nativeCQLNewRoutes(f.addresses)
	routes.fault = fault
	t.Logf("owned direct CQLv4 response fault owner=%s pid=%d endpoints=%v; no relay/server changes; cleanup=caller sessions close real sockets", t.Name(), os.Getpid(), f.addresses)
	r := runnerCQLOpen(t, runnerCQLSession(t, f, keyspace, routes), keyspace, catalog)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	if err := r.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	var originalID gocql.UUID
	for _, direction := range []migrate.Direction{migrate.Up, migrate.Down} {
		plan := runnerCQLPlan(t, r, direction)
		runnerCQLFaultExecute(t, ctx, r, fault, plan)
		if direction == migrate.Up {
			originalID = f.table(t, keyspace, true)
			if !strings.HasSuffix(plan.CQL, originalID.String()) {
				t.Fatal("created physical UUID differs from exact Go-generated approval")
			}
		} else {
			f.table(t, keyspace, false)
		}
		fault.mu.Lock()
		droppedOn := fault.droppedOn
		fault.mu.Unlock()
		coordinator := ""
		for i, address := range f.addresses {
			if address == droppedOn {
				coordinator = f.ids[i].String()
			}
		}
		if coordinator == "" {
			t.Fatal("lost response came from an unregistered physical coordinator")
		}
		t.Logf("discarded actual successful %s SCHEMA_CHANGE: coordinator=%s endpoint=%s exact application UUID=%s dispatched QUERY count=1", direction, coordinator, droppedOn, originalID)
		// Keep observing both fresh direct routes. The one-shot response fault has
		// already fired, so any replay by recovery would increment the same counter.
		recoveryRoutes := nativeCQLNewRoutes(f.addresses)
		recoveryRoutes.fault = fault
		recoverySession := runnerCQLSession(t, f, keyspace, recoveryRoutes)
		journal, err := native.NewJournal(recoverySession, keyspace)
		if err != nil {
			t.Fatal(err)
		}
		claim := f.inspectReady(t, ctx, journal)
		if claim == nil {
			t.Fatal("fresh source-free journal lost the pending attempt")
		}
		if claim.Token == "" || claim.Table != runnerCQLTable || claim.Direction != direction.String() {
			t.Fatalf("source-free claim fields differ: tokenPresent=%t table=%q direction=%q expectedDirection=%q", claim.Token != "", claim.Table, claim.Direction, direction.String())
		}
		if direction == migrate.Up && claim.ExpectedID != originalID.String() || direction == migrate.Down && claim.BeforeID != originalID.String() {
			t.Fatal("pending claim lost approved physical object UUID")
		}
		fresh := runnerCQLOpen(t, recoverySession, keyspace, catalog)
		if _, err := fresh.Plan(ctx, direction); !errors.Is(err, migrate.ErrDirty) {
			t.Fatal("unresolved schema attempt did not block new plans")
		}
		if err := journal.Resume(ctx); err != nil {
			t.Fatal("fresh source-free journal failed positive schema recovery")
		}
		if claim, err := journal.InspectClaim(ctx); err != nil || claim != nil {
			t.Fatal("successful source-free Resume retained claim")
		}
		if direction == migrate.Up {
			if after := f.table(t, keyspace, true); after != originalID {
				t.Fatal("CREATE recovery replaced the physical object")
			}
			if next := runnerCQLPlan(t, fresh, migrate.Up); next.Version != "" {
				t.Fatal("CREATE recovery did not finish original migration")
			}
		} else {
			f.table(t, keyspace, false)
			if _, err := fresh.Plan(ctx, migrate.Down); !errors.Is(err, migrate.ErrNotEnoughApplied) {
				t.Fatal("DROP recovery left an applied Down candidate")
			}
			if status, err := fresh.Status(ctx); err != nil || status.Dirty || status.Current != "" || status.Pending != 1 {
				t.Fatal("DROP recovery did not restore clean pending history")
			}
		}
		if fault.count() != 1 {
			t.Fatal("source-free recovery replayed approved application DDL")
		}
	}
}
