// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cockroachdb_test

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/cockroachdb"
	"github.com/go-gen-ecosystem/go-migrate/internal/testfixture"
)

// This proves the bounded catalog grammar and CREATE/history transaction on a
// real single-node server. It is not a native migration executor or a claim that
// arbitrary CockroachDB schema changes are transactional.
func TestCockroachCatalogNativeSchemaAndSerializableCreate(t *testing.T) {
	db, _ := testfixture.Cockroach(t)
	var entropy [16]byte
	if _, err := rand.Read(entropy[:]); err != nil {
		t.Fatal("generate isolated catalog-proof identifiers")
	}
	owner := hex.EncodeToString(entropy[:])
	schema := "gm_crdb_catalog_" + owner
	t.Logf("project=go-migrate owner=%s run=%s resource=schema %s; termination=verified owned objects dropped and schema removed on completion/failure", t.Name(), owner, schema)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	quote := func(name string) string { return `"` + strings.ReplaceAll(name, `"`, `""`) + `"` }
	history := quote(schema) + `."witness"`
	var schemaID, appID int64
	var schemaCreated, markerCreated bool
	// Registered before provisioning; an unproven or replaced object is retained.
	t.Cleanup(func() {
		clean, stop := context.WithTimeout(context.Background(), 20*time.Second)
		defer stop()
		if !schemaCreated {
			return
		}
		var actualID int64
		if err := db.QueryRowContext(clean, "SELECT oid FROM pg_catalog.pg_namespace WHERE nspname=$1", schema).Scan(&actualID); err != nil || actualID != schemaID {
			t.Error("cleanup refused: owned schema identity unavailable or changed")
			return
		}
		if markerCreated {
			var actualOwner string
			if err := db.QueryRowContext(clean, "SELECT owner FROM "+history+" WHERE version=0").Scan(&actualOwner); err != nil || actualOwner != owner {
				t.Error("cleanup refused: catalog-proof owner marker changed")
				return
			}
		}
		var found int64
		err := db.QueryRowContext(clean, "SELECT c.oid FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname=$1 AND c.relname='Events'", schema).Scan(&found)
		if err == nil {
			if appID == 0 || found != appID {
				t.Error("cleanup refused: application table identity unproven or replaced")
				return
			}
			if _, err := db.ExecContext(clean, "DROP TABLE "+quote(schema)+`."Events"`); err != nil {
				t.Error("cleanup owned catalog table failed")
				return
			}
		} else if err != sql.ErrNoRows {
			t.Error("cleanup cannot inspect application table")
			return
		}
		if markerCreated {
			if _, err := db.ExecContext(clean, "DROP TABLE "+history); err != nil {
				t.Error("cleanup owned witness table failed")
				return
			}
		}
		// RESTRICT preserves any unexpected object rather than cascading over it.
		if _, err := db.ExecContext(clean, "DROP SCHEMA "+quote(schema)+" RESTRICT"); err != nil {
			t.Error("cleanup schema failed; unexpected objects retained")
			return
		}
		var remaining int
		if err := db.QueryRowContext(clean, "SELECT count(*) FROM pg_catalog.pg_namespace WHERE nspname=$1", schema).Scan(&remaining); err != nil || remaining != 0 {
			t.Error("cannot confirm owned schema absence")
		}
	})
	var existing int
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM pg_catalog.pg_namespace WHERE nspname=$1", schema).Scan(&existing); err != nil || existing != 0 {
		t.Fatal("cannot prove fresh schema absence")
	}
	if _, err := db.ExecContext(ctx, "CREATE SCHEMA "+quote(schema)); err != nil {
		t.Fatal("create private catalog-proof schema")
	}
	schemaCreated = true
	if err := db.QueryRowContext(ctx, "SELECT oid FROM pg_catalog.pg_namespace WHERE nspname=$1", schema).Scan(&schemaID); err != nil {
		t.Fatal("read private schema physical identity")
	}
	if _, err := db.ExecContext(ctx, "CREATE TABLE "+history+" (version INT8 PRIMARY KEY, owner STRING NOT NULL)"); err != nil {
		t.Fatal("create private catalog-proof witness table")
	}
	if _, err := db.ExecContext(ctx, "INSERT INTO "+history+" VALUES (0,$1)", owner); err != nil {
		t.Fatal("write private catalog-proof owner marker")
	}
	markerCreated = true
	catalog, err := cockroachdb.ParseCatalog(fstest.MapFS{
		"1_events.up.sql":   {Data: []byte(`CREATE TABLE "Events" ("id" INT8 PRIMARY KEY, "Title" STRING, "active" BOOL)`)},
		"1_events.down.sql": {Data: []byte(`DROP TABLE "Events"`)},
	})
	if err != nil {
		t.Fatalf("parse bounded native catalog: %v", err)
	}
	up, err := catalog.Statement("1", migrate.Up)
	if err != nil {
		t.Fatalf("select native CREATE: %v", err)
	}
	create, err := up.SQL(schema)
	if err != nil {
		t.Fatalf("compile schema-qualified CREATE: %v", err)
	}
	down, err := catalog.Statement("1", migrate.Down)
	if err != nil {
		t.Fatalf("select native DROP: %v", err)
	}
	drop, err := down.SQL(schema)
	if err != nil {
		t.Fatalf("compile schema-qualified DROP: %v", err)
	}
	writer, err := db.Conn(ctx)
	if err != nil {
		t.Fatal("reserve private writer session")
	}
	t.Cleanup(func() {
		if err := writer.Close(); err != nil {
			t.Error("close private writer session")
		}
	})
	if _, err := writer.ExecContext(ctx, "SET autocommit_before_ddl=false"); err != nil {
		t.Fatal("disable DDL autocommit on actual writer")
	}
	begin := func() *sql.Tx {
		t.Helper()
		tx, err := writer.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
		if err != nil {
			t.Fatal("begin actual serializable schema transaction")
		}
		t.Cleanup(func() {
			if err := tx.Rollback(); err != nil && err != sql.ErrTxDone {
				t.Error("close private schema transaction")
			}
		})
		var isolation string
		if err := tx.QueryRowContext(ctx, "SHOW transaction_isolation").Scan(&isolation); err != nil || isolation != "serializable" {
			t.Fatal("actual schema transaction is not serializable")
		}
		return tx
	}
	assertState := func(q interface {
		QueryRowContext(context.Context, string, ...any) *sql.Row
	}, tables, versions int) {
		t.Helper()
		var count int
		if err := q.QueryRowContext(ctx, "SELECT count(*) FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname=$1 AND c.relname='Events'", schema).Scan(&count); err != nil || count != tables {
			t.Fatalf("physical application table count: got %d want %d", count, tables)
		}
		if err := q.QueryRowContext(ctx, "SELECT count(*) FROM "+history+" WHERE version=1 AND owner=$1", owner).Scan(&count); err != nil || count != versions {
			t.Fatalf("committed witness count: got %d want %d", count, versions)
		}
	}
	apply := func(tx *sql.Tx) {
		t.Helper()
		if _, err := tx.ExecContext(ctx, create); err != nil {
			t.Fatal("execute compiler CREATE in serializable transaction")
		}
		if err := tx.QueryRowContext(ctx, "SELECT c.oid FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname=$1 AND c.relname='Events'", schema).Scan(&appID); err != nil || appID == 0 {
			t.Fatal("capture owned application OID before publication")
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO "+history+" VALUES (1,$1)", owner); err != nil {
			t.Fatal("append witness in same schema transaction")
		}
	}
	tx := begin()
	apply(tx)
	if err := tx.Rollback(); err != nil {
		t.Fatal("rollback schema and witness transaction")
	}
	assertState(db, 0, 0)
	observer, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable, ReadOnly: true})
	if err != nil {
		t.Fatal("begin independent pre-DDL snapshot")
	}
	defer func() {
		if err := observer.Rollback(); err != nil && err != sql.ErrTxDone {
			t.Error("close independent snapshot")
		}
	}()
	assertState(observer, 0, 0)
	tx = begin()
	apply(tx)
	assertState(observer, 0, 0)
	if err := tx.Commit(); err != nil {
		t.Fatal("commit compiler CREATE and witness atomically")
	}
	assertState(observer, 0, 0)
	if err := observer.Rollback(); err != nil {
		t.Fatal("end pre-DDL snapshot")
	}
	assertState(db, 1, 1)
	var actualAppID int64
	if err := db.QueryRowContext(ctx, "SELECT c.oid FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname=$1 AND c.relname='Events'", schema).Scan(&actualAppID); err != nil || actualAppID != appID {
		t.Fatal("read committed application physical OID")
	}
	var resolvedID int64
	if err := db.QueryRowContext(ctx, "SELECT $1::REGCLASS::OID", quote(schema)+`."Events"`).Scan(&resolvedID); err != nil || resolvedID != appID {
		t.Fatal("regclass does not resolve the exact schema-qualified physical table")
	}
	var showName, showSQL string
	if err := db.QueryRowContext(ctx, "SHOW CREATE TABLE "+quote(schema)+`."Events"`).Scan(&showName, &showSQL); err != nil || !strings.Contains(showSQL, `"Title"`) || !strings.Contains(showSQL, "PRIMARY KEY") {
		t.Fatal("native SHOW CREATE does not preserve reviewed table shape")
	}
	rows, err := db.QueryContext(ctx, "SELECT column_name,data_type,ordinal_position FROM information_schema.columns WHERE table_catalog=current_database() AND table_schema=$1 AND table_name='Events' ORDER BY ordinal_position", schema)
	if err != nil {
		t.Fatal("read native application column metadata")
	}
	var columns []string
	for rows.Next() {
		var name, kind string
		var ordinal int
		if err := rows.Scan(&name, &kind, &ordinal); err != nil {
			t.Fatal("decode native column metadata")
		}
		columns = append(columns, fmt.Sprintf("%s:%s:%d", name, kind, ordinal))
	}
	if err := rows.Err(); err != nil {
		t.Error("iterate native column metadata")
	}
	if err := rows.Close(); err != nil {
		t.Error("close native column metadata")
	}
	if !slices.Equal(columns, []string{"id:bigint:1", "Title:text:2", "active:boolean:3"}) {
		t.Fatalf("native column names/types/order differ: %v", columns)
	}
	var pk string
	if err := db.QueryRowContext(ctx, "SELECT string_agg(k.column_name,',' ORDER BY k.ordinal_position) FROM information_schema.table_constraints t JOIN information_schema.key_column_usage k ON k.constraint_catalog=t.constraint_catalog AND k.constraint_schema=t.constraint_schema AND k.constraint_name=t.constraint_name WHERE t.table_catalog=current_database() AND t.table_schema=$1 AND t.table_name='Events' AND t.constraint_type='PRIMARY KEY'", schema).Scan(&pk); err != nil || pk != "id" {
		t.Fatal("native primary key does not match compiled catalog")
	}
	if _, err := db.ExecContext(ctx, drop); err != nil {
		t.Fatal("execute reviewed compiler DROP")
	}
	assertState(db, 0, 1)
	t.Logf("bounded catalog grammar, independent serializable snapshot and CREATE/history COMMIT/rollback verified; physical OID=%d; DROP verified outside a combined history transaction", appID)
}
