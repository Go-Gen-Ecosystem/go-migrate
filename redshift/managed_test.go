// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package redshift_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/cli"
	"github.com/go-gen-ecosystem/go-migrate/internal/config"
	native "github.com/go-gen-ecosystem/go-migrate/redshift"
)

type managedObject struct {
	id              int64
	created, marker string
}

type managedFixture struct {
	db                *sql.DB
	target            native.Target
	schemaID, ownerID int64
	objects           map[string]managedObject
}

func rsName(schema, name string) string { return `"` + schema + `"."` + name + `"` }

// TestManagedRedshiftConformance requires an existing, empty, exclusively owned
// gm_rs_test_* schema. It does not create AWS services, users, schemas or backups.
// Its exact-selection gate prevents ambient credentials from enabling a cloud
// mutation in the default suite. No managed result is implied by a skipped run.
func TestManagedRedshiftConformance(t *testing.T) {
	dsn := os.Getenv("GOMIGRATE_TEST_REDSHIFT_DSN")
	selection := flag.Lookup("test.run")
	exact := selection != nil && selection.Value.String() == "^TestManagedRedshiftConformance$"
	if exact && (dsn == "" || os.Getenv("GOMIGRATE_TEST_REDSHIFT_DISPOSABLE") != "1") {
		t.Fatal("exact managed proof requires GOMIGRATE_TEST_REDSHIFT_DSN and GOMIGRATE_TEST_REDSHIFT_DISPOSABLE=1; no managed evidence was obtained")
	}
	if !exact {
		t.Skip("managed writes require DISPOSABLE=1 and -run '^TestManagedRedshiftConformance$'")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	t.Cleanup(cancel)
	db, target, err := config.OpenRedshift(ctx, config.Database{Driver: config.RedshiftDriver, DSN: dsn})
	if err != nil {
		t.Fatal("open managed Redshift through production verified-TLS config failed")
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error("close managed pool failed")
		}
	})
	if !strings.HasPrefix(target.Schema, "gm_rs_test_") || len(target.Schema) < 20 {
		t.Fatal("managed fixture requires a private gm_rs_test_* schema")
	}
	f := &managedFixture{db: db, target: target, objects: make(map[string]managedObject)}
	f.verify(t, ctx)
	var count int
	if err = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname=$1`, target.Schema).Scan(&count); err != nil || count != 0 {
		t.Fatal("managed schema is not empty; no resources were created")
	}
	dir := t.TempDir()
	t.Logf("project=go-migrate owner=%s namespace=%s schema=%s source=%s objects=gomigrate_rs_control,gomigrate_rs_events,owned_events,owned_more termination=deferred identity-checked exact-object cleanup and pool close; no AWS resources created", t.Name(), target.Namespace, target.Schema, dir)
	t.Cleanup(func() { f.cleanup(t) })
	files := map[string]string{
		"1_events.up.sql":   `CREATE TABLE ` + target.Schema + `.owned_events(id INTEGER NOT NULL, message VARCHAR)`,
		"1_events.down.sql": `DROP TABLE ` + target.Schema + `.owned_events`,
		"2_more.up.sql":     `CREATE TABLE owned_more(id BIGINT NOT NULL)`,
		"2_more.down.sql":   `DROP TABLE owned_more`,
	}
	for name, data := range files {
		if err = os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
			t.Fatal("write private managed source failed")
		}
	}
	lookup := func(key string) (string, bool) {
		switch key {
		case "GOMIGRATE_DRIVER":
			return "redshift", true
		case "GOMIGRATE_DSN":
			return dsn, true
		}
		return "", false
	}
	run := func(args ...string) (bool, json.RawMessage, string) {
		t.Helper()
		var stdout, stderr bytes.Buffer
		code := cli.Run(ctx, "managed-source", append([]string{"--dir", dir, "--output", "json"}, args...), &stdout, &stderr, lookup)
		var envelope struct {
			OK    bool            `json:"ok"`
			Data  json.RawMessage `json:"data"`
			Error *struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		if stdout.Len() > 256<<10 || json.Unmarshal(stdout.Bytes(), &envelope) != nil || envelope.OK != (code == 0) {
			t.Fatal("managed CLI envelope/exit contract failed")
		}
		failure := ""
		if envelope.Error != nil {
			failure = envelope.Error.Code
		}
		return envelope.OK, envelope.Data, failure
	}
	if ok, _, _ := run("bootstrap"); !ok {
		t.Fatal("managed CLI bootstrap failed")
	}
	cat, err := native.ParseCatalog(os.DirFS(dir))
	if err != nil {
		t.Fatal("parse managed catalog failed")
	}
	runner, err := native.NewRunner(db, target, cat)
	if err != nil {
		t.Fatal("construct managed runner failed")
	}
	binding, err := runner.InspectBinding(ctx)
	if err != nil {
		t.Fatal("inspect managed bootstrap failed")
	}
	for _, name := range []string{"gomigrate_rs_control", "gomigrate_rs_events"} {
		f.capture(t, ctx, name, "gomigrate:redshift:v1:"+binding.Instance)
	}
	if err = runner.Initialize(ctx); err != nil {
		t.Fatal("healthy managed bootstrap was not idempotent")
	}
	up, err := runner.Plan(ctx, migrate.Up)
	if err != nil {
		t.Fatal("managed initial plan failed")
	}
	f.objects[up.Table] = managedObject{marker: "gomigrate:redshift:v1:" + up.Marker}
	ok, data, _ := run("up", "--dry-run")
	var preview struct {
		PlanID     string `json:"plan_id"`
		Migrations []struct {
			Statements []string `json:"statements"`
		} `json:"migrations"`
	}
	if !ok || json.Unmarshal(data, &preview) != nil || preview.PlanID != up.ID || len(preview.Migrations) != 1 || len(preview.Migrations[0].Statements) != 2 || preview.Migrations[0].Statements[0] != up.DDL || preview.Migrations[0].Statements[1] != up.MetadataSQL || !bytes.Contains(data, []byte(target.Namespace)) {
		t.Fatal("managed CLI preview omitted SQL or actual target binding")
	}
	if ok, _, code := run("up", "--expect-plan", strings.Repeat("0", 64)); ok || code != "plan_changed" {
		t.Fatal("managed CLI accepted wrong approval")
	}
	if ok, _, _ := run("up", "--expect-plan", up.ID); !ok {
		t.Fatal("managed CLI approved Up failed")
	}
	f.capture(t, ctx, up.Table, "gomigrate:redshift:v1:"+up.Marker)
	if _, err = db.ExecContext(ctx, `INSERT INTO `+rsName(target.Schema, up.Table)+` (id,message) VALUES (1,'managed-proof')`); err != nil {
		t.Fatal("independent managed data insert failed")
	}
	if _, found, err := runner.Receipt(ctx, up.ID); err != nil || !found {
		t.Fatal("managed Up receipt absent")
	}
	if ok, data, _ := run("receipt", "--plan-id", up.ID); !ok || !bytes.Contains(data, []byte(`"found":true`)) {
		t.Fatal("managed CLI receipt evidence failed")
	}
	if err = runner.Validate(ctx); err != nil {
		t.Fatal("managed physical validation failed")
	}
	second, err := runner.Plan(ctx, migrate.Up)
	if err != nil {
		t.Fatal("managed second plan failed")
	}
	f.objects[second.Table] = managedObject{marker: "gomigrate:redshift:v1:" + second.Marker}
	// This independent rehearsal proves managed DDL+COMMENT transaction
	// rollback after a real SQL constraint error. The default regression drives
	// the runner's own late-error path; no test trigger or product hook is added.
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal("begin managed rollback rehearsal failed")
	}
	func() {
		defer func() { _ = tx.Rollback() }()
		for _, q := range []string{second.DDL, second.MetadataSQL} {
			if _, err = tx.ExecContext(ctx, q); err != nil {
				t.Fatal("managed rollback rehearsal DDL failed")
			}
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO `+rsName(target.Schema, "gomigrate_rs_events")+` (seq,payload,hash) VALUES (-1,NULL,'invalid')`)
		if err == nil {
			t.Fatal("managed NOT NULL rejection was not enforced")
		}
	}()
	if f.exists(t, ctx, second.Table) {
		t.Fatal("managed DDL escaped late-error rollback")
	}
	f.historyCount(t, ctx, 1)
	newTarget := target
	newTarget.RestoreGeneration = strings.Repeat("b", 64)
	if newTarget.RestoreGeneration == target.RestoreGeneration {
		newTarget.RestoreGeneration = strings.Repeat("c", 64)
	}
	if _, err = runner.Rebind(ctx, binding, newTarget); err != nil {
		t.Fatal("managed generation rotation failed")
	}
	f.target = newTarget
	if _, err = runner.Execute(ctx, migrate.Up, second.ID); !errors.Is(err, native.ErrApprovalTarget) {
		t.Fatal("old managed generation accepted")
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal("rebuild managed target URI failed")
	}
	params := u.Query()
	params.Set("gomigrate_generation", newTarget.RestoreGeneration)
	u.RawQuery = params.Encode()
	dsn = u.String()
	db2, target2, err := config.OpenRedshift(ctx, config.Database{Driver: config.RedshiftDriver, DSN: dsn})
	if err != nil {
		t.Fatal("open second independent managed pool failed")
	}
	t.Cleanup(func() { _ = db2.Close() })
	fresh, err := native.NewRunner(db, newTarget, cat)
	if err != nil {
		t.Fatal("construct rotated managed runner failed")
	}
	competitor, err := native.NewRunner(db2, target2, cat)
	if err != nil {
		t.Fatal("construct independent managed runner failed")
	}
	if _, err = fresh.Execute(ctx, migrate.Up, second.ID); !errors.Is(err, migrate.ErrPlanChanged) {
		t.Fatal("stale managed approval accepted after rotation")
	}
	second, err = fresh.Plan(ctx, migrate.Up)
	if err != nil {
		t.Fatal("fresh managed plan failed")
	}
	f.objects[second.Table] = managedObject{marker: "gomigrate:redshift:v1:" + second.Marker}
	results := make(chan error, 2)
	for _, r := range []*native.Runner{fresh, competitor} {
		go func() { _, err := r.Execute(ctx, migrate.Up, second.ID); results <- err }()
	}
	wins := 0
	var competingError error
	for range 2 {
		err := <-results
		if err == nil {
			wins++
		} else if !errors.Is(err, migrate.ErrPlanChanged) {
			competingError = err
		}
	}
	if competingError != nil {
		t.Fatal("managed competing writer returned an unexpected error")
	}
	if wins != 1 {
		t.Fatal("managed server lock did not establish exactly one approval winner")
	}
	f.capture(t, ctx, second.Table, "gomigrate:redshift:v1:"+second.Marker)
	f.historyCount(t, ctx, 2)
	down, err := fresh.Plan(ctx, migrate.Down)
	if err != nil {
		t.Fatal("managed marked Down preview failed")
	}
	if _, err = fresh.Execute(ctx, migrate.Down, down.ID); err != nil {
		t.Fatal("managed marked Down failed")
	}
	if f.exists(t, ctx, second.Table) {
		t.Fatal("managed marked table survived approved Down")
	}
	f.historyCount(t, ctx, 3)
	down, err = fresh.Plan(ctx, migrate.Down)
	if err != nil {
		t.Fatal("managed replacement preview failed")
	}
	for _, q := range []string{down.DDL, up.DDL, `INSERT INTO ` + rsName(target.Schema, up.Table) + ` (id,message) VALUES (99,'independent-replacement')`} {
		if _, err = db.ExecContext(ctx, q); err != nil {
			t.Fatal("prepare owned managed replacement failed")
		}
	}
	f.capture(t, ctx, up.Table, "")
	if _, err = fresh.Execute(ctx, migrate.Down, down.ID); !errors.Is(err, native.ErrEvidence) {
		t.Fatal("managed unmarked replacement was accepted")
	}
	var rows int
	if err = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+rsName(target.Schema, up.Table)+` WHERE id=99 AND message='independent-replacement'`).Scan(&rows); err != nil || rows != 1 {
		t.Fatal("managed replacement data was not preserved")
	}
	f.historyCount(t, ctx, 3)
	t.Log("managed proof: production TLS config and CLI, atomic DDL/COMMENT rehearsal rollback, generation CAS, two independent pool writers, receipt persistence, marked Down and unmarked replacement preservation; no snapshot/restore or installed-release proof")
}

func (f *managedFixture) verify(t *testing.T, ctx context.Context) {
	t.Helper()
	var namespace, database, version string
	if err := f.db.QueryRowContext(ctx, `SELECT current_namespace::VARCHAR,current_database()::VARCHAR,version()`).Scan(&namespace, &database, &version); err != nil || namespace != f.target.Namespace || database != f.target.Database || !strings.Contains(version, "Redshift ") {
		t.Fatal("managed service/namespace/database identity mismatch")
	}
	var schemaID, ownerID, currentOwner int64
	if err := f.db.QueryRowContext(ctx, `SELECT oid::BIGINT,nspowner::BIGINT FROM pg_catalog.pg_namespace WHERE nspname=$1`, f.target.Schema).Scan(&schemaID, &ownerID); err != nil {
		t.Fatal("managed schema identity unavailable")
	}
	if err := f.db.QueryRowContext(ctx, `SELECT usesysid::BIGINT FROM pg_catalog.pg_user WHERE usename=current_user`).Scan(&currentOwner); err != nil || currentOwner != ownerID {
		t.Fatal("managed schema is not owned by the fixture principal")
	}
	var policyVisibility bool
	if err := f.db.QueryRowContext(ctx, `SELECT usesuper FROM pg_catalog.pg_user WHERE usename=current_user`).Scan(&policyVisibility); err != nil {
		t.Fatal("managed policy visibility unavailable")
	}
	if !policyVisibility {
		if err := f.db.QueryRowContext(ctx, `SELECT user_is_member_of(current_user,'sys:secadmin')`).Scan(&policyVisibility); err != nil || !policyVisibility {
			t.Fatal("managed Down conformance requires superuser or sys:secadmin policy visibility; no resources were created")
		}
	}
	if f.schemaID != 0 && (schemaID != f.schemaID || ownerID != f.ownerID) {
		t.Fatal("managed schema incarnation changed")
	}
	f.schemaID, f.ownerID = schemaID, ownerID
}

func (f *managedFixture) object(ctx context.Context, name string) (managedObject, error) {
	return f.objectAt(ctx, f.db, name)
}

type managedQueryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func (f *managedFixture) objectAt(ctx context.Context, q managedQueryer, name string) (managedObject, error) {
	var out managedObject
	err := q.QueryRowContext(ctx, `SELECT c.reloid::BIGINT,c.relcreationtime::VARCHAR(64),COALESCE(d.description,'') FROM pg_catalog.pg_class_info c JOIN pg_catalog.pg_namespace n ON n.oid=c.relnamespace LEFT JOIN pg_catalog.pg_description d ON d.objoid=c.reloid AND d.objsubid=0 AND d.classoid='pg_class'::regclass WHERE n.nspname=$1 AND c.relname=$2 AND c.relkind='r'`, f.target.Schema, name).Scan(&out.id, &out.created, &out.marker)
	return out, err
}
func (f *managedFixture) capture(t *testing.T, ctx context.Context, name, marker string) {
	t.Helper()
	o, err := f.object(ctx, name)
	if err != nil || o.marker != marker {
		t.Fatal("managed object ownership evidence mismatch")
	}
	f.objects[name] = o
}
func (f *managedFixture) exists(t *testing.T, ctx context.Context, name string) bool {
	t.Helper()
	_, err := f.object(ctx, name)
	if errors.Is(err, sql.ErrNoRows) {
		return false
	}
	if err != nil {
		t.Fatal("independent managed object lookup failed")
	}
	return true
}
func (f *managedFixture) historyCount(t *testing.T, ctx context.Context, want int) {
	t.Helper()
	var got int
	if err := f.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+rsName(f.target.Schema, "gomigrate_rs_events")).Scan(&got); err != nil || got != want {
		t.Fatal("independent managed history count mismatch")
	}
}

func (f *managedFixture) cleanup(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), time.Minute)
	defer cancel()
	var namespace, database string
	if err := f.db.QueryRowContext(ctx, `SELECT current_namespace::VARCHAR,current_database()::VARCHAR`).Scan(&namespace, &database); err != nil || namespace != f.target.Namespace || database != f.target.Database {
		t.Error("retained managed objects: cleanup target identity unavailable")
		return
	}
	var schemaID, ownerID int64
	if err := f.db.QueryRowContext(ctx, `SELECT oid::BIGINT,nspowner::BIGINT FROM pg_catalog.pg_namespace WHERE nspname=$1`, f.target.Schema).Scan(&schemaID, &ownerID); err != nil || schemaID != f.schemaID || ownerID != f.ownerID {
		t.Error("retained managed objects: cleanup schema identity changed")
		return
	}
	rows, err := f.db.QueryContext(ctx, `SELECT c.relname::VARCHAR FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname=$1`, f.target.Schema)
	if err != nil {
		t.Error("retained managed objects: cleanup inventory failed")
		return
	}
	var names []string
	for rows.Next() {
		var name string
		if err = rows.Scan(&name); err != nil {
			break
		}
		names = append(names, name)
	}
	err = errors.Join(err, rows.Err(), rows.Close())
	if err != nil {
		t.Error("retained managed objects: cleanup inventory incomplete")
		return
	}
	if len(names) == 0 {
		return
	}
	slices.Sort(names)
	// Lock before the cleanup snapshot and recheck every incarnation while
	// replacement/drop is excluded. A changed owner or unknown object is retained.
	tx, err := f.db.BeginTx(ctx, nil)
	if err != nil {
		t.Error("retained managed objects: cleanup transaction failed")
		return
	}
	defer func() { _ = tx.Rollback() }()
	lockNames := make([]string, len(names))
	for i, name := range names {
		if _, ok := f.objects[name]; !ok {
			t.Error("retained managed objects: unknown resource in exclusive schema")
			return
		}
		lockNames[i] = rsName(f.target.Schema, name)
	}
	if _, err = tx.ExecContext(ctx, "LOCK TABLE "+strings.Join(lockNames, ", ")); err != nil {
		t.Error("retained managed objects: cleanup lock failed")
		return
	}
	for _, name := range names {
		want, ok := f.objects[name]
		if !ok {
			t.Error("retained managed objects: unknown resource in exclusive schema")
			return
		}
		got, err := f.objectAt(ctx, tx, name)
		if err != nil || got.marker != want.marker || want.id != 0 && (got.id != want.id || got.created != want.created) {
			t.Error("retained managed objects: ownership evidence changed")
			return
		}
	}
	t.Logf("closing managed run: removing %d verified exact tables from owned schema %s; retaining pre-existing namespace/schema", len(names), f.target.Schema)
	// Drop application tables before the private history/control pair.
	for _, name := range []string{"owned_more", "owned_events", "gomigrate_rs_events", "gomigrate_rs_control"} {
		present := false
		for _, actual := range names {
			present = present || actual == name
		}
		if !present {
			continue
		}
		if _, err = tx.ExecContext(ctx, `DROP TABLE `+rsName(f.target.Schema, name)+` RESTRICT`); err != nil {
			t.Error("managed exact-resource cleanup failed; retained remainder")
			return
		}
	}
	if err = tx.Commit(); err != nil {
		t.Error("managed cleanup commit outcome unknown; inspect exact owned schema")
		return
	}
	var count int
	if err = f.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname=$1`, f.target.Schema).Scan(&count); err != nil || count != 0 {
		t.Error("managed cleanup did not restore the original empty schema")
	}
}
