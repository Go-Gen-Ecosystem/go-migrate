// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package scylladb_test

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	gocql "github.com/apache/cassandra-gocql-driver/v2"
	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/testfixture"
	native "github.com/go-gen-ecosystem/go-migrate/scylladb"
)

const scyllaRunnerTable = "RunnerEvents"

type scyllaRunnerFixture struct {
	addresses []string
	nodes     []*gocql.Session
	ids       [2]gocql.UUID
}

func scyllaRunnerSetup(t *testing.T) scyllaRunnerFixture {
	t.Helper()
	addresses, nodes, ids := scyllaNativeNodes(t)
	return scyllaRunnerFixture{addresses, nodes, ids}
}

func (f scyllaRunnerFixture) keyspace(t *testing.T) string {
	t.Helper()
	keyspace := testfixture.ScyllaKeyspace(t, f.nodes, f.ids, "gm_scy_run_", 2, false, scyllaRunnerTable, "gomigrate_history")
	f.waitSchemas(t, t.Context())
	return keyspace
}

type scyllaRunnerSchemaViews struct{ Local, Peer [2]gocql.UUID }

func (v scyllaRunnerSchemaViews) ready() bool {
	return v.Local[0] != (gocql.UUID{}) && v.Local[0] == v.Local[1] && v.Local[0] == v.Peer[0] && v.Local[0] == v.Peer[1]
}

func (f scyllaRunnerFixture) schemas(ctx context.Context) (scyllaRunnerSchemaViews, error) {
	var views scyllaRunnerSchemaViews
	for i, node := range f.nodes {
		var local gocql.UUID
		if err := node.Query("SELECT host_id,schema_version FROM system.local WHERE key='local'").ScanContext(ctx, &local, &views.Local[i]); err != nil || local != f.ids[i] {
			return views, errors.New("independent Scylla local identity unavailable or changed")
		}
		iter := node.Query("SELECT host_id,schema_version FROM system.peers").IterContext(ctx)
		var peer, version gocql.UUID
		count := 0
		valid := true
		for iter.Scan(&peer, &version) {
			count++
			valid = valid && peer == f.ids[1-i]
			views.Peer[i] = version
		}
		if err := iter.Close(); err != nil || !valid || count != 1 {
			return views, errors.New("independent Scylla peer identity unavailable or changed")
		}
	}
	return views, nil
}

func (f scyllaRunnerFixture) waitSchemas(t *testing.T, ctx context.Context) {
	t.Helper()
	var first, last scyllaRunnerSchemaViews
	observed := false
	err := testfixture.WaitCassandra(ctx, func(attempt context.Context) error {
		var err error
		last, err = f.schemas(attempt)
		if !observed {
			first, observed = last, true
		}
		if err != nil {
			return err
		}
		if !last.ready() {
			return errors.New("both local and peer schema observations have not converged")
		}
		return nil
	})
	if err != nil {
		t.Fatalf("independent schema agreement: first=%v last=%v error=%v", first, last, err)
	}
	if !first.ready() {
		t.Logf("read-only schema agreement converged: first=%v final=%v; no DDL retry", first, last)
	}
}

func scyllaRunnerCatalog(t *testing.T) *native.Catalog {
	t.Helper()
	catalog, err := native.ParseCatalog(fstest.MapFS{
		"1_events.up.cql":   {Data: []byte(`CREATE TABLE "RunnerEvents" ("Tenant" uuid,"Bucket" int,"At" timestamp,execute text,PRIMARY KEY (("Tenant","Bucket"),"At"))`)},
		"1_events.down.cql": {Data: []byte(`DROP TABLE "RunnerEvents"`)},
	})
	if err != nil {
		t.Fatal(err)
	}
	return catalog
}

func (f scyllaRunnerFixture) session(t *testing.T, keyspace string, fault *testfixture.CQLFault) *gocql.Session {
	t.Helper()
	if fault == nil {
		return testfixture.CQLCluster(t, f.addresses, keyspace, nil)
	}
	routes, err := testfixture.NewCQLRoutes(f.addresses, fault)
	if err != nil {
		t.Fatal(err)
	}
	return testfixture.CQLCluster(t, f.addresses, keyspace, routes)
}

func scyllaRunnerOpen(t *testing.T, session *gocql.Session, keyspace string, catalog *native.Catalog) *native.Runner {
	t.Helper()
	runner, err := native.NewRunner(session, keyspace, catalog)
	if err != nil {
		t.Fatal(err)
	}
	return runner
}

func scyllaRunnerPlan(t *testing.T, ctx context.Context, runner *native.Runner, direction migrate.Direction) native.Plan {
	t.Helper()
	plan, err := runner.Plan(ctx, direction)
	if err != nil {
		t.Fatalf("native Scylla prediction: %v", err)
	}
	return plan
}

func scyllaRunnerExecute(t *testing.T, ctx context.Context, runner *native.Runner, plan native.Plan) {
	t.Helper()
	done, err := runner.Execute(ctx, plan.Direction, plan.ID)
	if err != nil || done.ID != plan.ID || done.CQL != plan.CQL || done.Version != plan.Version {
		t.Fatalf("approved native Scylla execution: %v", err)
	}
}

type scyllaRunnerColumn struct {
	Kind, Type, Order string
	Position          int
}

func (f scyllaRunnerFixture) table(t *testing.T, ctx context.Context, keyspace string, want bool) gocql.UUID {
	t.Helper()
	var actual gocql.UUID
	expected := map[string]scyllaRunnerColumn{
		"Tenant":  {Kind: "partition_key", Type: "uuid", Order: "NONE", Position: 0},
		"Bucket":  {Kind: "partition_key", Type: "int", Order: "NONE", Position: 1},
		"At":      {Kind: "clustering", Type: "timestamp", Order: "ASC", Position: 0},
		"execute": {Kind: "regular", Type: "text", Order: "NONE", Position: -1},
	}
	if err := testfixture.WaitCassandra(ctx, func(attempt context.Context) error {
		var schema [2]gocql.UUID
		var observed gocql.UUID
		for i, node := range f.nodes {
			var host, id gocql.UUID
			if err := node.Query("SELECT host_id,schema_version FROM system.local WHERE key='local'").ScanContext(attempt, &host, &schema[i]); err != nil || host != f.ids[i] {
				return errors.New("independent Scylla physical observer changed")
			}
			err := node.Query("SELECT id FROM system_schema.tables WHERE keyspace_name=? AND table_name=?", keyspace, scyllaRunnerTable).ScanContext(attempt, &id)
			if want {
				if err != nil {
					return err
				}
				if id == (gocql.UUID{}) || observed != (gocql.UUID{}) && observed != id {
					return errors.New("table UUID differs across physical members")
				}
				observed = id
				iter := node.Query("SELECT column_name,kind,type,clustering_order,position FROM system_schema.columns WHERE keyspace_name=? AND table_name=?", keyspace, scyllaRunnerTable).IterContext(attempt)
				columns := make(map[string]scyllaRunnerColumn)
				var name string
				var c scyllaRunnerColumn
				for iter.Scan(&name, &c.Kind, &c.Type, &c.Order, &c.Position) {
					columns[name] = c
				}
				if err := iter.Close(); err != nil {
					return err
				}
				if !maps.Equal(columns, expected) {
					return errors.New("real Scylla columns or ordered primary key differ")
				}
			} else if !errors.Is(err, gocql.ErrNotFound) {
				return errors.New("raw application absence not established")
			}
			if err := scyllaRunnerDescriptor(attempt, node, keyspace, id, want); err != nil {
				return err
			}
		}
		if schema[0] == (gocql.UUID{}) || schema[0] != schema[1] {
			return errors.New("physical member schema versions differ")
		}
		views, err := f.schemas(attempt)
		if err != nil {
			return err
		}
		if !views.ready() || views.Local != schema {
			return errors.New("full local/peer schema views differ around independent table evidence")
		}
		actual = observed
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return actual
}

func scyllaRunnerDescriptor(ctx context.Context, node *gocql.Session, keyspace string, id gocql.UUID, want bool) error {
	iter := node.Query(`DESCRIBE TABLE "` + keyspace + `"."RunnerEvents" WITH INTERNALS`).IterContext(ctx)
	var ks, kind, name, cql string
	count := 0
	for iter.Scan(&ks, &kind, &name, &cql) {
		count++
		if !want || ks != keyspace || kind != "table" || name != `"RunnerEvents"` || !strings.Contains(cql, "WITH ID = "+id.String()) {
			_ = iter.Close()
			return errors.New("runtime descriptor differs from raw Scylla table identity")
		}
	}
	err := iter.Close()
	if want {
		if err != nil {
			return err
		}
		if count != 1 {
			return errors.New("runtime table has unexpected dependent objects")
		}
		return nil
	}
	var missing *gocql.RequestErrInvalid
	if count != 0 || !errors.As(err, &missing) || missing.Message() != "Table 'RunnerEvents' not found in keyspace '"+keyspace+"'" {
		return errors.New("runtime table absence is not independently proved")
	}
	return nil
}

type scyllaRunnerState struct {
	Identity, Payload string
	Revision          int64
}

func (f scyllaRunnerFixture) state(t *testing.T, ctx context.Context, keyspace string) scyllaRunnerState {
	t.Helper()
	var result scyllaRunnerState
	for i, node := range f.nodes {
		var found scyllaRunnerState
		if err := node.Query(`SELECT identity,revision,payload FROM "`+keyspace+`"."gomigrate_history" WHERE slot='state'`).Consistency(gocql.All).ScanContext(ctx, &found.Identity, &found.Revision, &found.Payload); err != nil {
			t.Fatal("independent actual journal read: ", err)
		}
		if len(found.Identity) != 32 || found.Revision < 0 || found.Payload == "" || i > 0 && found != result {
			t.Fatal("actual journal singleton differs across physical members")
		}
		result = found
	}
	return result
}

func (f scyllaRunnerFixture) history(t *testing.T, ctx context.Context, keyspace string, applied int, claimed bool) scyllaRunnerState {
	t.Helper()
	state := f.state(t, ctx, keyspace)
	var payload struct {
		Revision int64
		Applied  []struct{ Version, Checksum string }
		Tables   []struct{ Name, ID string }
		Claim    *json.RawMessage
	}
	if json.Unmarshal([]byte(state.Payload), &payload) != nil || payload.Revision != state.Revision || len(payload.Applied) != applied || len(payload.Tables) != applied || (payload.Claim != nil) != claimed {
		t.Fatal("independent journal payload differs from expected history/claim")
	}
	if applied == 1 && (payload.Applied[0].Version != "1" || payload.Tables[0].Name != scyllaRunnerTable) {
		t.Fatal("journal lost actual version or physical table binding")
	}
	return state
}

func TestScyllaRunnerNativeLifecycleAndApprovalTarget(t *testing.T) {
	f := scyllaRunnerSetup(t)
	a, b := f.keyspace(t), f.keyspace(t)
	catalog := scyllaRunnerCatalog(t)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	r := scyllaRunnerOpen(t, f.session(t, a, nil), a, catalog)
	if _, err := r.Plan(ctx, migrate.Up); !errors.Is(err, migrate.ErrApprovalTarget) {
		t.Fatal("uninitialized prediction accepted missing journal")
	}
	for _, node := range f.nodes {
		var table string
		if err := node.Query("SELECT table_name FROM system_schema.tables WHERE keyspace_name=? AND table_name='gomigrate_history'", a).ScanContext(ctx, &table); !errors.Is(err, gocql.ErrNotFound) {
			t.Fatal("read-only Plan initialized the journal")
		}
	}
	if err := r.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	f.waitSchemas(t, ctx)
	first := scyllaRunnerPlan(t, ctx, r, migrate.Up)
	before := f.history(t, ctx, a, 0, false)
	if err := r.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	f.waitSchemas(t, ctx)
	if again := scyllaRunnerPlan(t, ctx, r, migrate.Up); again.ID != first.ID || f.state(t, ctx, a) != before || first.Version != "1" || len(first.ID) != 64 || !strings.Contains(first.CQL, `"`+a+`"."RunnerEvents"`) || !strings.Contains(first.CQL, " WITH ID = ") {
		t.Fatal("bootstrap/preview is not stable and target-qualified")
	}
	for _, invalid := range []string{"", "invalid"} {
		if _, err := r.Execute(ctx, migrate.Up, invalid); !errors.Is(err, migrate.ErrPlanChanged) {
			t.Fatal("missing approval accepted")
		}
	}
	destination := scyllaRunnerOpen(t, f.session(t, b, nil), b, catalog)
	if err := destination.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	f.waitSchemas(t, ctx)
	otherBefore := f.history(t, ctx, b, 0, false)
	if _, err := destination.Execute(ctx, migrate.Up, first.ID); !errors.Is(err, migrate.ErrPlanChanged) || f.state(t, ctx, b) != otherBefore {
		t.Fatal("cross-keyspace approval changed destination")
	}
	f.table(t, ctx, b, false)
	scyllaRunnerExecute(t, ctx, r, first)
	id := f.table(t, ctx, a, true)
	if !strings.HasSuffix(first.CQL, id.String()) {
		t.Fatal("approved UUID is not actual created table UUID")
	}
	f.history(t, ctx, a, 1, false)
	tenant, err := gocql.ParseUUID("11111111-1111-4111-8111-111111111111")
	if err != nil {
		t.Fatal(err)
	}
	at := time.Unix(1700000000, 0).UTC()
	if err := f.nodes[0].Query(`INSERT INTO "`+a+`"."RunnerEvents" ("Tenant","Bucket","At",execute) VALUES (?,?,?,?)`, tenant, 7, at, "owned-scylla-row").Consistency(gocql.All).ExecContext(ctx); err != nil {
		t.Fatal("actual application write: ", err)
	}
	var value string
	if err := f.nodes[1].Query(`SELECT execute FROM "`+a+`"."RunnerEvents" WHERE "Tenant"=? AND "Bucket"=? AND "At"=?`, tenant, 7, at).Consistency(gocql.All).ScanContext(ctx, &value); err != nil || value != "owned-scylla-row" {
		t.Fatal("actual cross-node application read")
	}
	if status, err := r.Status(ctx); err != nil || status.Dirty || status.Current != "1" || status.Pending != 0 {
		t.Fatal("native Status differs from actual history")
	}
	noop := scyllaRunnerPlan(t, ctx, r, migrate.Up)
	before = f.state(t, ctx, a)
	if noop.Version != "" {
		t.Fatal("applied migration remained pending")
	}
	scyllaRunnerExecute(t, ctx, r, noop)
	if f.state(t, ctx, a) != before {
		t.Fatal("approved no-op changed journal")
	}
	if _, err := r.Execute(ctx, migrate.Up, first.ID); !errors.Is(err, migrate.ErrPlanChanged) {
		t.Fatal("stale Up accepted")
	}
	bUp := scyllaRunnerPlan(t, ctx, destination, migrate.Up)
	scyllaRunnerExecute(t, ctx, destination, bUp)
	bID := f.table(t, ctx, b, true)
	otherBefore = f.history(t, ctx, b, 1, false)
	down := scyllaRunnerPlan(t, ctx, r, migrate.Down)
	if _, err := destination.Execute(ctx, migrate.Down, down.ID); !errors.Is(err, migrate.ErrPlanChanged) || f.state(t, ctx, b) != otherBefore || f.table(t, ctx, b, true) != bID {
		t.Fatal("cross-keyspace rollback ignored matching destination history")
	}
	scyllaRunnerExecute(t, ctx, r, down)
	f.table(t, ctx, a, false)
	f.history(t, ctx, a, 0, false)
	if _, err := r.Execute(ctx, migrate.Down, down.ID); !errors.Is(err, migrate.ErrPlanChanged) || !errors.Is(err, migrate.ErrNotEnoughApplied) {
		t.Fatal("stale Down lost reviewed-plan and insufficient-history causes")
	}
	fresh := scyllaRunnerPlan(t, ctx, r, migrate.Up)
	if fresh.ID == first.ID {
		t.Fatal("Up/Down cycle reused old approval")
	}
}

func TestScyllaRunnerNativeRefusesDriftAndReplacement(t *testing.T) {
	for _, change := range []string{"alter", "recreate"} {
		t.Run(change, func(t *testing.T) {
			f := scyllaRunnerSetup(t)
			keyspace := f.keyspace(t)
			catalog := scyllaRunnerCatalog(t)
			ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
			defer cancel()
			r := scyllaRunnerOpen(t, f.session(t, keyspace, nil), keyspace, catalog)
			if err := r.Initialize(ctx); err != nil {
				t.Fatal(err)
			}
			f.waitSchemas(t, ctx)
			up := scyllaRunnerPlan(t, ctx, r, migrate.Up)
			scyllaRunnerExecute(t, ctx, r, up)
			original := f.table(t, ctx, keyspace, true)
			down := scyllaRunnerPlan(t, ctx, r, migrate.Down)
			before := f.history(t, ctx, keyspace, 1, false)
			writer := testfixture.CassandraNode(t, f.addresses[1], keyspace)
			if change == "alter" {
				if err := writer.Query(`ALTER TABLE "RunnerEvents" ADD "Extra" int`).ExecContext(ctx); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := writer.Query(`DROP TABLE "RunnerEvents"`).ExecContext(ctx); err != nil {
					t.Fatal(err)
				}
				statement, err := catalog.Statement("1", migrate.Up)
				if err != nil {
					t.Fatal(err)
				}
				if err := writer.Query(statement.CQL).ExecContext(ctx); err != nil {
					t.Fatal(err)
				}
				if f.table(t, ctx, keyspace, true) == original {
					t.Fatal("replacement did not change actual UUID")
				}
			}
			f.waitSchemas(t, ctx)
			if change == "alter" {
				for _, node := range f.nodes {
					var typ string
					if err := node.Query("SELECT type FROM system_schema.columns WHERE keyspace_name=? AND table_name=? AND column_name='Extra'", keyspace, scyllaRunnerTable).ScanContext(ctx, &typ); err != nil || typ != "int" {
						t.Fatal("independent structural ALTER is not visible on both physical members")
					}
				}
			}
			if _, err := r.Plan(ctx, migrate.Down); !errors.Is(err, migrate.ErrPlanChanged) {
				t.Fatal("prediction certified external schema drift: ", err)
			}
			if _, err := r.Execute(ctx, migrate.Down, down.ID); !errors.Is(err, migrate.ErrPlanChanged) || f.state(t, ctx, keyspace) != before {
				t.Fatal("approved DROP accepted external shape/incarnation change")
			}
			for _, node := range f.nodes {
				var id gocql.UUID
				if err := node.Query("SELECT id FROM system_schema.tables WHERE keyspace_name=? AND table_name=?", keyspace, scyllaRunnerTable).ScanContext(ctx, &id); err != nil || id == (gocql.UUID{}) || change == "alter" && id != original {
					t.Fatal("drift rejection removed or replaced external table")
				}
			}
		})
	}
}

func TestScyllaRunnerNativeConcurrentClaims(t *testing.T) {
	f := scyllaRunnerSetup(t)
	keyspace := f.keyspace(t)
	catalog := scyllaRunnerCatalog(t)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	fault := &testfixture.CQLFault{}
	a := scyllaRunnerOpen(t, f.session(t, keyspace, fault), keyspace, catalog)
	b := scyllaRunnerOpen(t, f.session(t, keyspace, fault), keyspace, catalog)
	if err := a.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	f.waitSchemas(t, ctx)
	plan := scyllaRunnerPlan(t, ctx, a, migrate.Up)
	if other := scyllaRunnerPlan(t, ctx, b, migrate.Up); other.ID != plan.ID {
		t.Fatal("independent clients disagree on exact approval")
	}
	fault.Observe(plan.CQL)
	start := make(chan struct{})
	results := make(chan error, 2)
	var workers sync.WaitGroup
	for _, runner := range []*native.Runner{a, b} {
		workers.Go(func() { <-start; _, err := runner.Execute(ctx, migrate.Up, plan.ID); results <- err })
	}
	t.Cleanup(func() {
		cancel()
		done := make(chan struct{})
		go func() { workers.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("owned concurrent executor did not terminate")
		}
	})
	close(start)
	winners := 0
	for range 2 {
		select {
		case err := <-results:
			switch {
			case err == nil:
				winners++
			case errors.Is(err, migrate.ErrPlanChanged), errors.Is(err, migrate.ErrDirty):
			default:
				t.Fatalf("concurrent executor returned unexpected error: %v", err)
			}
		case <-ctx.Done():
			t.Fatal("concurrent executors exceeded deadline")
		}
	}
	workers.Wait()
	if winners != 1 || fault.Count() != 1 {
		t.Fatalf("concurrent claims winners=%d exactDDLQueries=%d", winners, fault.Count())
	}
	id := f.table(t, ctx, keyspace, true)
	if !strings.HasSuffix(plan.CQL, id.String()) {
		t.Fatal("concurrent winner has wrong physical UUID")
	}
	state := f.history(t, ctx, keyspace, 1, false)
	if state.Revision != 2 {
		t.Fatal("concurrent winner published more than one history transition")
	}
	if claim, err := a.InspectClaim(ctx); err != nil || claim != nil {
		t.Fatal("concurrent winner retained a claim")
	}
}

func scyllaRunnerJournal(t *testing.T, session *gocql.Session, keyspace string) *native.Journal {
	t.Helper()
	journal, err := native.NewJournal(session, keyspace)
	if err != nil {
		t.Fatal(err)
	}
	return journal
}

func TestScyllaRunnerNativeLostDDLRepliesResumeWithoutReplay(t *testing.T) {
	f := scyllaRunnerSetup(t)
	keyspace := f.keyspace(t)
	catalog := scyllaRunnerCatalog(t)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	fault := &testfixture.CQLFault{}
	r := scyllaRunnerOpen(t, f.session(t, keyspace, fault), keyspace, catalog)
	if err := r.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	f.waitSchemas(t, ctx)
	var original gocql.UUID
	for _, direction := range []migrate.Direction{migrate.Up, migrate.Down} {
		plan := scyllaRunnerPlan(t, ctx, r, direction)
		fault.Arm(plan.CQL)
		_, err := r.Execute(ctx, direction, plan.ID)
		select {
		case <-fault.Hit():
		default:
			t.Fatal("exact real successful SCHEMA_CHANGE was not discarded")
		}
		if !errors.Is(err, migrate.ErrDirty) || !errors.Is(err, migrate.ErrCommitOutcomeUnknown) || fault.Count() != 1 {
			t.Fatal("lost real successful DDL reply was not one unknown dirty attempt")
		}
		if direction == migrate.Up {
			original = f.table(t, ctx, keyspace, true)
			if !strings.HasSuffix(plan.CQL, original.String()) {
				t.Fatal("lost CREATE differs from approved UUID")
			}
		} else {
			f.table(t, ctx, keyspace, false)
		}
		dropped := fault.DroppedOn()
		coordinator := ""
		for i, address := range f.addresses {
			if address == dropped {
				coordinator = f.ids[i].String()
			}
		}
		f.waitSchemas(t, ctx)
		if coordinator == "" {
			t.Fatal("intercepted unowned endpoint")
		}
		t.Logf("discarded actual successful %s SCHEMA_CHANGE on endpoint=%s hostID=%s; exactQUERYCount=1; no protocol payload retained", direction, dropped, coordinator)
		session := f.session(t, keyspace, fault)
		inspectAgreedKeyspace(t, ctx, session, keyspace)
		journal := scyllaRunnerJournal(t, session, keyspace)
		claim, err := journal.InspectClaim(ctx)
		if err != nil || claim == nil || len(claim.Token) != 32 || claim.Table != scyllaRunnerTable || claim.Direction != direction.String() {
			t.Fatal("fresh source-free claim is not exact original attempt: ", err)
		}
		if direction == migrate.Up && claim.ExpectedID != original.String() || direction == migrate.Down && claim.BeforeID != original.String() {
			t.Fatal("claim lost approved physical incarnation")
		}
		fresh := scyllaRunnerOpen(t, session, keyspace, catalog)
		if _, err := fresh.Plan(ctx, direction); !errors.Is(err, migrate.ErrDirty) {
			t.Fatal("dirty claim allowed a new plan")
		}
		if err := journal.Resume(ctx); err != nil {
			t.Fatal("positive all-member source-free recovery: ", err)
		}
		if next, err := journal.InspectClaim(ctx); err != nil || next != nil {
			t.Fatal("successful Resume retained claim")
		}
		if direction == migrate.Up {
			if f.table(t, ctx, keyspace, true) != original {
				t.Fatal("recovery replaced original created table")
			}
			f.history(t, ctx, keyspace, 1, false)
		} else {
			f.table(t, ctx, keyspace, false)
			f.history(t, ctx, keyspace, 0, false)
		}
		if fault.Count() != 1 {
			t.Fatal("source-free recovery replayed application DDL")
		}
		r = fresh
	}
}

func TestScyllaRunnerNativeClaimWithoutDispatchRemainsDirty(t *testing.T) {
	f := scyllaRunnerSetup(t)
	keyspace := f.keyspace(t)
	catalog := scyllaRunnerCatalog(t)
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	fault := &testfixture.CQLFault{}
	r := scyllaRunnerOpen(t, f.session(t, keyspace, fault), keyspace, catalog)
	if err := r.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	f.waitSchemas(t, ctx)
	plan := scyllaRunnerPlan(t, ctx, r, migrate.Up)
	fault.ArmBeforeWrite(plan.CQL)
	_, err := r.Execute(ctx, migrate.Up, plan.ID)
	select {
	case <-fault.Hit():
	default:
		t.Fatal("exact approved QUERY was not stopped before complete transport write")
	}
	if !errors.Is(err, migrate.ErrDirty) || !errors.Is(err, migrate.ErrCommitOutcomeUnknown) || fault.Count() != 1 {
		t.Fatal("pre-dispatch transport loss did not retain unknown durable claim")
	}
	f.table(t, ctx, keyspace, false)
	before := f.history(t, ctx, keyspace, 0, true)
	session := f.session(t, keyspace, fault)
	inspectAgreedKeyspace(t, ctx, session, keyspace)
	journal := scyllaRunnerJournal(t, session, keyspace)
	claim, err := journal.InspectClaim(ctx)
	if err != nil || claim == nil || len(claim.Token) != 32 || claim.ExpectedID == "" {
		t.Fatal("durable claimed-only attempt not visible source-free")
	}
	if err := journal.Resume(ctx); !errors.Is(err, migrate.ErrDirty) {
		t.Fatal("absence was accepted as positive CREATE completion")
	}
	if f.state(t, ctx, keyspace) != before {
		t.Fatal("insufficient recovery changed recorded history")
	}
	f.table(t, ctx, keyspace, false)
	fresh := scyllaRunnerOpen(t, session, keyspace, catalog)
	if _, err := fresh.Plan(ctx, migrate.Up); !errors.Is(err, migrate.ErrDirty) {
		t.Fatal("claimed-only state allowed another plan")
	}
	if fault.Count() != 1 {
		t.Fatal("claimed-only recovery replayed withheld QUERY")
	}
	t.Log("fault was pre-dispatch transport close, distinct from dropped real successful response; claim intentionally stays dirty until owned keyspace cleanup")
}
