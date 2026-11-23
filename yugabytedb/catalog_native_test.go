// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package yugabytedb_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"testing"
	"testing/fstest"
	"time"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/testfixture"
	"github.com/go-gen-ecosystem/go-migrate/yugabytedb"
)

// Compare the authored and compiled forms against independently read YSQL
// catalog metadata. Each pass uses a fresh physical table under the same name.
func TestYugabyteCatalogNative(t *testing.T) {
	db, _ := testfixture.Yugabyte(t)
	var nonce [12]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		t.Fatal(err)
	}
	name := "YsqlCatalog_" + hex.EncodeToString(nonce[:])
	table := `"` + name + `"`
	qualified := `"public".` + table
	authored := "CREATE TABLE " + table + ` (
  "ID" UUID PRIMARY KEY, quantity INT4 NOT NULL, total BIGINT, payload BYTEA, ok BOOL,
  short_qty INT2, sample FLOAT4, precise FLOAT8, title TEXT, day_value DATE,
  clock_value TIME, local_stamp TIMESTAMP, instant TIMESTAMPTZ)`
	catalog, err := yugabytedb.ParseCatalog(fstest.MapFS{
		"1_inventory.up.sql":   {Data: []byte(authored)},
		"1_inventory.down.sql": {Data: []byte("DROP TABLE " + table)},
	})
	if err != nil {
		t.Fatal(err)
	}
	render := func(d migrate.Direction) string {
		t.Helper()
		st, err := catalog.Statement("1", d)
		if err != nil {
			t.Fatal(err)
		}
		stmt, err := st.SQL("public")
		if err != nil {
			t.Fatal(err)
		}
		return stmt
	}
	create, drop := render(migrate.Up), render(migrate.Down)
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal("reserve YSQL session")
	}
	t.Cleanup(func() {
		if err := conn.Close(); err != nil {
			t.Error("close owned YSQL session")
		}
	})
	if _, err := conn.ExecContext(ctx, "SET search_path = public"); err != nil {
		t.Fatal("set authored SQL search path")
	}
	lookup := func(ctx context.Context) (int64, error) {
		var id int64
		err := db.QueryRowContext(ctx, "SELECT COALESCE(pg_catalog.to_regclass($1)::oid, 0)", qualified).Scan(&id)
		return id, err
	}
	t.Logf("project=go-migrate owner=%s resource=%s termination=verify OID and restrictive drop after both catalog forms or failure", t.Name(), qualified)
	var owned int64
	t.Cleanup(func() {
		clean, stop := context.WithTimeout(context.Background(), 20*time.Second)
		defer stop()
		id, err := lookup(clean)
		switch {
		case err != nil:
			t.Error("cannot verify YSQL cleanup identity")
		case id == 0:
			return
		case id != owned:
			t.Error("retained unexpected table occupying the private test name")
		default:
			if _, err := db.ExecContext(clean, "DROP TABLE "+qualified+" RESTRICT"); err != nil {
				t.Error("drop owned YSQL catalog table")
				return
			}
			if after, err := lookup(clean); err != nil || after != 0 {
				t.Error("cannot confirm the owned YSQL table was removed")
			}
		}
	})
	var previous int64
	for pass, stmt := range []string{authored, create} {
		if id, err := lookup(ctx); err != nil || id != 0 {
			t.Fatal("fresh physical table name required")
		}
		if pass == 1 {
			// A table supplies a composite type with the same name. Its
			// temporary schema belongs to this connection and ends with it.
			t.Log("creating session-local pg_temp.uuid for the compiled SQL pass")
			if _, err := conn.ExecContext(ctx, "CREATE TEMP TABLE uuid (v pg_catalog.text)"); err != nil {
				t.Fatalf("create shadow type: %v", err)
			}
			if _, err := conn.ExecContext(ctx, "SET search_path = pg_temp, pg_catalog, public"); err != nil {
				t.Fatal("set shadowing type search path")
			}
			var shadowed bool
			if err := conn.QueryRowContext(ctx, "SELECT 'uuid'::regtype <> 'pg_catalog.uuid'::regtype").Scan(&shadowed); err != nil || !shadowed {
				t.Fatal("session did not resolve bare uuid to the shadow type")
			}
		}
		if _, err := conn.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("execute catalog CREATE: %v", err)
		}
		owned, err = lookup(ctx)
		if err != nil || owned == 0 || owned == previous {
			t.Fatal("expected a new physical table identity")
		}
		var columns, pk string
		err = db.QueryRowContext(ctx, `SELECT string_agg(format('%s:%s:%s', attname, atttypid::text, attnotnull::int), ',' ORDER BY attnum)
FROM pg_catalog.pg_attribute WHERE attrelid=$1 AND attnum>0 AND NOT attisdropped`, owned).Scan(&columns)
		const wantColumns = "ID:2950:1,quantity:23:1,total:20:0,payload:17:0,ok:16:0," +
			"short_qty:21:0,sample:700:0,precise:701:0,title:25:0,day_value:1082:0," +
			"clock_value:1083:0,local_stamp:1114:0,instant:1184:0"
		if err != nil || columns != wantColumns {
			t.Fatalf("physical columns %q: %v", columns, err)
		}
		err = db.QueryRowContext(ctx, `SELECT a.attname FROM pg_catalog.pg_index i
JOIN pg_catalog.pg_attribute a ON a.attrelid=i.indrelid AND a.attnum=i.indkey[0]
WHERE i.indrelid=$1 AND i.indisprimary AND i.indnkeyatts=1`, owned).Scan(&pk)
		if err != nil || pk != "ID" {
			t.Fatalf("physical primary key %q: %v", pk, err)
		}
		var hashColumns int
		err = db.QueryRowContext(ctx, "SELECT num_hash_key_columns FROM pg_catalog.yb_table_properties($1::oid)", owned).Scan(&hashColumns)
		if err != nil || hashColumns != 1 {
			t.Fatalf("default hash key column count %d: %v", hashColumns, err)
		}
		if _, err := conn.ExecContext(ctx, drop); err != nil {
			t.Fatalf("execute catalog DROP: %v", err)
		}
		if id, err := lookup(ctx); err != nil || id != 0 {
			t.Fatal("compiled DROP left the table visible to an independent reader")
		}
		t.Logf("catalog observed and dropped OID %d, hash keys %d", owned, hashColumns)
		previous, owned = owned, 0
	}
}
