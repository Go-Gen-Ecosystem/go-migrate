// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package testfixture

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"strings"
	"testing"
	"time"

	"github.com/go-gen-ecosystem/go-migrate/internal/cockroachname"
)

// PGWireSchemaFixture identifies a newly provisioned, privately owned schema.
type PGWireSchemaFixture struct {
	DB            *sql.DB
	Schema, Owner string
}

// CockroachSchema provisions only a random new schema. Cleanup checks its OID,
// marker OID/value and full table allowlist before restrictive, non-cascading
// drops. Unexpected objects or unavailable identity evidence are retained.
func CockroachSchema(t *testing.T, prefix string, applicationTables ...string) PGWireSchemaFixture {
	t.Helper()
	db, _ := Cockroach(t)
	return ownedPGWireSchema(t, db, prefix, applicationTables)
}

// YugabyteSchema creates an isolated application schema on the disposable YSQL fixture.
func YugabyteSchema(t *testing.T, prefix string, applicationTables ...string) PGWireSchemaFixture {
	t.Helper()
	db, _ := Yugabyte(t)
	return ownedPGWireSchema(t, db, prefix, applicationTables)
}

func ownedPGWireSchema(t *testing.T, db *sql.DB, prefix string, applicationTables []string) PGWireSchemaFixture {
	t.Helper()
	if !cockroachname.ValidIdentifier(prefix) || len(prefix)+32 > 63 {
		t.Fatal("invalid owned PG-wire schema prefix")
	}
	allowed := map[string]bool{"fixture_owner": true, "gomigrate_control": true}
	for _, name := range applicationTables {
		if !cockroachname.ValidIdentifier(name) || allowed[name] {
			t.Fatal("invalid or duplicate owned PG-wire application table")
		}
		allowed[name] = true
	}
	var entropy [16]byte
	if _, err := rand.Read(entropy[:]); err != nil {
		t.Fatal("generate PG-wire schema owner")
	}
	owner := hex.EncodeToString(entropy[:])
	f := PGWireSchemaFixture{DB: db, Schema: prefix + owner, Owner: owner}
	quote := func(name string) string { return `"` + strings.ReplaceAll(name, `"`, `""`) + `"` }
	marker := quote(f.Schema) + `."fixture_owner"`
	t.Logf("project=go-migrate owner=%s run=%s resource=schema %s; termination=OID/owner/inventory verification, private table drops, RESTRICT schema drop", t.Name(), owner, f.Schema)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	var existing int
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM pg_catalog.pg_namespace WHERE nspname=$1", f.Schema).Scan(&existing); err != nil || existing != 0 {
		t.Fatal("owned PG-wire schema is not proven absent")
	}
	var schemaID, markerID int64
	created, marked := false, false
	t.Cleanup(func() {
		if !created {
			return
		}
		clean, stop := context.WithTimeout(context.Background(), 30*time.Second)
		defer stop()
		var actual int64
		if err := db.QueryRowContext(clean, "SELECT oid FROM pg_catalog.pg_namespace WHERE nspname=$1", f.Schema).Scan(&actual); err != nil || actual != schemaID {
			t.Error("PG-wire cleanup refuses changed schema identity")
			return
		}
		if marked {
			var actualOwner string
			var count int
			if err := db.QueryRowContext(clean, "SELECT c.oid FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname=$1 AND c.relname='fixture_owner' AND c.relkind='r'", f.Schema).Scan(&actual); err != nil || actual != markerID {
				t.Error("PG-wire cleanup refuses replaced ownership marker")
				return
			}
			if err := db.QueryRowContext(clean, "SELECT count(*),min(owner) FROM "+marker).Scan(&count, &actualOwner); err != nil || count != 1 || actualOwner != owner {
				t.Error("PG-wire cleanup refuses changed owner marker value")
				return
			}
		}
		rows, err := db.QueryContext(clean, "SELECT table_name FROM information_schema.tables WHERE table_catalog=current_database() AND table_schema=$1 ORDER BY table_name", f.Schema)
		if err != nil {
			t.Error("PG-wire cleanup cannot enumerate owned tables")
			return
		}
		names := make([]string, 0, len(allowed))
		valid := true
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				valid = false
				break
			}
			valid = valid && allowed[name]
			names = append(names, name)
		}
		rowsErr, closeErr := rows.Err(), rows.Close()
		if !valid || rowsErr != nil || closeErr != nil {
			t.Error("PG-wire cleanup refuses unexpected or incomplete table inventory")
			return
		}
		for _, name := range names {
			if _, err := db.ExecContext(clean, "DROP TABLE "+quote(f.Schema)+"."+quote(name)); err != nil {
				t.Error("PG-wire cleanup cannot drop verified owned table")
				return
			}
		}
		if _, err := db.ExecContext(clean, "DROP SCHEMA "+quote(f.Schema)+" RESTRICT"); err != nil {
			t.Error("PG-wire cleanup retained unexpected schema objects")
			return
		}
		if err := db.QueryRowContext(clean, "SELECT count(*) FROM pg_catalog.pg_namespace WHERE nspname=$1", f.Schema).Scan(&existing); err != nil || existing != 0 {
			t.Error("PG-wire cleanup cannot confirm schema absence")
		}
	})
	if _, err := db.ExecContext(ctx, "CREATE SCHEMA "+quote(f.Schema)); err != nil {
		t.Fatal("create private PG-wire schema")
	}
	created = true
	if err := db.QueryRowContext(ctx, "SELECT oid FROM pg_catalog.pg_namespace WHERE nspname=$1", f.Schema).Scan(&schemaID); err != nil {
		t.Fatal("record private PG-wire schema identity")
	}
	if _, err := db.ExecContext(ctx, "CREATE TABLE "+marker+" (owner TEXT PRIMARY KEY)"); err != nil {
		t.Fatal("create private PG-wire owner marker")
	}
	if _, err := db.ExecContext(ctx, "INSERT INTO "+marker+" VALUES ($1)", owner); err != nil {
		t.Fatal("persist private PG-wire owner marker")
	}
	if err := db.QueryRowContext(ctx, "SELECT c.oid FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname=$1 AND c.relname='fixture_owner'", f.Schema).Scan(&markerID); err != nil {
		t.Fatal("record private PG-wire marker identity")
	}
	marked = true
	return f
}
