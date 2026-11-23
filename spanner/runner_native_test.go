// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package spanner_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	native "github.com/go-gen-ecosystem/go-migrate/spanner"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
	api "google.golang.org/api/spanner/v1"
)

type runnerNativeFixture struct {
	ctx                           context.Context
	database, suffix              string
	service, observer             *api.Service
	session                       string
	appAttempts, appDeliveries    atomic.Int32
	loseReply, stopBeforeDispatch atomic.Bool
	claimAtDispatch               atomic.Bool
	mu                            sync.Mutex
	applicationSQL                []string
}

// Every run owns a new local database, including unresolved-claim cases. The
// fixture-owned base database and emulator remain available for CLI smoke.
func newRunnerNativeFixture(t *testing.T) *runnerNativeFixture {
	t.Helper()
	endpoint, base := os.Getenv("GOMIGRATE_TEST_SPANNER_ENDPOINT"), os.Getenv("GOMIGRATE_TEST_SPANNER_RUNNER_DATABASE")
	if base == "" {
		t.Skip("explicit disposable local Spanner runner database not configured")
	}
	address, err := url.Parse(endpoint)
	if err != nil || address.Scheme != "http" || address.User != nil || address.RawQuery != "" || address.Fragment != "" || address.Path != "" || address.Port() == "" || os.Getenv("GOMIGRATE_TEST_SPANNER_DISPOSABLE") != "1" || !regexp.MustCompile(`^projects/[a-z0-9][a-z0-9.:\-]*/instances/[a-z][a-z0-9-]*/databases/[a-z][a-z0-9_-]*$`).MatchString(base) {
		t.Fatal("runner proof requires the explicit disposable numeric loopback fixture")
	}
	ip := net.ParseIP(address.Hostname())
	if ip == nil || !ip.IsLoopback() {
		t.Fatal("runner proof refuses another route")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	t.Cleanup(cancel)
	var random [8]byte
	if _, err = rand.Read(random[:]); err != nil {
		t.Fatal(err)
	}
	suffix := hex.EncodeToString(random[:])
	parent, _, _ := strings.Cut(base, "/databases/")
	f := &runnerNativeFixture{ctx: ctx, database: parent + "/databases/runnerproof_" + suffix, suffix: suffix}
	t.Logf("project=go-migrate owner=%s run=%s database=%s tables=RunnerProof* and GoMigrateControl; lifetime=this test; cleanup=only acknowledged exact random database after observer session closes; base database/service retained", t.Name(), suffix, f.database)
	transport := &http.Transport{Proxy: nil, DialContext: func(ctx context.Context, network, target string) (net.Conn, error) {
		if target != address.Host {
			return nil, errors.New("runner proof refused another endpoint")
		}
		return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, network, target)
	}}
	t.Cleanup(transport.CloseIdleConnections)
	created := false
	var admin *api.Service
	t.Cleanup(func() {
		if !created {
			return
		}
		cleanup, stop := context.WithTimeout(context.WithoutCancel(t.Context()), 30*time.Second)
		defer stop()
		t.Logf("retiring exclusive run database %s; verifying exact identity before deletion", f.database)
		current, e := admin.Projects.Instances.Databases.Get(f.database).Context(cleanup).Do()
		if e != nil || current.Name != f.database || current.DatabaseDialect != "GOOGLE_STANDARD_SQL" {
			t.Error("owned database identity uncertain; retaining namespace")
			return
		}
		if f.session != "" {
			if _, e = admin.Projects.Instances.Databases.Sessions.Delete(f.session).Context(cleanup).Do(); e != nil {
				t.Error("owned observer session cleanup failed")
				return
			}
		}
		if _, e = admin.Projects.Instances.Databases.DropDatabase(f.database).Context(cleanup).Do(); e != nil {
			t.Error("owned run database cleanup failed")
			return
		}
		_, e = admin.Projects.Instances.Databases.Get(f.database).Context(cleanup).Do()
		var apiError *googleapi.Error
		if !errors.As(e, &apiError) || apiError.Code != 404 {
			t.Error("owned run database absence unconfirmed")
		} else {
			t.Log("owned run database and contained data/schema/control/operations verified absent")
		}
	})
	makeService := func(inject bool) *api.Service {
		client := &http.Client{Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }, Transport: operationTransport(func(r *http.Request) (*http.Response, error) {
			creation := r.Method == http.MethodPost && r.URL.Path == "/v1/"+parent+"/databases"
			withinDatabase := r.URL.Path == "/v1/"+f.database || strings.HasPrefix(r.URL.Path, "/v1/"+f.database+"/") || creation
			if r.URL.Host != address.Host || r.Header.Get("Authorization") != "" || !withinDatabase {
				return nil, errors.New("runner proof escaped its exact registered database or used authentication")
			}
			if creation {
				raw, e := io.ReadAll(r.Body)
				if e != nil {
					return nil, e
				}
				_ = r.Body.Close()
				r.Body = io.NopCloser(bytes.NewReader(raw))
				var body api.CreateDatabaseRequest
				if json.Unmarshal(raw, &body) != nil || body.CreateStatement != "CREATE DATABASE runnerproof_"+suffix || body.DatabaseDialect != "GOOGLE_STANDARD_SQL" {
					return nil, errors.New("runner proof refused another database creation")
				}
			}
			appDDL := false
			if inject && r.Method == http.MethodPatch && r.URL.Path == "/v1/"+f.database+"/ddl" {
				raw, e := io.ReadAll(r.Body)
				if e != nil {
					return nil, e
				}
				_ = r.Body.Close()
				r.Body = io.NopCloser(bytes.NewReader(raw))
				var body api.UpdateDatabaseDdlRequest
				if json.Unmarshal(raw, &body) != nil {
					return nil, errors.New("cannot inspect owned DDL request")
				}
				for _, sql := range body.Statements {
					if strings.Contains(sql, "RunnerProof") {
						appDDL = true
						f.mu.Lock()
						f.applicationSQL = append(f.applicationSQL, sql)
						f.mu.Unlock()
					}
				}
				if appDDL {
					f.appAttempts.Add(1)
					if f.stopBeforeDispatch.CompareAndSwap(true, false) {
						// Observe the real committed control row before the transport
						// could deliver any application DDL, not merely after failure.
						row, inspectErr := f.observer.Projects.Instances.Databases.Sessions.ExecuteSql(f.session, &api.ExecuteSqlRequest{
							Sql:         "SELECT Payload FROM GoMigrateControl WHERE Slot='state' LIMIT 2",
							Transaction: &api.TransactionSelector{SingleUse: &api.TransactionOptions{ReadOnly: &api.ReadOnly{Strong: true}}},
						}).Context(r.Context()).Do()
						if inspectErr != nil || row == nil || len(row.Rows) != 1 || len(row.Rows[0]) != 1 {
							return nil, errors.New("cannot observe durable native claim at dispatch boundary")
						}
						payload, ok := row.Rows[0][0].(string)
						var state struct {
							Pending *struct {
								OperationID string `json:"operation_id"`
								Plan        struct {
									ID  string `json:"id"`
									SQL string `json:"sql"`
								} `json:"plan"`
							} `json:"pending"`
						}
						if !ok || json.Unmarshal([]byte(payload), &state) != nil || state.Pending == nil || len(body.Statements) != 1 || state.Pending.OperationID != body.OperationId || state.Pending.OperationID != "gomigrate_"+state.Pending.Plan.ID || state.Pending.Plan.SQL != body.Statements[0] {
							return nil, errors.New("exact native claim was not committed before dispatch")
						}
						f.claimAtDispatch.Store(true)
						return nil, io.ErrUnexpectedEOF
					}
				}
			}
			response, e := transport.RoundTrip(r)
			if e != nil {
				return nil, e
			}
			if appDDL && response.StatusCode == http.StatusOK {
				f.appDeliveries.Add(1)
				if f.loseReply.CompareAndSwap(true, false) {
					raw, readErr := io.ReadAll(response.Body)
					closeErr := response.Body.Close()
					var op api.Operation
					if readErr != nil || closeErr != nil || json.Unmarshal(raw, &op) != nil || !op.Done || op.Error != nil {
						return nil, errors.New("owned DDL response was not a successful completed operation")
					}
					return nil, io.ErrUnexpectedEOF
				}
			}
			return response, nil
		})}
		service, e := api.NewService(ctx, option.WithHTTPClient(client), option.WithEndpoint(endpoint+"/"), option.WithoutAuthentication())
		if e != nil {
			t.Fatal(e)
		}
		return service
	}
	admin = makeService(false)
	f.observer = admin
	f.service = makeService(true)
	operation, err := admin.Projects.Instances.Databases.Create(parent, &api.CreateDatabaseRequest{CreateStatement: "CREATE DATABASE runnerproof_" + suffix, DatabaseDialect: "GOOGLE_STANDARD_SQL"}).Context(ctx).Do()
	if err != nil || operation == nil || !operation.Done || operation.Error != nil {
		t.Fatal("create exclusive local runner database")
	}
	created = true
	session, err := admin.Projects.Instances.Databases.Sessions.Create(f.database, &api.CreateSessionRequest{}).Context(ctx).Do()
	if err != nil {
		t.Fatal("create independent owned observer")
	}
	f.session = session.Name
	return f
}

func (f *runnerNativeFixture) query(t *testing.T, sql string) [][]any {
	t.Helper()
	result, err := f.observer.Projects.Instances.Databases.Sessions.ExecuteSql(f.session, &api.ExecuteSqlRequest{Sql: sql, Transaction: &api.TransactionSelector{SingleUse: &api.TransactionOptions{ReadOnly: &api.ReadOnly{Strong: true}}}}).Context(f.ctx).Do()
	if err != nil {
		t.Fatal("independent native query failed")
	}
	return result.Rows
}

func (f *runnerNativeFixture) adminDDL(t *testing.T, statements ...string) {
	t.Helper()
	var random [8]byte
	if _, err := rand.Read(random[:]); err != nil {
		t.Fatal(err)
	}
	id := "gm_runner_admin_" + hex.EncodeToString(random[:])
	op, err := f.observer.Projects.Instances.Databases.UpdateDdl(f.database, &api.UpdateDatabaseDdlRequest{OperationId: id, Statements: statements}).Context(f.ctx).Do()
	if err != nil || op == nil || !op.Done || op.Error != nil {
		t.Fatal("independent owned admin DDL failed")
	}
}

func (f *runnerNativeFixture) tableDDL(t *testing.T, name string) string {
	t.Helper()
	ddl, err := f.observer.Projects.Instances.Databases.GetDdl(f.database).Context(f.ctx).Do()
	if err != nil {
		t.Fatal(err)
	}
	for _, sql := range ddl.Statements {
		if strings.HasPrefix(sql, "CREATE TABLE "+name+" (") || strings.HasPrefix(sql, "CREATE TABLE `"+name+"` (") {
			return sql
		}
	}
	return ""
}

func (f *runnerNativeFixture) journal(t *testing.T) map[string]any {
	t.Helper()
	rows := f.query(t, "SELECT Epoch, Generation, Payload FROM GoMigrateControl WHERE Slot='state' LIMIT 2")
	if len(rows) != 1 || len(rows[0]) != 3 {
		t.Fatal("protected native history is not a singleton")
	}
	payload, ok := rows[0][2].(string)
	if !ok {
		t.Fatal("history payload is not text")
	}
	var state map[string]any
	if json.Unmarshal([]byte(payload), &state) != nil || len(fmt.Sprint(rows[0][0])) != 32 {
		t.Fatal("native history identity or JSON is invalid")
	}
	return state
}

func runnerNativeCatalog(t *testing.T, mode native.OwnershipMode, names ...string) *native.Catalog {
	t.Helper()
	files := make(fstest.MapFS, len(names)*2)
	for i, name := range names {
		stem := fmt.Sprintf("%d_events", i+1)
		files[stem+".up.sql"] = &fstest.MapFile{Data: []byte("CREATE TABLE `" + name + "` (`Id` INT64 NOT NULL, `Value` STRING(MAX)) PRIMARY KEY (`Id` ASC)")}
		files[stem+".down.sql"] = &fstest.MapFile{Data: []byte("DROP TABLE `" + name + "`")}
	}
	catalog, err := native.ParseCatalogWithMode(files, mode)
	if err != nil {
		t.Fatal(err)
	}
	return catalog
}

func runnerNative(t *testing.T, f *runnerNativeFixture, catalog *native.Catalog) *native.Runner {
	t.Helper()
	runner, err := native.NewRunner(f.service, f.database, catalog)
	if err != nil {
		t.Fatal(err)
	}
	return runner
}

func nativePlanExecute(t *testing.T, f *runnerNativeFixture, r *native.Runner, dir migrate.Direction) native.Plan {
	t.Helper()
	plan, err := r.Plan(f.ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = r.Execute(f.ctx, dir, plan.ID); err != nil {
		t.Fatal(err)
	}
	return plan
}

func TestSpannerRunnerNativeMarkedLifecycleAndBoundApprovals(t *testing.T) {
	f := newRunnerNativeFixture(t)
	other := newRunnerNativeFixture(t)
	name := "RunnerProof" + f.suffix
	catalog := runnerNativeCatalog(t, native.Marked, name)
	r := runnerNative(t, f, catalog)
	second := runnerNative(t, other, catalog)
	for _, pair := range []struct {
		f *runnerNativeFixture
		r *native.Runner
	}{{f, r}, {other, second}} {
		if err := pair.r.Initialize(pair.f.ctx); err != nil {
			t.Fatal(err)
		}
	}
	plan, err := r.Plan(f.ctx, migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	foreign, err := second.Plan(other.ctx, migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	preserved := runnerNative(t, f, runnerNativeCatalog(t, native.PreserveDDL, name))
	modePlan, err := preserved.Plan(f.ctx, migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	if plan.ID == foreign.ID || plan.Target == foreign.Target || plan.ID == modePlan.ID || plan.Mode != native.Marked || !plan.Reversible || plan.Warning == "" || !strings.Contains(plan.SQL, "gm_own_") {
		t.Fatal("approval omitted target, mode, marker, reversibility or visible warning")
	}
	for _, wrong := range []string{foreign.ID, modePlan.ID} {
		if _, err = r.Execute(f.ctx, migrate.Up, wrong); !errors.Is(err, migrate.ErrPlanChanged) {
			t.Fatalf("cross-target or cross-mode approval accepted: %v", err)
		}
	}
	if f.appAttempts.Load() != 0 || f.tableDDL(t, name) != "" {
		t.Fatal("rejected approval reached application DDL")
	}
	if _, err = r.Execute(f.ctx, migrate.Up, plan.ID); err != nil {
		t.Fatal(err)
	}
	state := f.journal(t)
	encoded, _ := json.Marshal(state)
	if !strings.Contains(string(encoded), plan.Checksum) || !strings.Contains(string(encoded), name) {
		t.Fatal("independent native history omitted the installation")
	}
	_, err = f.observer.Projects.Instances.Databases.Sessions.Commit(f.session, &api.CommitRequest{SingleUseTransaction: &api.TransactionOptions{ReadWrite: &api.ReadWrite{}}, Mutations: []*api.Mutation{{Insert: &api.Write{Table: name, Columns: []string{"Id", "Value"}, Values: [][]any{{"1", "native-data"}}}}}}).Context(f.ctx).Do()
	if err != nil {
		t.Fatal("seed independent owned application row")
	}
	if rows := f.query(t, "SELECT Value FROM `"+name+"` WHERE Id=1"); len(rows) != 1 || rows[0][0] != "native-data" {
		t.Fatal("native application data was not observed")
	}
	if _, err = r.Execute(f.ctx, migrate.Up, plan.ID); !errors.Is(err, migrate.ErrPlanChanged) {
		t.Fatal("stale installation approval reused")
	}
	nativePlanExecute(t, f, r, migrate.Down)
	if f.tableDDL(t, name) != "" || f.appDeliveries.Load() != 2 {
		t.Fatal("marked native Up/Down did not execute exactly once each")
	}
	clean, _ := json.Marshal(f.journal(t))
	if strings.Contains(string(clean), name) {
		t.Fatal("rolled-back version remains in native history")
	}
	// Emulator database metadata has no creation time. A new control epoch must
	// still invalidate approval even when the full resource name is unchanged.
	f.adminDDL(t, "DROP TABLE `GoMigrateControl`")
	if err = r.Initialize(f.ctx); err != nil {
		t.Fatal(err)
	}
	recreated, err := r.Plan(f.ctx, migrate.Up)
	if err != nil || recreated.ID == plan.ID || recreated.Target == plan.Target {
		t.Fatal("recreated control authority reused the old approval target")
	}
	if _, err = r.Execute(f.ctx, migrate.Up, plan.ID); !errors.Is(err, migrate.ErrPlanChanged) || f.appAttempts.Load() != 2 {
		t.Fatal("old authority approval reached a new journal incarnation")
	}
	t.Log("native marked data/history lifecycle and target/mode-bound approvals verified; emulator evidence is separate from managed production certification")
}

func TestSpannerRunnerNativePreservedInstallationRemainsIrreversible(t *testing.T) {
	f := newRunnerNativeFixture(t)
	first, second := "RunnerProofPreserved"+f.suffix, "RunnerProofMarked"+f.suffix
	authored := "-- retained source ; comment\ncreate table `" + first + "` (\n `Id` int64 not null, `Value` string(max)\n) primary key (`Id` asc)"
	sourceCatalog, err := native.ParseCatalogWithMode(fstest.MapFS{
		"1_events.up.sql":   {Data: []byte(authored + ";\n")},
		"1_events.down.sql": {Data: []byte("DROP TABLE `" + first + "`")},
	}, native.PreserveDDL)
	if err != nil {
		t.Fatal(err)
	}
	preserved := runnerNative(t, f, sourceCatalog)
	if err := preserved.Initialize(f.ctx); err != nil {
		t.Fatal(err)
	}
	plan := nativePlanExecute(t, f, preserved, migrate.Up)
	if plan.Mode != native.PreserveDDL || plan.Reversible || plan.Warning == "" || plan.SQL != authored+"\n" || strings.Contains(plan.SQL, "gm_own_") || strings.Contains(f.tableDDL(t, first), "gm_own_") {
		t.Fatal("preserved installation changed authored schema or hid rollback warning")
	}
	if _, err := preserved.Plan(f.ctx, migrate.Down); !errors.Is(err, migrate.ErrIrreversible) {
		t.Fatalf("preserved installation allowed automatic Down: %v", err)
	}
	marked := runnerNative(t, f, runnerNativeCatalog(t, native.Marked, first, second))
	up := nativePlanExecute(t, f, marked, migrate.Up)
	if up.Version != "2" || up.Mode != native.Marked {
		t.Fatal("mixed history did not install marked v2")
	}
	down := nativePlanExecute(t, f, marked, migrate.Down)
	if down.Version != "2" || f.tableDDL(t, second) != "" {
		t.Fatal("marked v2 did not roll back")
	}
	before := f.appAttempts.Load()
	if _, err := marked.Plan(f.ctx, migrate.Down); !errors.Is(err, migrate.ErrIrreversible) {
		t.Fatalf("marked configuration reinterpreted preserved v1 ownership: %v", err)
	}
	if f.appAttempts.Load() != before || f.tableDDL(t, first) == "" {
		t.Fatal("preserved v1 was dropped or dispatched after mixed history")
	}
	state, _ := json.Marshal(f.journal(t))
	if !strings.Contains(string(state), first) || !strings.Contains(string(state), string(native.PreserveDDL)) {
		t.Fatal("preserved ownership mode was lost from durable history")
	}
}

func TestSpannerRunnerNativeLostSuccessfulRepliesRecoverSourceFree(t *testing.T) {
	f := newRunnerNativeFixture(t)
	name := "RunnerProofLost" + f.suffix
	r := runnerNative(t, f, runnerNativeCatalog(t, native.Marked, name))
	if err := r.Initialize(f.ctx); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []migrate.Direction{migrate.Up, migrate.Down} {
		plan, err := r.Plan(f.ctx, dir)
		if err != nil {
			t.Fatal(err)
		}
		attempts := f.appAttempts.Load()
		f.loseReply.Store(true)
		if _, err = r.Execute(f.ctx, dir, plan.ID); !errors.Is(err, migrate.ErrDirty) || !errors.Is(err, migrate.ErrCommitOutcomeUnknown) {
			t.Fatalf("lost successful reply was not quarantined: %v", err)
		}
		if f.loseReply.Load() || f.appAttempts.Load() != attempts+1 || f.appDeliveries.Load() != attempts+1 {
			t.Fatal("successful reply was not lost exactly once")
		}
		recovery := runnerNative(t, f, nil)
		claim, err := recovery.InspectClaim(f.ctx)
		if err != nil || claim == nil || claim.State != native.Complete || len(claim.CommitTimes) != 1 || claim.PlanID != plan.ID || claim.SQL != plan.SQL || claim.OperationID != "gomigrate_"+plan.ID {
			t.Fatalf("source-free claim lost exact durable dispatch: %+v %v", claim, err)
		}
		if err = recovery.Resume(f.ctx); err != nil {
			t.Fatal(err)
		}
		if claim, err = recovery.InspectClaim(f.ctx); err != nil || claim != nil || f.appAttempts.Load() != attempts+1 {
			t.Fatal("source-free recovery replayed DDL or left the completed claim")
		}
	}
	if f.tableDDL(t, name) != "" {
		t.Fatal("recovered DROP did not remove the actual table")
	}
}

func TestSpannerRunnerNativeClaimExistsBeforeDispatchAndMissingOperationStaysDirty(t *testing.T) {
	f := newRunnerNativeFixture(t)
	name := "RunnerProofClaim" + f.suffix
	r := runnerNative(t, f, runnerNativeCatalog(t, native.Marked, name))
	if err := r.Initialize(f.ctx); err != nil {
		t.Fatal(err)
	}
	plan, err := r.Plan(f.ctx, migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	f.stopBeforeDispatch.Store(true)
	if _, err = r.Execute(f.ctx, migrate.Up, plan.ID); !errors.Is(err, migrate.ErrDirty) || !errors.Is(err, migrate.ErrCommitOutcomeUnknown) {
		t.Fatalf("pre-dispatch uncertainty not quarantined: %v", err)
	}
	claim, err := runnerNative(t, f, nil).InspectClaim(f.ctx)
	if !errors.Is(err, migrate.ErrDirty) || claim == nil || claim.State != native.Unknown || claim.PlanID != plan.ID || claim.SQL != plan.SQL || !f.claimAtDispatch.Load() || f.appAttempts.Load() != 1 || f.appDeliveries.Load() != 0 || f.tableDDL(t, name) != "" {
		t.Fatalf("claim not durable before first dispatch: %+v %v", claim, err)
	}
	_ = f.journal(t)
	if err = runnerNative(t, f, nil).Resume(f.ctx); !errors.Is(err, migrate.ErrDirty) {
		t.Fatalf("missing operation converted to completion: %v", err)
	}
	if _, err = r.Plan(f.ctx, migrate.Up); !errors.Is(err, migrate.ErrDirty) || f.appAttempts.Load() != 1 {
		t.Fatalf("pending claim allowed another dispatch: %v", err)
	}
}

func TestSpannerRunnerNativeConcurrentOperatorsHaveOneClaimAndDispatch(t *testing.T) {
	f := newRunnerNativeFixture(t)
	name := "RunnerProofRace" + f.suffix
	catalog := runnerNativeCatalog(t, native.Marked, name)
	first, second := runnerNative(t, f, catalog), runnerNative(t, f, catalog)
	if err := first.Initialize(f.ctx); err != nil {
		t.Fatal(err)
	}
	plan, err := first.Plan(f.ctx, migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	results := make(chan error, 2)
	for _, r := range []*native.Runner{first, second} {
		go func(r *native.Runner) { <-start; _, e := r.Execute(f.ctx, migrate.Up, plan.ID); results <- e }(r)
	}
	close(start)
	winners := 0
	failures := make([]error, 0, 2)
	for range 2 {
		e := <-results
		if e == nil {
			winners++
		} else {
			failures = append(failures, e)
		}
	}
	for _, e := range failures {
		if !errors.Is(e, migrate.ErrPlanChanged) && !errors.Is(e, migrate.ErrDirty) {
			t.Fatalf("concurrent state conflict not classified: %v", e)
		}
	}
	if winners != 1 || f.appAttempts.Load() != 1 || f.appDeliveries.Load() != 1 || f.tableDDL(t, name) == "" {
		t.Fatal("concurrent operators dispatched more than one approved DDL")
	}
	claim, err := first.InspectClaim(f.ctx)
	if err != nil || claim != nil {
		t.Fatal("winning installation did not finalize native history")
	}
	_ = f.journal(t)
	nativePlanExecute(t, f, first, migrate.Down)
}

func TestSpannerRunnerNativeMarkerAndSchemaDriftNeverDispatchDrop(t *testing.T) {
	for _, change := range []string{"marker-removed", "same-name-replacement", "marker-changed", "copied-marker-wrong-clause", "shape-drift"} {
		t.Run(change, func(t *testing.T) {
			f := newRunnerNativeFixture(t)
			name := "RunnerProofDrift" + f.suffix
			r := runnerNative(t, f, runnerNativeCatalog(t, native.Marked, name))
			if err := r.Initialize(f.ctx); err != nil {
				t.Fatal(err)
			}
			up := nativePlanExecute(t, f, r, migrate.Up)
			down, err := r.Plan(f.ctx, migrate.Down)
			if err != nil {
				t.Fatal(err)
			}
			marker := regexp.MustCompile(`gm_own_[0-9a-f]{64}`).FindString(up.SQL)
			if marker == "" {
				t.Fatal("approved CREATE lacks its explicit ownership marker")
			}
			switch change {
			case "marker-removed":
				f.adminDDL(t, "ALTER TABLE `"+name+"` DROP CONSTRAINT `"+marker+"`")
			case "same-name-replacement":
				f.adminDDL(t, "DROP TABLE `"+name+"`")
				f.adminDDL(t, "CREATE TABLE `"+name+"` (`Id` INT64 NOT NULL, `Value` STRING(MAX)) PRIMARY KEY (`Id`)")
			case "marker-changed", "copied-marker-wrong-clause":
				f.adminDDL(t, "ALTER TABLE `"+name+"` DROP CONSTRAINT `"+marker+"`")
				replacement, clause := "gm_own_"+strings.Repeat("f", 64), "`Id` IS NULL OR `Id` IS NOT NULL"
				if change == "copied-marker-wrong-clause" {
					replacement, clause = marker, "`Id` >= 0"
				}
				f.adminDDL(t, "ALTER TABLE `"+name+"` ADD CONSTRAINT `"+replacement+"` CHECK ("+clause+")")
			case "shape-drift":
				f.adminDDL(t, "ALTER TABLE `"+name+"` ADD COLUMN `Extra` STRING(4)")
			}
			changed := f.tableDDL(t, name)
			attempts := f.appAttempts.Load()
			if _, err = r.Plan(f.ctx, migrate.Down); err == nil {
				t.Fatal("drifted table received a new automatic DROP approval")
			}
			if _, err = r.Execute(f.ctx, migrate.Down, down.ID); err == nil {
				t.Fatal("old DROP approval accepted changed ownership or schema")
			}
			if f.appAttempts.Load() != attempts || f.tableDDL(t, name) != changed {
				t.Fatal("refused rollback dispatched or changed the external replacement")
			}
		})
	}
}
