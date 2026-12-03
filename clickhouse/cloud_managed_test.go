// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package clickhouse_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	native "github.com/go-gen-ecosystem/go-migrate/clickhouse"
	"github.com/go-gen-ecosystem/go-migrate/internal/config"
	"github.com/go-gen-ecosystem/go-migrate/internal/testfixture/managedcli"
)

const managedCloudTest = "TestManagedClickHouseCloudConformance"
const managedCloudHistory = "gomigrate_history"

var managedCloudDatabase = regexp.MustCompile(`^gm_ch_cloud_test_[a-z0-9]{12,48}$`)
var managedCloudUUID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

type managedCloudObject struct {
	UUID, Engine, EngineFull, Comment, CreateSQL string
}

type managedCloudFixture struct {
	db                                                *sql.DB
	target                                            native.CloudTarget
	database, databaseUUID, endpoint, expectedService string
	objects                                           map[string]managedCloudObject
	settled                                           bool
}

// TestManagedClickHouseCloudConformance is source-composition evidence on a real
// managed service. It creates no services, databases, accounts, roles or keys.
// The existing database must be empty and exclusively reserved for this run;
// unrelated write admissions must stay fenced through teardown. Vendor-verified
// TLS and live Shared catalog/UUID observations are distinct from the service ID
// supplied by the operator. No Cloud control-plane identity lookup is implied.
func TestManagedClickHouseCloudConformance(t *testing.T) {
	selection := flag.Lookup("test.run")
	exact := selection != nil && selection.Value.String() == "^"+managedCloudTest+"$"
	if !exact {
		t.Skip("managed Cloud writes require exact -run '^TestManagedClickHouseCloudConformance$'; default suite does not contact Cloud")
	}
	dsn := os.Getenv("GOMIGRATE_TEST_CLICKHOUSE_CLOUD_DSN")
	if dsn == "" || os.Getenv("GOMIGRATE_TEST_CLICKHOUSE_CLOUD_DISPOSABLE") != "1" || os.Getenv("GOMIGRATE_TEST_CLICKHOUSE_CLOUD_FENCED") != "1" {
		t.Fatal("exact managed proof requires GOMIGRATE_TEST_CLICKHOUSE_CLOUD_DSN, DISPOSABLE=1 and FENCED=1; no managed evidence was obtained")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	t.Cleanup(cancel)
	db, target, err := config.OpenClickHouseCloud(ctx, config.Database{Driver: config.ClickHouseCloudDriver, DSN: dsn})
	if err != nil {
		t.Fatal("open managed Cloud production verified-TLS configuration failed")
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error("close managed Cloud observation pool failed")
		}
	})
	if !managedCloudDatabase.MatchString(target.Database) {
		t.Fatal("managed Cloud fixture requires an existing exclusive gm_ch_cloud_test_<12..48 lowercase letters/digits> database")
	}
	f := &managedCloudFixture{db: db, target: target, database: target.Database, endpoint: target.Endpoint, expectedService: target.ServiceID, objects: make(map[string]managedCloudObject), settled: true}
	f.databaseUUID = f.identity(t, ctx)
	if objects, err := f.snapshot(ctx); err != nil || len(objects) != 0 {
		t.Fatal("managed Cloud database is not empty; no resources were created")
	}
	dir := t.TempDir()
	t.Logf("project=go-migrate owner=%s source=%s endpoint=%s expected_service_id=%s observed_database_uuid=%s database=%s resources=gomigrate_history,cloud_owned_first,cloud_owned_second termination=drain both reviewers, retain unresolved outcomes, verify UUID/definition/comment under exclusive admission before exact table cleanup; pre-existing database/service retained", t.Name(), dir, f.endpoint, f.expectedService, f.databaseUUID, f.database)
	t.Cleanup(func() { f.cleanup(t) })
	files := map[string]string{
		"1_first.up.sql":    "CREATE TABLE " + f.database + ".cloud_owned_first (id UInt64, message String) ENGINE = MergeTree ORDER BY id",
		"1_first.down.sql":  "DROP TABLE " + f.database + ".cloud_owned_first",
		"2_second.up.sql":   "CREATE TABLE " + f.database + ".cloud_owned_second (id UInt64) ENGINE = MergeTree ORDER BY id",
		"2_second.down.sql": "DROP TABLE " + f.database + ".cloud_owned_second",
	}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
			t.Fatal("write private managed Cloud migration source failed")
		}
	}
	run := func(args ...string) (managedcli.Envelope, error) {
		return managedcli.Run(ctx, config.ClickHouseCloudDriver, dsn, dir, args...)
	}
	f.settled = false
	bootstrap, err := run("bootstrap")
	if err != nil || !bootstrap.OK {
		t.Fatal("managed Cloud CLI bootstrap failed; inspect retained resources")
	}
	runner, err := native.NewCloudRunner(db, target, os.DirFS(dir))
	if err != nil {
		t.Fatal("construct managed Cloud public runner failed")
	}
	if claim, err := runner.InspectClaim(ctx); err != nil || claim != nil {
		t.Fatal("managed Cloud bootstrap did not establish a clean journal")
	}
	control, err := f.snapshot(ctx)
	if err != nil || len(control) != 1 {
		t.Fatal("managed Cloud bootstrap created an unexpected object set")
	}
	history, ok := control[managedCloudHistory]
	path := "/gomigrate/cloud/" + strings.ReplaceAll(f.databaseUUID, "-", "") + "/history"
	if !ok || history.Engine != "KeeperMap" || history.Comment != "gomigrate_cloud_journal_v1" || !strings.Contains(history.EngineFull, path) {
		t.Fatal("managed Cloud control engine, marker or canonical KeeperMap path differs")
	}
	f.objects[managedCloudHistory] = history
	f.controlSchema(t, ctx)
	f.settled = true
	f.journal(t, ctx, 1, target.ServiceID, target.RestoreGeneration)
	before := f.mustSnapshot(t, ctx)
	if err := runner.Initialize(ctx); err != nil || !reflect.DeepEqual(before, f.mustSnapshot(t, ctx)) {
		t.Fatal("healthy managed Cloud bootstrap changed control identity")
	}
	first, err := runner.Plan(ctx, migrate.Up)
	if err != nil || first.Binding.DatabaseUUID != f.databaseUUID || first.Binding.Target != target || first.Table != "cloud_owned_first" || first.TableUUID == "" || first.Marker == "" {
		t.Fatal("managed Cloud plan lacks the live database and operation evidence")
	}
	for range 2 {
		preview, err := run("up", "--dry-run", "--sql")
		if err != nil || !preview.OK {
			t.Fatal("managed Cloud CLI reviewer preview failed")
		}
		var plan struct {
			PlanID     string `json:"plan_id"`
			Migrations []struct {
				Statements []string `json:"statements"`
			} `json:"migrations"`
		}
		if json.Unmarshal(preview.Data, &plan) != nil || plan.PlanID != first.ID || len(plan.Migrations) != 1 || len(plan.Migrations[0].Statements) != 1 || plan.Migrations[0].Statements[0] != first.SQL || !bytes.Contains(preview.Data, []byte(f.databaseUUID)) {
			t.Fatal("managed Cloud reviewer did not receive the exact SQL/UUID-bound plan")
		}
	}
	wrong, err := run("up", "--expect-plan", strings.Repeat("0", 64))
	if err != nil || wrong.OK || wrong.Error == nil || wrong.Error.Code != "plan_changed" {
		t.Fatal("managed Cloud CLI accepted a foreign approval")
	}
	f.journal(t, ctx, 1, target.ServiceID, target.RestoreGeneration)
	// Each CLI invocation independently opens the production verified-TLS pool.
	// Both reviewers approve the same revision; drain both before any failure or
	// cleanup so one cannot continue dispatching behind teardown.
	type result struct {
		envelope managedcli.Envelope
		err      error
	}
	results := make(chan result, 2)
	f.settled = false
	for range 2 {
		go func() { env, err := run("up", "--expect-plan", first.ID); results <- result{env, err} }()
	}
	winners := 0
	var loserCode string
	var loserCodes []string
	var unexpected bool
	for range 2 {
		r := <-results
		if r.err != nil {
			unexpected = true
			continue
		}
		if r.envelope.OK {
			winners++
			continue
		}
		if r.envelope.Error == nil {
			unexpected = true
			continue
		}
		loserCode = r.envelope.Error.Code
		loserCodes = r.envelope.Error.Codes
	}
	if unexpected || winners != 1 || !managedCloudLoser(loserCode, loserCodes) {
		t.Fatal("managed Cloud competing reviewers did not establish exactly one approved writer; inspect retained resources")
	}
	claim, err := runner.InspectClaim(ctx)
	if err != nil || claim != nil {
		t.Fatal("managed Cloud competing write left an unresolved claim")
	}
	receipt, err := runner.Receipt(ctx, first.ID)
	if err != nil || receipt.TableUUID != first.TableUUID || receipt.Marker != first.Marker || receipt.Binding.DatabaseUUID != f.databaseUUID {
		t.Fatal("managed Cloud positive receipt differs from the reviewed operation")
	}
	f.capture(t, ctx, first.Table, first.TableUUID, first.Marker)
	f.settled = true
	f.journal(t, ctx, 3, target.ServiceID, target.RestoreGeneration)
	positive, err := run("receipt", "--plan-id", first.ID)
	var observed struct {
		Found        bool   `json:"found"`
		Inconclusive bool   `json:"inconclusive"`
		PlanID       string `json:"plan_id"`
	}
	if err != nil || !positive.OK || json.Unmarshal(positive.Data, &observed) != nil || !observed.Found || observed.Inconclusive || observed.PlanID != first.ID {
		t.Fatal("managed Cloud CLI positive receipt did not identify the approved plan")
	}
	if _, err = runner.Receipt(ctx, strings.Repeat("0", 64)); !errors.Is(err, native.ErrCloudReceiptMissing) {
		t.Fatal("managed Cloud absence was incorrectly certified as a receipt")
	}
	if _, err := db.ExecContext(ctx, "INSERT INTO "+managedCloudName(f.database, first.Table)+" (id,message) VALUES (1,'managed-cloud-proof') SETTINGS async_insert=0"); err != nil {
		t.Fatal("independent managed Cloud row insert failed")
	}
	var rows uint64
	if err := db.QueryRowContext(ctx, "SELECT count() FROM "+managedCloudName(f.database, first.Table)+" WHERE id=1 AND message='managed-cloud-proof'").Scan(&rows); err != nil || rows != 1 {
		t.Fatal("independent managed Cloud table data was not observed")
	}
	if err := runner.Validate(ctx); err != nil {
		t.Fatal("managed Cloud physical validation failed")
	}
	reused, err := run("up", "--expect-plan", first.ID)
	if err != nil || reused.OK || reused.Error == nil || reused.Error.Code != "plan_changed" {
		t.Fatal("managed Cloud CLI reused a consumed approval")
	}
	f.journal(t, ctx, 3, target.ServiceID, target.RestoreGeneration)
	before = f.mustSnapshot(t, ctx)
	if _, err := runner.Plan(ctx, migrate.Down); !errors.Is(err, migrate.ErrIrreversible) {
		t.Fatal("managed Cloud advertised unsupported automatic rollback")
	}
	if _, err := runner.Execute(ctx, migrate.Down, first.ID); !errors.Is(err, migrate.ErrIrreversible) {
		t.Fatal("managed Cloud attempted a DROP dispatch")
	}
	refused, err := run("down", "--steps", "1", "--expect-plan", first.ID)
	if err != nil || refused.OK || refused.Error == nil || refused.Error.Code != "irreversible" {
		t.Fatal("managed Cloud CLI advertised an unsupported automatic DROP")
	}
	if !reflect.DeepEqual(before, f.mustSnapshot(t, ctx)) {
		t.Fatal("managed Cloud rollback refusal changed table evidence")
	}
	// Resume a clean journal must be observation-only, preserving physical and
	// durable history evidence. Ambiguous-response injection is covered by the
	// default production-path suite; this does not claim a hosted network fault.
	if err := runner.Resume(ctx); err != nil {
		t.Fatal("managed Cloud clean recovery inspection failed")
	}
	f.journal(t, ctx, 3, target.ServiceID, target.RestoreGeneration)
	if !reflect.DeepEqual(before, f.mustSnapshot(t, ctx)) {
		t.Fatal("managed Cloud recovery inspection redispatched DDL")
	}
	t.Logf("managed Cloud source proof: vendor-verified TLS endpoint=%s; operator_expected_service=%s; live Shared database UUID=%s; SharedMergeTree UUID=%s; same-review winners=%d loser=%s; immutable genesis/claim/complete rows=3; row preserved; Down refused; no Cloud control-plane identity, restore, network-fault or installed-release proof", f.endpoint, f.expectedService, f.databaseUUID, first.TableUUID, winners, loserCode)
}

func managedCloudLoser(code string, codes []string) bool {
	if code == "plan_changed" || code == "clickhouse_journal_conflict" || code == "clickhouse_cloud_unresolved" {
		return true
	}
	return code == "dirty" && slices.Contains(codes, "clickhouse_cloud_unresolved")
}

func managedCloudName(database, name string) string { return "`" + database + "`.`" + name + "`" }

func (f *managedCloudFixture) identity(t *testing.T, ctx context.Context) string {
	t.Helper()
	var current, version, engine, uuid string
	if err := f.db.QueryRowContext(ctx, "SELECT currentDatabase(),version()").Scan(&current, &version); err != nil || current != f.database || version == "" {
		t.Fatal("managed Cloud live protocol/database identity unavailable")
	}
	if err := f.db.QueryRowContext(ctx, "SELECT engine,toString(uuid) FROM system.databases WHERE name=?", f.database).Scan(&engine, &uuid); err != nil || engine != "Shared" || !managedCloudUUID.MatchString(uuid) || uuid == "00000000-0000-0000-0000-000000000000" {
		t.Fatal("managed Cloud fixture requires an actual Shared catalog with a nonzero live database UUID")
	}
	if f.databaseUUID != "" && uuid != f.databaseUUID {
		t.Fatal("managed Cloud database incarnation changed")
	}
	return uuid
}

func (f *managedCloudFixture) snapshot(ctx context.Context) (map[string]managedCloudObject, error) {
	rows, err := f.db.QueryContext(ctx, "SELECT name,toString(uuid),engine,engine_full,comment,create_table_query FROM system.tables WHERE database=? ORDER BY name", f.database)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	objects := make(map[string]managedCloudObject)
	for rows.Next() {
		var name string
		var o managedCloudObject
		if err = rows.Scan(&name, &o.UUID, &o.Engine, &o.EngineFull, &o.Comment, &o.CreateSQL); err != nil {
			return nil, err
		}
		if _, duplicate := objects[name]; duplicate || !managedCloudUUID.MatchString(o.UUID) || o.UUID == "00000000-0000-0000-0000-000000000000" {
			return nil, errors.New("invalid managed Cloud object evidence")
		}
		objects[name] = o
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if err = rows.Close(); err != nil {
		return nil, err
	}
	return objects, nil
}

func (f *managedCloudFixture) mustSnapshot(t *testing.T, ctx context.Context) map[string]managedCloudObject {
	t.Helper()
	objects, err := f.snapshot(ctx)
	if err != nil {
		t.Fatal("managed Cloud metadata snapshot failed")
	}
	return objects
}

func (f *managedCloudFixture) capture(t *testing.T, ctx context.Context, name, uuid, marker string) {
	t.Helper()
	objects := f.mustSnapshot(t, ctx)
	o, ok := objects[name]
	if !ok || o.UUID != uuid || o.Comment != marker || o.Engine != "SharedMergeTree" {
		t.Fatal("managed Cloud application UUID/marker/actual SharedMergeTree evidence differs")
	}
	for existing := range objects {
		if existing != name && existing != managedCloudHistory {
			t.Fatal("managed Cloud execution created an unexpected object")
		}
	}
	f.objects[name] = o
}

func (f *managedCloudFixture) controlSchema(t *testing.T, ctx context.Context) {
	t.Helper()
	rows, err := f.db.QueryContext(ctx, "SELECT name,type,default_kind,default_expression FROM system.columns WHERE database=? AND table=? ORDER BY position", f.database, managedCloudHistory)
	if err != nil {
		t.Fatal("managed Cloud control schema unavailable")
	}
	defer func() { _ = rows.Close() }()
	want := [][2]string{{"revision", "UInt64"}, {"payload", "String"}}
	i := 0
	for rows.Next() {
		var name, kind, defaultKind, expression string
		if err = rows.Scan(&name, &kind, &defaultKind, &expression); err != nil || i >= len(want) || name != want[i][0] || kind != want[i][1] || defaultKind != "" || expression != "" {
			t.Fatal("managed Cloud control schema differs from the production coordinator")
		}
		i++
	}
	if err = rows.Err(); err != nil || i != len(want) {
		t.Fatal("managed Cloud control schema was incomplete")
	}
}

func (f *managedCloudFixture) journal(t *testing.T, ctx context.Context, want int, service, generation string) {
	t.Helper()
	rows, err := f.db.QueryContext(ctx, "SELECT revision,payload FROM "+managedCloudName(f.database, managedCloudHistory)+" ORDER BY revision")
	if err != nil {
		t.Fatal("independent managed Cloud journal read failed")
	}
	defer func() { _ = rows.Close() }()
	i := 0
	for rows.Next() {
		var revision uint64
		var payload string
		if err = rows.Scan(&revision, &payload); err != nil || revision != uint64(i) || len(payload) > 8192 {
			t.Fatal("managed Cloud journal has noncontiguous or malformed revision evidence")
		}
		var event struct {
			Kind     string `json:"kind"`
			Revision uint64 `json:"revision"`
			Binding  struct {
				Target struct {
					Service    string `json:"service_id"`
					Generation string `json:"restore_generation"`
				} `json:"target"`
				DatabaseUUID string `json:"database_uuid"`
			} `json:"binding"`
		}
		if json.Unmarshal([]byte(payload), &event) != nil || event.Revision != revision || event.Binding.Target.Service != service || event.Binding.Target.Generation != generation || event.Binding.DatabaseUUID != f.databaseUUID {
			t.Fatal("managed Cloud journal target evidence differs")
		}
		kind := "genesis"
		if i > 0 {
			kind = "claim"
			if i%2 == 0 {
				kind = "complete"
			}
		}
		if event.Kind != kind {
			t.Fatal("managed Cloud journal claim/completion sequence differs")
		}
		i++
	}
	if err = rows.Err(); err != nil || i != want {
		t.Fatal("managed Cloud immutable journal count differs")
	}
}

func (f *managedCloudFixture) cleanup(t *testing.T) {
	if !f.settled {
		t.Error("retained managed Cloud resources: dispatch/claim outcome was not conclusively settled; inspect exact database before cleanup")
		return
	}
	if os.Getenv("GOMIGRATE_TEST_CLICKHOUSE_CLOUD_FENCED") != "1" {
		t.Error("retained managed Cloud resources: exclusive admission fence no longer confirmed")
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), time.Minute)
	defer cancel()
	var current, engine, uuid string
	if err := f.db.QueryRowContext(ctx, "SELECT currentDatabase()").Scan(&current); err != nil || current != f.database {
		t.Error("retained managed Cloud resources: database route unavailable")
		return
	}
	if err := f.db.QueryRowContext(ctx, "SELECT engine,toString(uuid) FROM system.databases WHERE name=?", f.database).Scan(&engine, &uuid); err != nil || engine != "Shared" || uuid != f.databaseUUID {
		t.Error("retained managed Cloud resources: database incarnation changed")
		return
	}
	observer, err := native.NewCloudRunner(f.db, f.target, nil)
	if err != nil {
		t.Error("retained managed Cloud resources: cannot construct binding observer")
		return
	}
	if claim, err := observer.InspectClaim(ctx); err != nil || claim != nil {
		t.Error("retained managed Cloud resources: journal binding or pending dispatch cannot be ruled out")
		return
	}
	objects, err := f.snapshot(ctx)
	if err != nil || !reflect.DeepEqual(objects, f.objects) {
		t.Error("retained managed Cloud resources: object inventory/UUID/definition/marker ownership changed")
		return
	}
	t.Logf("closing managed Cloud run: deleting %d exact positively owned tables with unrelated admissions fenced; retaining database UUID=%s and service", len(objects), f.databaseUUID)
	for _, name := range []string{"cloud_owned_second", "cloud_owned_first", managedCloudHistory} {
		want, present := objects[name]
		if !present {
			continue
		}
		if err := f.db.QueryRowContext(ctx, "SELECT engine,toString(uuid) FROM system.databases WHERE name=?", f.database).Scan(&engine, &uuid); err != nil || engine != "Shared" || uuid != f.databaseUUID {
			t.Error("retained managed Cloud resources: immediate database incarnation check failed")
			return
		}
		// The operator's exclusive admission fence closes the otherwise unsafe
		// gap between this identity check and ClickHouse's name-only DROP.
		current, err := f.snapshot(ctx)
		if err != nil || current[name] != want {
			t.Error("retained managed Cloud resources: immediate cleanup ownership check failed")
			return
		}
		if _, err = f.db.ExecContext(ctx, "DROP TABLE "+managedCloudName(f.database, name)+" SYNC"); err != nil {
			t.Error("managed Cloud exact table cleanup outcome uncertain; inspect retained remainder")
			return
		}
	}
	remaining, err := f.snapshot(ctx)
	if err != nil || len(remaining) != 0 {
		t.Error("managed Cloud cleanup did not restore the original empty database")
	}
}
