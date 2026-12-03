// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cratedb_test

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"net"
	"net/url"
	"os"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/cratedb"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

func crateNativePool(t *testing.T) *sql.DB {
	t.Helper()
	dsn := os.Getenv("GOMIGRATE_TEST_CRATEDB_DSN")
	if dsn == "" {
		t.Skip("GOMIGRATE_TEST_CRATEDB_DSN not set for the owned local fixture")
	}
	if os.Getenv("GOMIGRATE_TEST_CRATEDB_DISPOSABLE") != "1" {
		t.Fatal("CrateDB native proof requires GOMIGRATE_TEST_CRATEDB_DISPOSABLE=1")
	}
	u, err := url.Parse(dsn)
	if err != nil || u.Opaque != "" || u.Fragment != "" || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
		t.Fatal("CrateDB proof requires an explicit PostgreSQL loopback URI")
	}
	if ip := net.ParseIP(u.Hostname()); ip == nil || !ip.IsLoopback() {
		t.Fatal("CrateDB proof requires a numeric loopback host in the URI")
	}
	cfg, err := pgx.ParseConfig(dsn)
	loopback := func(host string) bool { ip := net.ParseIP(host); return ip != nil && ip.IsLoopback() }
	if err != nil || cfg.Database == "" || !loopback(cfg.Host) {
		t.Fatal("CrateDB proof requires an explicit database on numeric loopback")
	}
	allowed := map[string]bool{net.JoinHostPort(cfg.Host, strconv.Itoa(int(cfg.Port))): true}
	for _, fallback := range cfg.Fallbacks {
		if !loopback(fallback.Host) {
			t.Fatal("CrateDB proof refuses non-loopback fallback routes")
		}
		allowed[net.JoinHostPort(fallback.Host, strconv.Itoa(int(fallback.Port)))] = true
	}
	dialer := net.Dialer{Timeout: 5 * time.Second}
	cfg.DialFunc = func(ctx context.Context, network, address string) (net.Conn, error) {
		if network != "tcp" || !allowed[address] {
			return nil, errors.New("CrateDB fixture refused an unregistered connection route")
		}
		return dialer.DialContext(ctx, network, address)
	}
	db := sql.OpenDB(stdlib.GetConnector(*cfg))
	db.SetMaxOpenConns(3)
	db.SetMaxIdleConns(3)
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error("close owned CrateDB test pool")
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	// CrateDB's PostgreSQL database parameter selects a default schema; its
	// actual catalog name is always crate.
	var version, database, schema string
	if err := db.QueryRowContext(ctx, "SELECT version(), current_database(), current_schema()").Scan(&version, &database, &schema); err != nil || !strings.HasPrefix(version, "CrateDB ") || database != "crate" || schema != cfg.Database {
		t.Fatal("cannot certify selected local CrateDB fixture identity")
	}
	t.Logf("verified native server=%s catalog=%s default_schema=%s", version, database, schema)
	return db
}

type crateNativeSchema struct {
	db          *sql.DB
	name, owner string
	mixedTable  string
}

func crateNativeQuote(name string) string { return `"` + strings.ReplaceAll(name, `"`, `""`) + `"` }
func (f crateNativeSchema) table(name string) string {
	return crateNativeQuote(f.name) + "." + crateNativeQuote(name)
}
func newCrateNativeSchema(t *testing.T, controlTables ...string) crateNativeSchema {
	t.Helper()
	controlAllowed := make(map[string]bool, len(controlTables))
	for _, name := range controlTables {
		if name != "gomigrate_control" || controlAllowed[name] {
			t.Fatal("unsupported or duplicate private CrateDB control table")
		}
		controlAllowed[name] = true
	}
	db := crateNativePool(t)
	var entropy [16]byte
	if _, err := rand.Read(entropy[:]); err != nil {
		t.Fatal(err)
	}
	owner := hex.EncodeToString(entropy[:])
	f := crateNativeSchema{db: db, name: "Gm_Crate_" + owner, owner: owner, mixedTable: "QuotedEvents_" + owner[:8]}
	t.Logf("project=go-migrate owner=%s run=%s resource=implicit schema %s and tables fixture_owner/events/key_roundtrip/%s; termination=verify marker, metadata and allowlist, private application table drops, owner table last, confirm schema absent", t.Name(), owner, f.name, f.mixedTable)
	if len(controlTables) != 0 {
		t.Logf("project=go-migrate owner=%s run=%s additional private control tables=%v", t.Name(), owner, controlTables)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	var existing int
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM information_schema.schemata WHERE schema_name=$1", f.name).Scan(&existing); err != nil || existing != 0 {
		t.Fatal("CrateDB schema is not proven absent")
	}
	created, marked := false, false
	t.Cleanup(func() {
		if !created {
			return
		}
		t.Logf("ending owned CrateDB schema %s after identity revalidation", f.name)
		clean, stop := context.WithTimeout(context.Background(), 30*time.Second)
		defer stop()
		if !marked {
			t.Error("retained CrateDB schema without a verified ownership marker")
			return
		}
		var marker string
		var count int
		if err := db.QueryRowContext(clean, "SELECT count(*) FROM "+f.table("fixture_owner")).Scan(&count); err != nil || count != 1 {
			t.Error("CrateDB cleanup refuses missing or changed owner marker inventory")
			return
		}
		if err := db.QueryRowContext(clean, "SELECT owner FROM "+f.table("fixture_owner")+" WHERE owner=$1", owner).Scan(&marker); err != nil || marker != owner {
			t.Error("CrateDB cleanup refuses changed ownership token")
			return
		}
		columns, err := crateNativeColumns(clean, db, f.name, "fixture_owner")
		if err != nil || !reflect.DeepEqual(columns, []crateNativeColumn{{"owner", "text", "NO", 1}}) {
			t.Error("CrateDB cleanup refuses changed ownership marker definition")
			return
		}
		rows, err := db.QueryContext(clean, "SELECT table_name,table_type FROM information_schema.tables WHERE table_schema=$1 ORDER BY table_name", f.name)
		if err != nil {
			t.Error("CrateDB cleanup cannot enumerate private schema")
			return
		}
		allowed := map[string]bool{"fixture_owner": true, "events": true, "key_roundtrip": true, f.mixedTable: true}
		for name := range controlAllowed {
			allowed[name] = true
		}
		var names []string
		valid := true
		for rows.Next() {
			var name, kind string
			if err := rows.Scan(&name, &kind); err != nil {
				valid = false
				break
			}
			valid = valid && allowed[name] && kind == "BASE TABLE"
			names = append(names, name)
		}
		rowsErr, closeErr := rows.Err(), rows.Close()
		if !valid || rowsErr != nil || closeErr != nil {
			t.Error("CrateDB cleanup refuses unexpected or incomplete schema inventory")
			return
		}
		// CrateDB regclass OIDs are compatibility identifiers, not physical-incarnation
		// evidence. Ownership comes from the fresh random namespace and secret marker.
		for _, name := range names {
			if name == "fixture_owner" {
				continue
			}
			if _, err := db.ExecContext(clean, "DROP TABLE "+f.table(name)); err != nil {
				t.Error("drop only verified private CrateDB application table")
				return
			}
		}
		if _, err := db.ExecContext(clean, "DROP TABLE "+f.table("fixture_owner")); err != nil {
			t.Error("drop verified private CrateDB owner table")
			return
		}
		if err := db.QueryRowContext(clean, "SELECT count(*) FROM information_schema.schemata WHERE schema_name=$1", f.name).Scan(&count); err != nil || count != 0 {
			t.Error("cannot confirm owned CrateDB schema absence")
		}
	})
	if _, err := db.ExecContext(ctx, "CREATE TABLE "+f.table("fixture_owner")+" (owner TEXT PRIMARY KEY)"); err != nil {
		t.Fatal("create private CrateDB ownership marker")
	}
	created = true
	if _, err := db.ExecContext(ctx, "INSERT INTO "+f.table("fixture_owner")+" (owner) VALUES ($1)", owner); err != nil {
		t.Fatal("write private CrateDB ownership marker")
	}
	if _, err := db.ExecContext(ctx, "REFRESH TABLE "+f.table("fixture_owner")); err != nil {
		t.Fatal("refresh private CrateDB ownership marker")
	}
	var actual string
	if err := db.QueryRowContext(ctx, "SELECT owner FROM "+f.table("fixture_owner")+" WHERE owner=$1", owner).Scan(&actual); err != nil || actual != owner {
		t.Fatal("verify freshly created private CrateDB ownership marker")
	}
	marked = true
	return f
}

func crateNativeCatalog(t *testing.T, table, definition string) *cratedb.Catalog {
	t.Helper()
	c, err := cratedb.ParseCatalog(fstest.MapFS{"001_table.up.sql": {Data: []byte("CREATE TABLE " + table + " (" + definition + ")")}, "001_table.down.sql": {Data: []byte("DROP TABLE " + table)}})
	if err != nil {
		t.Fatal(err)
	}
	return c
}
func crateNativeSQL(t *testing.T, c *cratedb.Catalog, dir migrate.Direction, schema string) string {
	t.Helper()
	st, err := c.Statement("1", dir)
	if err != nil {
		t.Fatal(err)
	}
	text, err := st.SQL(schema)
	if err != nil {
		t.Fatal(err)
	}
	return text
}

type crateNativeColumn struct {
	Name, Type, Nullable string
	Position             int
}

func crateNativeColumns(ctx context.Context, db *sql.DB, schema, table string) (out []crateNativeColumn, result error) {
	rows, err := db.QueryContext(ctx, "SELECT column_name,data_type,is_nullable,ordinal_position FROM information_schema.columns WHERE table_schema=$1 AND table_name=$2 ORDER BY ordinal_position", schema, table)
	if err != nil {
		return nil, err
	}
	defer func() { result = errors.Join(result, rows.Close()) }()
	for rows.Next() {
		var c crateNativeColumn
		if err := rows.Scan(&c.Name, &c.Type, &c.Nullable, &c.Position); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func TestCrateCatalogNative(t *testing.T) {
	f := newCrateNativeSchema(t)
	c := crateNativeCatalog(t, "Events", `id INT PRIMARY KEY, "Label" STRING NOT NULL, optional VARCHAR, tiny BYTE, small SHORT, total LONG, sample FLOAT, precise FLOAT8, active BOOLEAN, local_stamp TIMESTAMP, instant TIMESTAMPTZ`)
	create, drop := crateNativeSQL(t, c, migrate.Up, f.name), crateNativeSQL(t, c, migrate.Down, f.name)
	if !strings.HasPrefix(create, "CREATE TABLE "+f.table("events")+" (") || drop != "DROP TABLE "+f.table("events") {
		t.Fatal("public compiler did not bind the exact lowercase physical table name")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	if _, err := f.db.ExecContext(ctx, create); err != nil {
		t.Fatalf("execute emitted native CrateDB CREATE: %v", err)
	}
	columns, err := crateNativeColumns(ctx, f.db, f.name, "events")
	want := []crateNativeColumn{{"id", "integer", "NO", 1}, {"Label", "text", "NO", 2}, {"optional", "text", "YES", 3}, {"tiny", "byte", "YES", 4}, {"small", "smallint", "YES", 5}, {"total", "bigint", "YES", 6}, {"sample", "real", "YES", 7}, {"precise", "double precision", "YES", 8}, {"active", "boolean", "YES", 9}, {"local_stamp", "timestamp without time zone", "YES", 10}, {"instant", "timestamp with time zone", "YES", 11}}
	if err != nil || !reflect.DeepEqual(columns, want) {
		t.Fatalf("physical CrateDB columns=%+v want=%+v error=%v", columns, want, err)
	}
	var pk string
	var keys int
	if err := f.db.QueryRowContext(ctx, "SELECT count(*),min(column_name) FROM information_schema.key_column_usage WHERE table_schema=$1 AND table_name=$2", f.name, "events").Scan(&keys, &pk); err != nil || keys != 1 || pk != "id" {
		t.Fatalf("physical primary key=%q count=%d error=%v", pk, keys, err)
	}
	var physicalSchema, physicalTable string
	if err := f.db.QueryRowContext(ctx, "SELECT table_schema,table_name FROM information_schema.tables WHERE table_schema=$1 AND table_name=$2 AND table_type='BASE TABLE'", f.name, "events").Scan(&physicalSchema, &physicalTable); err != nil || physicalSchema != f.name || physicalTable != "events" {
		t.Fatal("independent physical table-name verification failed")
	}
	if _, err := f.db.ExecContext(ctx, "INSERT INTO "+f.table("events")+` (id,"Label",tiny,small,total,sample,precise,active,local_stamp,instant) VALUES (7,$1,12,1234,9000000000,1.5,3.125,true,CAST('2025-01-02T03:04:05' AS TIMESTAMP),CAST('2025-01-02T05:04:05+02:00' AS TIMESTAMPTZ))`, "native CrateDB row"); err != nil {
		t.Fatalf("insert emitted-table row by native primary key: %v", err)
	}
	var id, tiny, small, total, local, instant int64
	var label string
	var optional sql.NullString
	var sample, precise float64
	var active bool
	if err := f.db.QueryRowContext(ctx, "SELECT id,\"Label\",optional,tiny,small,total,sample,precise,active,CAST(local_stamp AS BIGINT),CAST(instant AS BIGINT) FROM "+f.table("events")+" WHERE id=7").Scan(&id, &label, &optional, &tiny, &small, &total, &sample, &precise, &active, &local, &instant); err != nil {
		t.Fatalf("read real CrateDB row by primary key: %v", err)
	}
	epoch := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC).UnixMilli()
	if id != 7 || label != "native CrateDB row" || optional.Valid || tiny != 12 || small != 1234 || total != 9000000000 || sample != 1.5 || precise != 3.125 || !active || local != epoch || instant != epoch {
		t.Fatal("emitted CREATE changed native scalar values, nullable data or timestamp semantics")
	}
	if _, err := f.db.ExecContext(ctx, drop); err != nil {
		t.Fatalf("execute emitted native CrateDB DROP: %v", err)
	}
	columns, err = crateNativeColumns(ctx, f.db, f.name, "events")
	if err != nil || len(columns) != 0 {
		t.Fatal("emitted DROP left the physical application table metadata")
	}
	t.Logf("public ParseCatalog->Statement.SQL CREATE/INSERT/primary-key SELECT/DROP verified schema=%s columns=%+v checksum=%s", f.name, want, c.Migrations()[0].Checksum)
	t.Run("quoted_table_and_schema", func(t *testing.T) {
		c := crateNativeCatalog(t, crateNativeQuote(f.mixedTable), `"Key" TEXT PRIMARY KEY, "Label" TEXT NOT NULL`)
		create := crateNativeSQL(t, c, migrate.Up, f.name)
		drop := crateNativeSQL(t, c, migrate.Down, f.name)
		if !strings.HasPrefix(create, "CREATE TABLE "+f.table(f.mixedTable)+" (") || drop != "DROP TABLE "+f.table(f.mixedTable) {
			t.Fatal("compiler changed quoted mixed-case schema or table name")
		}
		if _, err := f.db.ExecContext(ctx, create); err != nil {
			t.Fatalf("execute emitted quoted-name CREATE: %v", err)
		}
		columns, err := crateNativeColumns(ctx, f.db, f.name, f.mixedTable)
		if err != nil || !reflect.DeepEqual(columns, []crateNativeColumn{{"Key", "text", "NO", 1}, {"Label", "text", "NO", 2}}) {
			t.Fatalf("quoted physical columns=%+v error=%v", columns, err)
		}
		var key string
		var keys int
		if err := f.db.QueryRowContext(ctx, "SELECT count(*),min(column_name) FROM information_schema.key_column_usage WHERE table_schema=$1 AND table_name=$2", f.name, f.mixedTable).Scan(&keys, &key); err != nil || keys != 1 || key != "Key" {
			t.Fatalf("quoted physical primary key=%q count=%d error=%v", key, keys, err)
		}
		var folded int
		if err := f.db.QueryRowContext(ctx, "SELECT count(*) FROM information_schema.tables WHERE table_schema=$1 OR (table_schema=$2 AND table_name=$3)", strings.ToLower(f.name), f.name, strings.ToLower(f.mixedTable)).Scan(&folded); err != nil || folded != 0 {
			t.Fatal("quoted physical schema or table was folded to lowercase")
		}
		if _, err := f.db.ExecContext(ctx, "INSERT INTO "+f.table(f.mixedTable)+` ("Key","Label") VALUES ('native-key','quoted native row')`); err != nil {
			t.Fatalf("insert quoted-name row: %v", err)
		}
		var label string
		if err := f.db.QueryRowContext(ctx, "SELECT \"Label\" FROM "+f.table(f.mixedTable)+` WHERE "Key"='native-key'`).Scan(&label); err != nil || label != "quoted native row" {
			t.Fatalf("quoted-name primary-key row: %v", err)
		}
		if _, err := f.db.ExecContext(ctx, drop); err != nil {
			t.Fatalf("execute emitted quoted-name DROP: %v", err)
		}
		columns, err = crateNativeColumns(ctx, f.db, f.name, f.mixedTable)
		if err != nil || len(columns) != 0 {
			t.Fatal("quoted-name DROP left physical table metadata")
		}
	})
	for _, typ := range []string{"BYTE", "SMALLINT", "BIGINT", "TEXT"} {
		t.Run("primary_key_"+typ, func(t *testing.T) {
			c := crateNativeCatalog(t, "key_roundtrip", "id "+typ+" PRIMARY KEY, value TEXT")
			if _, err := f.db.ExecContext(ctx, crateNativeSQL(t, c, migrate.Up, f.name)); err != nil {
				t.Fatalf("execute emitted %s primary-key CREATE: %v", typ, err)
			}
			if _, err := f.db.ExecContext(ctx, "INSERT INTO "+f.table("key_roundtrip")+" (id,value) VALUES ('7','native key row')"); err != nil {
				t.Fatalf("insert native %s key: %v", typ, err)
			}
			var value string
			if err := f.db.QueryRowContext(ctx, "SELECT value FROM "+f.table("key_roundtrip")+" WHERE id='7'").Scan(&value); err != nil || value != "native key row" {
				t.Fatalf("read native %s primary key: %v", typ, err)
			}
			if _, err := f.db.ExecContext(ctx, crateNativeSQL(t, c, migrate.Down, f.name)); err != nil {
				t.Fatalf("execute emitted %s primary-key DROP: %v", typ, err)
			}
		})
	}
}
