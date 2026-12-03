// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package spanner_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloudspannerecosystem/memefish"
	"github.com/cloudspannerecosystem/memefish/ast"
	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/config"
	"github.com/go-gen-ecosystem/go-migrate/internal/fieldhash"
	"github.com/go-gen-ecosystem/go-migrate/internal/testfixture/managedcli"
	native "github.com/go-gen-ecosystem/go-migrate/spanner"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
	api "google.golang.org/api/spanner/v1"
)

const managedSpannerName = "TestManagedSpannerConformance"
const managedSpannerEndpoint = "https://spanner.googleapis.com/"
const managedSpannerTable = "ManagedSpannerProof"
const managedSpannerControl = "GoMigrateControl"

var managedSpannerID = regexp.MustCompile(`^gm-sp-test-[a-z0-9]{12,19}$`)
var managedSpannerEpoch = regexp.MustCompile(`^[0-9a-f]{32}$`)

type managedSpannerJournal struct {
	Epoch       string
	Generation  int64
	PayloadHash string
	Payload     struct {
		Format      int    `json:"format"`
		Target      string `json:"target"`
		Incarnation string `json:"incarnation"`
		LastPlanID  string `json:"last_plan_id"`
		Applied     []struct {
			Version, Table, Marker string
			PlanID                 string `json:"plan_id"`
		} `json:"applied"`
		Pending *struct {
			Plan        native.Plan `json:"plan"`
			OperationID string      `json:"operation_id"`
		} `json:"pending"`
	}
}

type managedSpannerFixture struct {
	observer                                                     *api.Service
	database, incarnation, session, epoch, lastPlan, payloadHash string
	generation                                                   int64
	objects                                                      map[string]string
	operations                                                   map[string]string
	settled                                                      bool
}

// This probe needs an existing empty GoogleSQL database and database-scoped
// IAM/ADC, not database-create/drop or project-administrator permissions. Only
// this run's schema writers may be admitted until cleanup finishes. Named
// operation metadata is retained by the service; the pre-existing DB is kept.
func TestManagedSpannerConformance(t *testing.T) {
	selection := flag.Lookup("test.run")
	if selection == nil || selection.Value.String() != "^"+managedSpannerName+"$" {
		t.Skip("managed writes require exact -run '^TestManagedSpannerConformance$'; default suite does not contact Google Cloud")
	}
	dsn := os.Getenv("GOMIGRATE_TEST_SPANNER_MANAGED_DSN")
	if dsn == "" || os.Getenv("GOMIGRATE_TEST_SPANNER_MANAGED_DISPOSABLE") != "1" || os.Getenv("GOMIGRATE_TEST_SPANNER_MANAGED_FENCED") != "1" {
		t.Fatal("exact managed proof requires GOMIGRATE_TEST_SPANNER_MANAGED_DSN, MANAGED_DISPOSABLE=1 and MANAGED_FENCED=1; no managed evidence obtained")
	}
	if os.Getenv(config.EnvSpannerEmulatorRESTEndpoint) != "" || os.Getenv("SPANNER_EMULATOR_HOST") != "" {
		t.Fatal("managed proof refuses ambient REST or gRPC emulator selectors")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	t.Cleanup(cancel)
	dbConfig := config.Database{Driver: config.SpannerDriver, DSN: dsn}
	service, database, closeService, err := config.OpenSpanner(ctx, dbConfig)
	if err != nil {
		t.Fatal("open managed runner using production ADC config failed")
	}
	t.Cleanup(closeService)
	observer, observedDatabase, closeObserver, err := config.OpenSpanner(ctx, dbConfig)
	if err != nil {
		t.Fatal("open independent managed observer using production ADC config failed")
	}
	t.Cleanup(closeObserver)
	if service.BasePath != managedSpannerEndpoint || observer.BasePath != managedSpannerEndpoint || observedDatabase != database {
		t.Fatal("managed proof requires the production Google API endpoint and one exact database")
	}
	meta, err := observer.Projects.Instances.Databases.Get(database).Context(ctx).Do()
	incarnation, errIdentity := managedSpannerIdentity(meta, database, "")
	if err != nil || errIdentity != nil {
		t.Fatal("managed fixture identity requires an exclusive gm-sp-test-* READY GoogleSQL database with createTime")
	}
	f := &managedSpannerFixture{observer: observer, database: database, incarnation: incarnation, objects: make(map[string]string), operations: make(map[string]string), settled: true}
	if objects, err := f.snapshot(ctx); err != nil || len(objects) != 0 {
		t.Fatal("managed Spanner database is not empty; no resources created")
	}
	dir := t.TempDir()
	t.Logf("project=go-migrate owner=%s database=%s observed_create_time=%s endpoint=%s source=%s resources=own observer session,GoMigrateControl,%s,named operations; termination=retain ambiguous operations, identity/epoch/DDL-checked cleanup under exclusive admission; database and service retained", t.Name(), database, incarnation, managedSpannerEndpoint, dir, managedSpannerTable)
	t.Cleanup(func() { f.cleanup(t) })
	session, err := observer.Projects.Instances.Databases.Sessions.Create(database, &api.CreateSessionRequest{}).Context(ctx).Do()
	if err != nil || session == nil || !strings.HasPrefix(session.Name, database+"/sessions/") || len(session.Name) == len(database+"/sessions/") || strings.Contains(strings.TrimPrefix(session.Name, database+"/sessions/"), "/") {
		t.Fatal("create independent managed observer session failed")
	}
	f.session = session.Name
	t.Logf("registered observer session=%s; cleanup explicitly deletes only this returned session", f.session)
	for name, sql := range map[string]string{
		"1_proof.up.sql":   "CREATE TABLE " + managedSpannerTable + " (ID INT64 NOT NULL, Message STRING(64)) PRIMARY KEY (ID)",
		"1_proof.down.sql": "DROP TABLE " + managedSpannerTable,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(sql), 0600); err != nil {
			t.Fatal("write private managed Spanner source failed")
		}
	}
	run := func(args ...string) (managedcli.Envelope, error) {
		return managedcli.Run(ctx, config.SpannerDriver, dsn, dir, args...)
	}
	f.settled = false
	if result, err := run("bootstrap"); err != nil || !result.OK {
		t.Fatal("managed CLI bootstrap failed; inspect retained resources")
	}
	state, err := f.journal(ctx)
	if err != nil || state.Generation != 0 || state.Payload.Pending != nil || len(state.Payload.Applied) != 0 {
		t.Fatal("managed bootstrap did not publish a verified empty journal")
	}
	f.epoch = state.Epoch
	f.payloadHash = state.PayloadHash
	f.objects, err = f.snapshot(ctx)
	if err != nil || len(f.objects) != 1 || f.objects[managedSpannerControl] == "" {
		t.Fatal("managed bootstrap created an unexpected object set")
	}
	f.settled = true
	cat, err := native.ParseCatalog(os.DirFS(dir))
	if err != nil {
		t.Fatal("compile managed marked catalog failed")
	}
	runner, err := native.NewRunner(service, database, cat)
	if err != nil {
		t.Fatal("construct public managed runner failed")
	}
	up, err := runner.Plan(ctx, migrate.Up)
	if err != nil || up.Mode != native.Marked || !up.Reversible || up.Warning == "" {
		t.Fatal("managed plan did not expose marked ownership and rollback conditions")
	}
	bound := fieldhash.Sum("go-migrate/spanner/journal-target/v1", state.Payload.Target, state.Epoch)
	if up.Target != bound {
		t.Fatal("managed plan did not bind the independently observed database incarnation and journal epoch")
	}
	preview, err := run("up", "--dry-run", "--sql")
	var review struct {
		PlanID        string `json:"plan_id"`
		OwnershipMode string `json:"ownership_mode"`
		Migrations    []struct {
			Statements []string `json:"statements"`
		} `json:"migrations"`
	}
	if err != nil || !preview.OK || json.Unmarshal(preview.Data, &review) != nil || review.PlanID != up.ID || review.OwnershipMode != "marked" || len(review.Migrations) != 1 || len(review.Migrations[0].Statements) != 1 || review.Migrations[0].Statements[0] != up.SQL {
		t.Fatal("managed CLI preview omitted the exact target-bound marked SQL")
	}
	if result, err := run("up", "--expect-plan", strings.Repeat("0", 64)); err != nil || result.OK || result.Error == nil || result.Error.Code != "plan_changed" {
		t.Fatal("managed CLI accepted a foreign approval")
	}
	f.settled = false
	f.operations["gomigrate_"+up.ID] = up.SQL
	if result, err := run("up", "--expect-plan", up.ID); err != nil || !result.OK {
		t.Fatal("managed approved CLI Up failed; inspect retained resources")
	}
	if err := f.complete(ctx, "gomigrate_"+up.ID, up.SQL); err != nil {
		t.Fatal("managed Up lacks exact successful named-operation evidence")
	}
	state, err = f.journal(ctx)
	if err != nil || state.Generation != 2 || state.Payload.Pending != nil || state.Payload.LastPlanID != up.ID || len(state.Payload.Applied) != 1 || state.Payload.Applied[0].PlanID != up.ID {
		t.Fatal("independent managed journal did not record the approved Up")
	}
	objects, err := f.snapshot(ctx)
	if err != nil || len(objects) != 2 || objects[managedSpannerControl] != f.objects[managedSpannerControl] || !managedSpannerMarker(objects[managedSpannerTable], state.Payload.Applied[0].Marker) {
		t.Fatal("independent managed DDL did not establish exact owned table evidence")
	}
	f.objects = objects
	f.generation, f.lastPlan, f.settled = 2, up.ID, true
	f.payloadHash = state.PayloadHash
	if err := runner.Validate(ctx); err != nil {
		t.Fatal("managed physical validation failed")
	}
	_, err = observer.Projects.Instances.Databases.Sessions.Commit(f.session, &api.CommitRequest{
		SingleUseTransaction: &api.TransactionOptions{ReadWrite: &api.ReadWrite{}},
		Mutations:            []*api.Mutation{{Insert: &api.Write{Table: managedSpannerTable, Columns: []string{"ID", "Message"}, Values: [][]any{{"7", "managed-spanner-proof"}}}}},
	}).Context(ctx).Do()
	if err != nil {
		t.Fatal("independent managed row commit failed")
	}
	data, err := f.query(ctx, "SELECT ID, Message FROM "+managedSpannerTable+" WHERE ID=7")
	if err != nil || len(data) != 1 || len(data[0]) != 2 || data[0][0] != "7" || data[0][1] != "managed-spanner-proof" {
		t.Fatal("strong independent observer did not see managed table data")
	}
	down, err := runner.Plan(ctx, migrate.Down)
	if err != nil || !down.Reversible {
		t.Fatal("managed marked rollback preview failed")
	}
	if os.Getenv("GOMIGRATE_TEST_SPANNER_MANAGED_FENCED") != "1" {
		t.Fatal("marked rollback requires the exclusive managed schema window to remain fenced")
	}
	operationID := "gomigrate_" + down.ID
	f.operations[operationID] = down.SQL
	t.Logf("registered application operations=%s,%s; interrupt executor outcome only after exact managed operation acceptance", "gomigrate_"+up.ID, operationID)
	f.settled = false
	lost, hitErr := managedSpannerInterrupt(ctx, observer, database, operationID, down.SQL, func(interrupted context.Context) error {
		_, err := runner.Execute(interrupted, migrate.Down, down.ID)
		return err
	})
	if hitErr != nil || !errors.Is(lost, migrate.ErrDirty) || !errors.Is(lost, migrate.ErrCommitOutcomeUnknown) {
		t.Fatal("managed named operation did not produce the verified interrupted executor outcome")
	}
	state, err = f.journal(ctx)
	if err != nil || state.Generation != 3 || state.Payload.Pending == nil || state.Payload.Pending.OperationID != operationID || state.Payload.Pending.Plan.ID != down.ID || state.Payload.Pending.Plan.SQL != down.SQL || state.Payload.LastPlanID != up.ID || len(state.Payload.Applied) != 1 {
		t.Fatal("interrupted managed outcome was not retained as the exact durable pending claim")
	}
	if err := managedSpannerWait(ctx, observer, database, operationID, down.SQL); err != nil {
		t.Fatal("interrupted managed DDL did not produce positive completion evidence; retain resources")
	}
	objects, err = f.snapshot(ctx)
	if err != nil || len(objects) != 1 || objects[managedSpannerControl] != f.objects[managedSpannerControl] {
		t.Fatal("completed marked rollback did not remove only the owned table")
	}
	// Recovery opens from production config without any catalog directory.
	recovered, err := managedcli.Run(ctx, config.SpannerDriver, dsn, filepath.Join(dir, "absent-source"), "resume")
	if err != nil || !recovered.OK {
		t.Fatal("source-free managed CLI recovery failed; inspect retained claim")
	}
	state, err = f.journal(ctx)
	if err != nil || state.Generation != 4 || state.Payload.Pending != nil || len(state.Payload.Applied) != 0 || state.Payload.LastPlanID != down.ID {
		t.Fatal("positive managed recovery did not finalize exactly the pending operation")
	}
	f.objects = objects
	f.generation, f.lastPlan, f.settled = 4, down.ID, true
	f.payloadHash = state.PayloadHash
	if err := f.complete(ctx, operationID, down.SQL); err != nil {
		t.Fatal("recovery lost exact managed operation evidence")
	}
	if _, err := runner.Execute(ctx, migrate.Up, up.ID); !errors.Is(err, migrate.ErrPlanChanged) {
		t.Fatal("stale managed approval was accepted after rollback/recovery")
	}
	state, err = f.journal(ctx)
	if err != nil || state.Generation != 4 || state.Payload.LastPlanID != down.ID {
		t.Fatal("stale refusal changed managed history")
	}
	t.Logf("managed source proof: observed READY GoogleSQL createTime=%s, official ADC/TLS, CLI reviewed Up, strong data/journal observer, exact named Down accepted then executor canceled, pending generation3, one named operation commit, source-free recovery generation4; no database creation, restore or installed-runtime proof", incarnation)
}

func managedSpannerIdentity(meta *api.Database, expected, pinned string) (string, error) {
	_, id, ok := strings.Cut(expected, "/databases/")
	if !ok || !managedSpannerID.MatchString(id) || meta == nil || meta.Name != expected || meta.State != "READY" || meta.DatabaseDialect != "GOOGLE_STANDARD_SQL" || meta.CreateTime == "" {
		return "", errors.New("invalid managed fixture identity")
	}
	stamp, err := time.Parse(time.RFC3339Nano, meta.CreateTime)
	if err != nil || stamp.Year() < 1 || stamp.Year() > 9999 {
		return "", errors.New("invalid managed fixture createTime")
	}
	identity := stamp.UTC().Format(time.RFC3339Nano)
	if pinned != "" && identity != pinned {
		return "", errors.New("managed database incarnation changed")
	}
	return identity, nil
}

func (f *managedSpannerFixture) snapshot(ctx context.Context) (map[string]string, error) {
	ddl, err := f.observer.Projects.Instances.Databases.GetDdl(f.database).Context(ctx).Do()
	if err != nil || ddl == nil || len(ddl.Statements) > 2 {
		return nil, errors.New("managed schema inventory unavailable or outside scope")
	}
	out := make(map[string]string)
	for _, sql := range ddl.Statements {
		node, err := memefish.ParseDDL("", sql)
		table, ok := node.(*ast.CreateTable)
		if err != nil || !ok || len(table.Name.Idents) != 1 {
			return nil, errors.New("unknown managed schema object")
		}
		name := table.Name.Idents[0].Name
		if name != managedSpannerControl && name != managedSpannerTable || out[name] != "" {
			return nil, errors.New("unknown or duplicate managed table")
		}
		out[name] = sql
	}
	return out, nil
}

func managedSpannerMarker(sql, marker string) bool {
	if marker == "" {
		return false
	}
	node, err := memefish.ParseDDL("", sql)
	table, ok := node.(*ast.CreateTable)
	if err != nil || !ok || len(table.TableConstraints) != 1 {
		return false
	}
	c := table.TableConstraints[0]
	_, check := c.Constraint.(*ast.Check)
	return check && c.Name != nil && c.Name.Name == marker
}

func (f *managedSpannerFixture) query(ctx context.Context, sql string) ([][]any, error) {
	result, err := f.observer.Projects.Instances.Databases.Sessions.ExecuteSql(f.session, &api.ExecuteSqlRequest{Sql: sql, Transaction: &api.TransactionSelector{SingleUse: &api.TransactionOptions{ReadOnly: &api.ReadOnly{Strong: true}}}}).Context(ctx).Do()
	if err != nil || result == nil {
		return nil, errors.New("strong managed observation failed")
	}
	return result.Rows, nil
}

func (f *managedSpannerFixture) journal(ctx context.Context) (managedSpannerJournal, error) {
	var out managedSpannerJournal
	rows, err := f.query(ctx, "SELECT Epoch, Generation, Payload FROM GoMigrateControl WHERE Slot='state' LIMIT 2")
	if err != nil || len(rows) != 1 || len(rows[0]) != 3 {
		return out, errors.New("managed control singleton unavailable")
	}
	epoch, okEpoch := rows[0][0].(string)
	generation, okGeneration := rows[0][1].(string)
	payload, okPayload := rows[0][2].(string)
	if !okEpoch || !okGeneration || !okPayload || !managedSpannerEpoch.MatchString(epoch) || len(payload) > 2<<20 || json.Unmarshal([]byte(payload), &out.Payload) != nil {
		return out, errors.New("invalid managed control payload")
	}
	out.Epoch = epoch
	out.PayloadHash = fieldhash.Sum("go-migrate/test/managed-spanner-payload/v1", payload)
	out.Generation, err = strconv.ParseInt(generation, 10, 64)
	target := fieldhash.Sum("go-migrate/spanner/service-target/v1", f.database, managedSpannerEndpoint, f.incarnation)
	if err != nil || out.Generation < 0 || out.Payload.Format != 1 || out.Payload.Target != target || out.Payload.Incarnation != f.incarnation || f.epoch != "" && epoch != f.epoch {
		return out, errors.New("managed control incarnation or epoch changed")
	}
	return out, nil
}

func (f *managedSpannerFixture) complete(ctx context.Context, id, sql string) error {
	report, err := native.InspectDDL(ctx, f.observer, f.database, id, []string{sql})
	if err != nil || report.State != native.Complete || len(report.CommitTimes) != 1 {
		return errors.New("named managed DDL has no exact positive completion")
	}
	return nil
}

func managedSpannerWait(ctx context.Context, observer *api.Service, database, id, sql string) error {
	for {
		report, err := native.InspectDDL(ctx, observer, database, id, []string{sql})
		if err != nil {
			return errors.New("named managed operation unavailable")
		}
		if report.State == native.Complete && len(report.CommitTimes) == 1 {
			return nil
		}
		if report.State != native.Pending {
			return errors.New("named managed operation did not complete successfully")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// The observer context originates before WithClientTrace: WithoutCancel on the
// traced context would retain its trace and recurse. Callbacks do not wait for
// operation completion, inspect credentials/headers, mutate clients or Fatal.
func managedSpannerInterrupt(observerCtx context.Context, observer *api.Service, database, id, sql string, execute func(context.Context) error) (error, error) {
	executorCtx, cancel := context.WithCancel(observerCtx)
	defer cancel()
	var mu sync.Mutex
	var active sync.WaitGroup
	closed, tripped := false, false
	evidence := make(chan error, 1)
	trace := &httptrace.ClientTrace{GotFirstResponseByte: func() {
		mu.Lock()
		if closed || tripped {
			mu.Unlock()
			return
		}
		active.Add(1)
		mu.Unlock()
		defer active.Done()
		ctx, stop := context.WithTimeout(observerCtx, 5*time.Second)
		defer stop()
		op, err := observer.Projects.Instances.Databases.Operations.Get(database + "/operations/" + id).Context(ctx).Do()
		var response *googleapi.Error
		if errors.As(err, &response) && response.Code == 404 {
			return
		}
		var metadata struct {
			Type       string   `json:"@type"`
			Database   string   `json:"database"`
			Statements []string `json:"statements"`
		}
		valid := err == nil && op != nil && op.Name == database+"/operations/"+id && op.Error == nil && json.Unmarshal(op.Metadata, &metadata) == nil && metadata.Type == "type.googleapis.com/google.spanner.admin.database.v1.UpdateDatabaseDdlMetadata" && metadata.Database == database && reflect.DeepEqual(metadata.Statements, []string{sql})
		mu.Lock()
		first := !closed && !tripped
		if first {
			tripped = true
		}
		mu.Unlock()
		if first {
			var failure error
			if !valid {
				failure = errors.New("independent observer could not verify accepted managed request")
			}
			evidence <- failure
			cancel()
		}
	}}
	result := execute(httptrace.WithClientTrace(executorCtx, trace))
	mu.Lock()
	closed = true
	mu.Unlock()
	active.Wait() // no new callback can register; each observer GET has a 5s bound
	select {
	case observed := <-evidence:
		return result, observed
	default:
		return result, errors.New("managed request acceptance was not observed before executor ended")
	}
}

func (f *managedSpannerFixture) cleanup(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 90*time.Second)
	defer cancel()
	defer func() {
		if f.session != "" {
			sessionCtx, stop := context.WithTimeout(context.WithoutCancel(t.Context()), 10*time.Second)
			defer stop()
			if _, err := f.observer.Projects.Instances.Databases.Sessions.Delete(f.session).Context(sessionCtx).Do(); err != nil {
				t.Error("owned managed observer session deletion failed")
			}
		}
	}()
	if !f.settled || os.Getenv("GOMIGRATE_TEST_SPANNER_MANAGED_FENCED") != "1" {
		t.Error("retained managed Spanner tables: unresolved outcome or exclusive admission not confirmed")
		return
	}
	meta, err := f.observer.Projects.Instances.Databases.Get(f.database).Context(ctx).Do()
	if _, identityErr := managedSpannerIdentity(meta, f.database, f.incarnation); err != nil || identityErr != nil {
		t.Error("retained managed Spanner tables: database identity changed")
		return
	}
	objects, err := f.snapshot(ctx)
	if err != nil || !reflect.DeepEqual(objects, f.objects) {
		t.Error("retained managed Spanner tables: exact owned DDL inventory changed")
		return
	}
	state, err := f.journal(ctx)
	if err != nil || state.Generation != f.generation || state.Payload.Pending != nil || state.Payload.LastPlanID != f.lastPlan || state.PayloadHash != f.payloadHash {
		t.Error("retained managed Spanner tables: journal authority or quiescence not established")
		return
	}
	for id, sql := range f.operations {
		if err := f.complete(ctx, id, sql); err != nil {
			t.Error("retained managed Spanner tables: operation outcome is uncertain")
			return
		}
	}
	var sql []string
	for _, name := range []string{managedSpannerTable, managedSpannerControl} {
		if objects[name] != "" {
			sql = append(sql, "DROP TABLE `"+name+"`")
		}
	}
	if len(sql) == 0 {
		return
	}
	var entropy [12]byte
	if _, err = rand.Read(entropy[:]); err != nil {
		t.Error("managed cleanup operation identity unavailable")
		return
	}
	id := "gm_sp_cleanup_" + hex.EncodeToString(entropy[:])
	t.Logf("closing managed run: exact owned schema cleanup operation=%s/operations/%s statements=%d; retaining pre-existing DB and service operation metadata", f.database, id, len(sql))
	if _, err = f.observer.Projects.Instances.Databases.UpdateDdl(f.database, &api.UpdateDatabaseDdlRequest{OperationId: id, Statements: sql}).Context(ctx).Do(); err != nil {
		t.Error("managed cleanup submission outcome uncertain; do not replay")
		return
	}
	for {
		report, err := native.InspectDDL(ctx, f.observer, f.database, id, sql)
		if err != nil || report.State == native.Failed || report.State == native.Unknown {
			t.Error("managed cleanup lacks verified operation evidence; inspect retained remainder")
			return
		}
		if report.State == native.Complete {
			break
		}
		select {
		case <-ctx.Done():
			t.Error("managed cleanup operation remains pending")
			return
		case <-time.After(250 * time.Millisecond):
		}
	}
	if remaining, err := f.snapshot(ctx); err != nil || len(remaining) != 0 {
		t.Error("managed cleanup did not restore the original empty database")
	}
}

func TestManagedSpannerFixtureIdentityGuard(t *testing.T) {
	name := "projects/fixture-project/instances/fixture/databases/gm-sp-test-123456789abc"
	good := api.Database{Name: name, State: "READY", DatabaseDialect: "GOOGLE_STANDARD_SQL", CreateTime: "2026-12-03T01:02:03.000Z"}
	identity, err := managedSpannerIdentity(&good, name, "")
	if err != nil || identity != "2026-12-03T01:02:03Z" {
		t.Fatal("valid managed fixture identity rejected")
	}
	for _, change := range []string{"name", "state", "dialect", "missing_time", "new_incarnation"} {
		copy := good
		switch change {
		case "name":
			copy.Name += "-other"
		case "state":
			copy.State = "CREATING"
		case "dialect":
			copy.DatabaseDialect = "POSTGRESQL"
		case "missing_time":
			copy.CreateTime = ""
		case "new_incarnation":
			copy.CreateTime = "2026-12-03T01:02:04Z"
		}
		if _, err := managedSpannerIdentity(&copy, name, identity); err == nil {
			t.Fatalf("unverified identity accepted: %s", change)
		}
	}
}

func TestManagedSpannerInterruptRequiresAcceptedExactOperation(t *testing.T) {
	for _, change := range []string{"matching", "wrong_statement", "wrong_operation"} {
		t.Run(change, func(t *testing.T) {
			const database = "projects/fixture-project/instances/fixture/databases/gm-sp-test-123456789abc"
			const operation = "gomigrate_harness_proof"
			const sql = "DROP TABLE ManagedSpannerProof"
			var ready, firstCompleted atomic.Bool
			var observations atomic.Int32
			t.Log("project=go-migrate resource=exclusive loopback HTTP harness owner=" + t.Name() + " lifetime=this test; cleanup drains trace callbacks, closes private HTTP clients and server; no managed identity or credentials")
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/first" || r.URL.Path == "/second" {
					w.WriteHeader(http.StatusNoContent)
					return
				}
				if r.URL.Path != "/v1/"+database+"/operations/"+operation {
					http.NotFound(w, r)
					return
				}
				observations.Add(1)
				if !ready.Load() {
					http.Error(w, `{"error":{"code":404,"message":"operation not created"}}`, http.StatusNotFound)
					return
				}
				name, statement := database+"/operations/"+operation, sql
				if change == "wrong_operation" {
					name += "_other"
				}
				if change == "wrong_statement" {
					statement = "DROP TABLE AnotherTable"
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"name": name, "metadata": map[string]any{"@type": "type.googleapis.com/google.spanner.admin.database.v1.UpdateDatabaseDdlMetadata", "database": database, "statements": []string{statement}}})
			}))
			t.Cleanup(server.Close)
			t.Logf("registered exclusive HTTP harness endpoint=%s", server.URL)
			observer, err := api.NewService(t.Context(), option.WithHTTPClient(server.Client()), option.WithEndpoint(server.URL+"/"), option.WithoutAuthentication())
			if err != nil {
				t.Fatal("construct unauthenticated local harness observer failed")
			}
			transport := &http.Transport{Proxy: nil}
			t.Cleanup(transport.CloseIdleConnections)
			client := &http.Client{Transport: transport, Timeout: 5 * time.Second}
			result, evidence := managedSpannerInterrupt(t.Context(), observer, database, operation, sql, func(ctx context.Context) error {
				for i, path := range []string{"/first", "/second"} {
					request, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+path, nil)
					if err != nil {
						return err
					}
					response, err := client.Do(request)
					if response != nil {
						_ = response.Body.Close()
					}
					if err != nil {
						return err
					}
					if i == 0 {
						if ctx.Err() != nil {
							return ctx.Err()
						}
						firstCompleted.Store(true)
						ready.Store(true)
					}
				}
				return ctx.Err()
			})
			if !firstCompleted.Load() || observations.Load() != 2 || !errors.Is(result, context.Canceled) {
				t.Fatalf("404 or callback cancellation boundary failed: first=%t observations=%d err=%v", firstCompleted.Load(), observations.Load(), result)
			}
			if (evidence == nil) != (change == "matching") {
				t.Fatalf("operation evidence classified incorrectly for %s: %v", change, evidence)
			}
		})
	}
}
