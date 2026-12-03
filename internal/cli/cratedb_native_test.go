// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cli

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/cratedb"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

const crateCLITable = "CLIEvents"

type crateCLIFixture struct {
	db     *sql.DB
	schema string
	env    map[string]string
}

func (f crateCLIFixture) table(name string) string {
	return ysqlCLIQuote(f.schema) + "." + ysqlCLIQuote(name)
}

func crateCLIOpen(t *testing.T) crateCLIFixture {
	t.Helper()
	dsn := os.Getenv("GOMIGRATE_TEST_CRATEDB_DSN")
	if dsn == "" {
		t.Skip("GOMIGRATE_TEST_CRATEDB_DSN not set for the owned local fixture")
	}
	if os.Getenv("GOMIGRATE_TEST_CRATEDB_DISPOSABLE") != "1" {
		t.Fatal("CrateDB CLI proof requires GOMIGRATE_TEST_CRATEDB_DISPOSABLE=1")
	}
	u, err := url.Parse(dsn)
	loopback := func(host string) bool {
		ip := net.ParseIP(host)
		return ip != nil && ip.IsLoopback()
	}
	if err != nil || u.Opaque != "" || u.Fragment != "" || (u.Scheme != "postgres" && u.Scheme != "postgresql") || !loopback(u.Hostname()) {
		t.Fatal("CrateDB CLI proof requires an explicit PostgreSQL numeric-loopback URI")
	}
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil || cfg.Database == "" || !loopback(cfg.Host) {
		t.Fatal("CrateDB CLI proof requires an explicit schema on numeric loopback")
	}
	allowed := map[string]bool{net.JoinHostPort(cfg.Host, strconv.Itoa(int(cfg.Port))): true}
	for _, fallback := range cfg.Fallbacks {
		if !loopback(fallback.Host) {
			t.Fatal("CrateDB CLI proof refuses non-loopback fallback routes")
		}
		allowed[net.JoinHostPort(fallback.Host, strconv.Itoa(int(fallback.Port)))] = true
	}
	dialer := net.Dialer{Timeout: 5 * time.Second}
	cfg.DialFunc = func(ctx context.Context, network, address string) (net.Conn, error) {
		if network != "tcp" || !allowed[address] {
			return nil, errors.New("CrateDB CLI fixture refused an unregistered route")
		}
		return dialer.DialContext(ctx, network, address)
	}
	t.Logf("project=go-migrate owner=%s run=CrateDB CLI native resource=private SQL pool; termination=close pool after owned schema cleanup", t.Name())
	db := sql.OpenDB(stdlib.GetConnector(*cfg))
	db.SetMaxOpenConns(3)
	db.SetMaxIdleConns(3)
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error("close owned CrateDB CLI pool")
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	var version, database, defaultSchema string
	if err := db.QueryRowContext(ctx, "SELECT version(),current_database(),current_schema()").Scan(&version, &database, &defaultSchema); err != nil || !strings.HasPrefix(version, "CrateDB ") || database != "crate" || defaultSchema != cfg.Database {
		t.Fatal("cannot certify selected local CrateDB CLI fixture")
	}
	owner := nativeCHToken(t)
	f := crateCLIFixture{db: db, schema: "GMCLI_Crate_" + owner}
	u.Scheme = "cratedb"
	q := u.Query()
	q.Set("gomigrate_schema", f.schema)
	u.RawQuery = q.Encode()
	f.env = map[string]string{"GOMIGRATE_DRIVER": "cratedb", "GOMIGRATE_DSN": u.String(), "GOMIGRATE_DIR": "migrations"}
	t.Logf("project=go-migrate owner=%s run=%s resource=implicit schema %s with fixture_owner/gomigrate_control/%s; termination=verify ownership token/storage, exact table allowlist, owner last, confirm schema absent", t.Name(), owner, f.schema, crateCLITable)
	var count int
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM information_schema.schemata WHERE schema_name=$1", f.schema).Scan(&count); err != nil || count != 0 {
		t.Fatal("private CrateDB CLI schema is not proven absent")
	}
	// The production observer verifies one node, superuser visibility, and the
	// selected target before the first fixture mutation.
	f.inspect(t, "fixture_owner", cratedb.Absent)
	var marker cratedb.TableEvidence
	created, marked := false, false
	t.Cleanup(func() {
		if !created {
			return
		}
		t.Logf("ending owned CrateDB CLI schema %s after identity revalidation", f.schema)
		clean, stop := context.WithTimeout(context.Background(), 30*time.Second)
		defer stop()
		actual, err := cratedb.InspectTable(clean, db, f.schema, "fixture_owner")
		if !marked || err != nil || actual.State != cratedb.Present || actual.StorageID != marker.StorageID || actual.Fingerprint != marker.Fingerprint {
			t.Error("CrateDB CLI cleanup retained changed or unverified owner table")
			return
		}
		var value string
		if err := db.QueryRowContext(clean, "SELECT count(*),min(owner) FROM "+f.table("fixture_owner")).Scan(&count, &value); err != nil || count != 1 || value != owner {
			t.Error("CrateDB CLI cleanup retained changed ownership token")
			return
		}
		rows, err := db.QueryContext(clean, "SELECT table_name,table_type FROM information_schema.tables WHERE table_schema=$1 ORDER BY table_name", f.schema)
		if err != nil {
			t.Error("CrateDB CLI cleanup cannot enumerate private schema")
			return
		}
		var names []string
		valid := true
		for rows.Next() {
			var name, kind string
			if rows.Scan(&name, &kind) != nil {
				valid = false
				break
			}
			valid = valid && kind == "BASE TABLE" && (name == "fixture_owner" || name == "gomigrate_control" || name == crateCLITable)
			names = append(names, name)
		}
		rowsErr, closeErr := rows.Err(), rows.Close()
		if !valid || rowsErr != nil || closeErr != nil {
			t.Error("CrateDB CLI cleanup refuses unexpected or incomplete inventory")
			return
		}
		for _, name := range names {
			if name == "fixture_owner" {
				continue
			}
			if _, err := db.ExecContext(clean, "DROP TABLE "+f.table(name)); err != nil {
				t.Error("drop verified owned CrateDB CLI table")
				return
			}
			if err := db.QueryRowContext(clean, "SELECT count(*) FROM information_schema.tables WHERE table_schema=$1 AND table_name=$2", f.schema, name).Scan(&count); err != nil || count != 0 {
				t.Error("CrateDB CLI cleanup cannot confirm table absence")
				return
			}
		}
		if _, err := db.ExecContext(clean, "DROP TABLE "+f.table("fixture_owner")); err != nil {
			t.Error("drop verified owned CrateDB CLI owner table")
			return
		}
		if err := db.QueryRowContext(clean, "SELECT count(*) FROM information_schema.schemata WHERE schema_name=$1", f.schema).Scan(&count); err != nil || count != 0 {
			t.Error("CrateDB CLI cleanup cannot confirm schema absence")
		}
	})
	if _, err := db.ExecContext(ctx, "CREATE TABLE "+f.table("fixture_owner")+" (owner TEXT PRIMARY KEY)"); err != nil {
		t.Fatal("create private CrateDB CLI owner table")
	}
	created = true
	if _, err := db.ExecContext(ctx, "INSERT INTO "+f.table("fixture_owner")+" (owner) VALUES ($1)", owner); err != nil {
		t.Fatal("write private CrateDB CLI ownership token")
	}
	if _, err := db.ExecContext(ctx, "REFRESH TABLE "+f.table("fixture_owner")); err != nil {
		t.Fatal("refresh private CrateDB CLI owner table")
	}
	marker, err = cratedb.InspectTable(ctx, db, f.schema, "fixture_owner")
	if err != nil || marker.State != cratedb.Present || marker.StorageID == "" {
		t.Fatal("record private CrateDB CLI ownership identity")
	}
	marked = true
	return f
}

func crateCLIFiles(t *testing.T) {
	t.Helper()
	ysqlCLIFiles(t) // Generic paired SQL source and private temporary directory.
}

func crateCLISuccess(t *testing.T, env map[string]string, args ...string) testEnvelope {
	t.Helper()
	e, code := ysqlCLIRun(t, env, args...) // Shared real Run entrypoint and secret-redaction checks.
	if code != ExitOK || !e.OK {
		t.Fatalf("native CrateDB CLI failed exit=%d error=%+v", code, e.Error)
	}
	return e
}

func (f crateCLIFixture) plan(t *testing.T, dir migrate.Direction) (string, string) {
	t.Helper()
	catalog, err := cratedb.ParseCatalog(os.DirFS("migrations"))
	if err != nil {
		t.Fatal(err)
	}
	runner, err := cratedb.NewRunner(f.db, f.schema, catalog)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := runner.Plan(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	id := neoCLIPreview(t, crateCLISuccess(t, f.env, dir.String(), "--dry-run"), plan.SQL)
	if id != plan.ID {
		t.Fatal("CrateDB CLI and public runner disagree on exact plan")
	}
	return id, plan.SQL
}

func (f crateCLIFixture) inspect(t *testing.T, table string, want cratedb.ObservationState) cratedb.TableEvidence {
	t.Helper()
	e, err := cratedb.InspectTable(t.Context(), f.db, f.schema, table)
	if err != nil || e.State != want {
		t.Fatalf("independent CrateDB CLI table observation state=%d wanted=%d err=%v", e.State, want, err)
	}
	return e
}

// The public application observer intentionally excludes the protected control
// name. Read its actual catalog/storage identity independently instead.
func (f crateCLIFixture) controlStorage(t *testing.T, present bool) cratedb.StoragePartitionID {
	t.Helper()
	var tables, shards int
	if err := f.db.QueryRowContext(t.Context(), "SELECT count(*) FROM information_schema.tables WHERE table_schema=$1 AND table_name='gomigrate_control' AND table_type='BASE TABLE'", f.schema).Scan(&tables); err != nil {
		t.Fatal("independent CrateDB CLI coordinator catalog observation")
	}
	var minimum, maximum sql.NullString
	if err := f.db.QueryRowContext(t.Context(), "SELECT count(*),min(partition_uuid),max(partition_uuid) FROM sys.shards WHERE schema_name=$1 AND table_name='gomigrate_control' AND primary", f.schema).Scan(&shards, &minimum, &maximum); err != nil {
		t.Fatal("independent CrateDB CLI coordinator storage observation")
	}
	if !present {
		if tables != 0 || shards != 0 || minimum.Valid || maximum.Valid {
			t.Fatal("uninitialized CrateDB CLI coordinator is not physically absent")
		}
		return ""
	}
	if tables != 1 || shards != 1 || !minimum.Valid || !maximum.Valid || minimum.String == "" || minimum.String != maximum.String {
		t.Fatal("CrateDB CLI coordinator lacks one actual storage incarnation")
	}
	return cratedb.StoragePartitionID(minimum.String)
}

func (f crateCLIFixture) journal(t *testing.T) [32]byte {
	t.Helper()
	var seq, term, revision int64
	var payload, target, incarnation string
	if err := f.db.QueryRowContext(t.Context(), "SELECT _seq_no,_primary_term,revision,payload,target,incarnation FROM "+f.table("gomigrate_control")+" WHERE slot=1").Scan(&seq, &term, &revision, &payload, &target, &incarnation); err != nil {
		t.Fatal("independent CrateDB CLI journal read")
	}
	raw, err := json.Marshal([]any{seq, term, revision, payload, target, incarnation})
	if err != nil {
		t.Fatal(err)
	}
	return sha256.Sum256(raw)
}

func (f crateCLIFixture) history(t *testing.T, count int, object cratedb.TableEvidence) {
	t.Helper()
	var raw []byte
	if err := f.db.QueryRowContext(t.Context(), "SELECT payload FROM "+f.table("gomigrate_control")+" WHERE slot=1").Scan(&raw); err != nil {
		t.Fatal("inspect actual CrateDB CLI history")
	}
	var payload struct {
		Applied []struct {
			Version, Table, Checksum, Marker string
			Object                           struct {
				StorageID           cratedb.StoragePartitionID `json:"storage_id"`
				Fingerprint, Marker string
			}
		}
		Pending *json.RawMessage
	}
	if json.Unmarshal(raw, &payload) != nil || len(payload.Applied) != count || payload.Pending != nil {
		t.Fatal("CrateDB CLI history differs from clean result")
	}
	if count == 1 {
		catalog, err := cratedb.ParseCatalog(os.DirFS("migrations"))
		if err != nil {
			t.Fatal(err)
		}
		row := payload.Applied[0]
		if row.Version != "1" || row.Table != crateCLITable || row.Checksum != catalog.Migrations()[0].Checksum || row.Marker != object.PrimaryKeyConstraint || row.Object.StorageID != object.StorageID || row.Object.Fingerprint != object.Fingerprint || row.Object.Marker != row.Marker {
			t.Fatal("CrateDB CLI history lost source checksum or physical installation binding")
		}
	}
}

func TestCrateNativeCLIMCPOperatorRoundTrip(t *testing.T) {
	f := crateCLIOpen(t)
	crateCLIFiles(t)
	if e, code := ysqlCLIRun(t, f.env, "up", "--dry-run"); code != ExitError || e.Error == nil {
		t.Fatal("uninitialized CrateDB CLI plan failed open")
	}
	f.controlStorage(t, false)
	missing := "missing-native-source"
	crateCLISuccess(t, f.env, "--dir", missing, "bootstrap")
	control := f.controlStorage(t, true)
	before := f.journal(t)
	up, sqlUp := f.plan(t, migrate.Up)
	again, _ := f.plan(t, migrate.Up)
	if up != again || f.journal(t) != before {
		t.Fatal("read-only CrateDB CLI preview changed actual journal")
	}
	f.inspect(t, crateCLITable, cratedb.Absent)
	// The shared subprocess helper starts the actual CLI MCP stdio server with
	// only this explicit CrateDB environment; its historical name is immaterial.
	preview := ysqlCLIMCPProcess(t, f.env)
	neoCLINoOperatorTools(t, preview)
	ysqlCLIMCPPreview(t, preview, "plan", nil, up, sqlUp)
	ysqlCLIMCPPreview(t, preview, "apply", nil, up, sqlUp)
	nativeCHApprovalError(t, preview, "apply", approvalArgs(up), "operator_approval_required")
	self := approvalArgs(up)
	self["approve_apply"] = up
	if e, failed, _ := nativeCHCall(t, preview, "apply", self); !failed || e.OK {
		t.Fatal("CrateDB MCP client granted itself execution")
	}
	operator := ysqlCLIMCPProcess(t, f.env, "--approve-apply", up)
	nativeCHApprovalError(t, operator, "apply", approvalArgs(strings.Repeat("b", 64)), "operator_approval_required")
	if f.journal(t) != before {
		t.Fatal("CrateDB MCP refusal changed journal")
	}
	f.inspect(t, crateCLITable, cratedb.Absent)
	if e, failed, _ := nativeCHCall(t, operator, "apply", approvalArgs(up)); failed || !e.OK {
		t.Fatal("operator startup grant could not apply CrateDB migration")
	}
	nativeCHApprovalError(t, operator, "apply", approvalArgs(up), "operator_approval_required")
	app := f.inspect(t, crateCLITable, cratedb.Present)
	f.history(t, 1, app)
	if _, err := f.db.ExecContext(t.Context(), "INSERT INTO "+f.table(crateCLITable)+` (id,"Title",active) VALUES (7,'stdio applied',true)`); err != nil {
		t.Fatal("write independently acknowledged row in CLI-created CrateDB table")
	}
	var title string
	if err := f.db.QueryRowContext(t.Context(), "SELECT \"Title\" FROM "+f.table(crateCLITable)+" WHERE id=7").Scan(&title); err != nil || title != "stdio applied" {
		t.Fatal("read actual SQL data from CLI-created CrateDB table")
	}
	for _, tool := range []string{"status", "validate"} {
		if e, failed, _ := nativeCHCall(t, preview, tool, nil); failed || !e.OK {
			t.Fatal("CrateDB MCP readback failed")
		}
	}
	inspection := crateCLISuccess(t, f.env, "--dir", missing, "inspect-claim")
	var clean struct {
		Dirty bool
		Claim *json.RawMessage
	}
	if json.Unmarshal(inspection.Data, &clean) != nil || clean.Dirty || clean.Claim != nil {
		t.Fatal("source-free CrateDB inspection invented a pending claim")
	}
	down, sqlDown := f.plan(t, migrate.Down)
	ysqlCLIMCPPreview(t, preview, "plan", map[string]any{"direction": "down", "steps": 1}, down, sqlDown)
	ysqlCLIMCPPreview(t, preview, "rollback", map[string]any{"steps": 1}, down, sqlDown)
	nativeCHApprovalError(t, preview, "rollback", approvalArgs(down), "operator_approval_required")
	rollback := ysqlCLIMCPProcess(t, f.env, "--approve-rollback", down)
	if e, failed, _ := nativeCHCall(t, rollback, "rollback", approvalArgs(down)); failed || !e.OK {
		t.Fatal("operator startup grant could not roll back CrateDB migration")
	}
	nativeCHApprovalError(t, rollback, "rollback", approvalArgs(down), "operator_approval_required")
	f.inspect(t, crateCLITable, cratedb.Absent)
	if actual := f.controlStorage(t, true); actual != control {
		t.Fatal("CrateDB rollback replaced actual coordinator")
	}
	f.history(t, 0, cratedb.TableEvidence{})
	fresh, _ := f.plan(t, migrate.Up)
	if fresh == up {
		t.Fatal("CrateDB CLI approvals suffered Up/Down ABA")
	}
	before = f.journal(t)
	if e, code := ysqlCLIRun(t, f.env, "up", "--expect-plan", up); code != ExitError || e.Error == nil || e.Error.Code != "plan_changed" || f.journal(t) != before {
		t.Fatal("CrateDB CLI accepted stale approved plan")
	}
	crateCLISuccess(t, f.env, "up", "--expect-plan", fresh)
	f.history(t, 1, f.inspect(t, crateCLITable, cratedb.Present))
	final, _ := f.plan(t, migrate.Down)
	crateCLISuccess(t, f.env, "down", "--expect-plan", final)
	f.inspect(t, crateCLITable, cratedb.Absent)
	f.history(t, 0, cratedb.TableEvidence{})
}

func TestCrateNativeCLISourceFreeDirtyRecovery(t *testing.T) {
	f := crateCLIOpen(t)
	crateCLIFiles(t)
	missing := "missing-operator-catalog"
	crateCLISuccess(t, f.env, "--dir", missing, "bootstrap")
	planID, statement := f.plan(t, migrate.Up)
	catalog, err := cratedb.ParseCatalog(os.DirFS("migrations"))
	if err != nil {
		t.Fatal(err)
	}
	reserved, err := f.db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var cfg *pgx.ConnConfig
	err = reserved.Raw(func(raw any) error {
		cfg = raw.(*stdlib.Conn).Conn().Config().Copy()
		return nil
	})
	closeErr := reserved.Close()
	if err != nil || closeErr != nil || cfg == nil {
		t.Fatal("copy verified CrateDB CLI connection configuration")
	}
	// Reuse the generic real pgx fault: it executes only the reviewed statement
	// and loses its ACK. Recovery itself uses the production CLI and fresh pool.
	fault := &ysqlCLIReplyFault{Connector: stdlib.GetConnector(*cfg), statement: statement}
	t.Logf("project=go-migrate owner=%s run=%s resource=private ACK-loss SQL pool; termination=close pool before owned schema cleanup", t.Name(), f.schema)
	pool := sql.OpenDB(fault)
	t.Cleanup(func() {
		if err := pool.Close(); err != nil {
			t.Error("close private CrateDB ACK-loss pool")
		}
	})
	runner, err := cratedb.NewRunner(pool, f.schema, catalog)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runner.Execute(t.Context(), migrate.Up, planID); !errors.Is(err, migrate.ErrDirty) || !errors.Is(err, migrate.ErrCommitOutcomeUnknown) {
		t.Fatal("lost CrateDB DDL ACK did not preserve dirty claim")
	}
	app := f.inspect(t, crateCLITable, cratedb.Present)
	if _, err := f.db.ExecContext(t.Context(), "INSERT INTO "+f.table(crateCLITable)+` (id,"Title",active) VALUES (7,'recover without replay',true)`); err != nil {
		t.Fatal("write acknowledged CrateDB data before source-free recovery")
	}
	before := f.journal(t)
	inspection := crateCLISuccess(t, f.env, "--dir", missing, "inspect-claim")
	var inspected struct {
		Dirty bool
		Claim *struct {
			Token             string                     `json:"token"`
			PlanID            string                     `json:"plan_id"`
			SQL               string                     `json:"sql"`
			Marker            string                     `json:"marker"`
			ObservedStorageID cratedb.StoragePartitionID `json:"observed_storage_id"`
			CanResume         bool                       `json:"can_resume"`
		}
	}
	if json.Unmarshal(inspection.Data, &inspected) != nil || !inspected.Dirty || inspected.Claim == nil || len(inspected.Claim.Token) != 32 || inspected.Claim.PlanID != planID || inspected.Claim.SQL != statement || inspected.Claim.Marker != app.PrimaryKeyConstraint || inspected.Claim.ObservedStorageID != app.StorageID || !inspected.Claim.CanResume {
		t.Fatal("source-free CrateDB CLI inspection lost actual committed claim evidence")
	}
	for _, args := range [][]string{{"up", "--expect-plan", planID}, {"--dir", missing, "resume", "--token", strings.Repeat("e", 32)}} {
		if e, code := ysqlCLIRun(t, f.env, args...); code != ExitError || e.Error == nil || f.journal(t) != before {
			t.Fatal("pending CrateDB claim accepted redispatch or wrong recovery token")
		}
	}
	for i := 0; i < 2; i++ {
		result := crateCLISuccess(t, f.env, "--dir", missing, "resume", "--token", inspected.Claim.Token)
		var receipt map[string]bool
		if json.Unmarshal(result.Data, &receipt) != nil || !receipt["resumed"] {
			t.Fatal("source-free CrateDB resume omitted token receipt")
		}
		if _, exists := receipt["dirty"]; exists {
			t.Fatal("CrateDB recovery token receipt claimed global cleanliness")
		}
	}
	f.history(t, 1, app)
	if actual := f.inspect(t, crateCLITable, cratedb.Present); actual.StorageID != app.StorageID || fault.attempts.Load() != 1 {
		t.Fatal("CrateDB CLI recovery replayed application DDL")
	}
	var title string
	if err := f.db.QueryRowContext(t.Context(), "SELECT \"Title\" FROM "+f.table(crateCLITable)+" WHERE id=7").Scan(&title); err != nil || title != "recover without replay" {
		t.Fatal("source-free CrateDB recovery changed acknowledged application data")
	}
	var revision int64
	if err := f.db.QueryRowContext(t.Context(), "SELECT revision FROM "+f.table("gomigrate_control")+" WHERE slot=1").Scan(&revision); err != nil || revision != 2 {
		t.Fatal("idempotent CrateDB recovery published history more than once")
	}
	down, _ := f.plan(t, migrate.Down)
	crateCLISuccess(t, f.env, "down", "--expect-plan", down)
	f.inspect(t, crateCLITable, cratedb.Absent)
	f.history(t, 0, cratedb.TableEvidence{})
}
