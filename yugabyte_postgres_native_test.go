// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package migrate_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/testfixture"
)

// Exercise the public PostgreSQL composition against YSQL without assuming
// PostgreSQL DDL durability from compatible wire, SQL or advisory-lock APIs.
func TestYugabytePostgresNativeRejectsBeforeWriting(t *testing.T) {
	db, targetDatabase := testfixture.Yugabyte(t)
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	observer, err := db.Conn(ctx)
	if err != nil {
		t.Fatal("reserve independent YSQL observer")
	}
	t.Cleanup(func() {
		if err := observer.Close(); err != nil {
			t.Error("close independent YSQL observer")
		}
	})
	var version, database, schema, transactionalDDL string
	if err := observer.QueryRowContext(ctx, `SELECT pg_catalog.version(), current_database(), current_schema(),
current_setting('yb_ddl_transaction_block_enabled', true)`).Scan(&version, &database, &schema, &transactionalDDL); err != nil ||
		!strings.Contains(version, "-YB-") || database != targetDatabase || !cockroachFixtureIdentifier(schema) || transactionalDDL != "off" {
		t.Fatal("cannot certify the YSQL target with default nontransactional DDL")
	}
	t.Logf("observed YSQL version=%s; yb_ddl_transaction_block_enabled=%s; no feature settings changed", version, transactionalDDL)
	for _, noTx := range []bool{false, true} {
		name := "transaction"
		if noTx {
			name = "no_transaction"
		}
		t.Run(name, func(t *testing.T) {
			var entropy [12]byte
			if _, err := rand.Read(entropy[:]); err != nil {
				t.Fatal("generate isolated YSQL rejection-proof names")
			}
			token := hex.EncodeToString(entropy[:])
			history, application := "gm_yb_history_"+token, "gm_yb_app_"+token
			t.Logf("project=go-migrate owner=%s run=%s expected_absent=%s.%s,%s.%s; resources=private runner sessions and pinned read-only observer; termination=close sessions; unexpected objects retained for fixture owner", t.Name(), token, schema, history, schema, application)
			assertAbsent := func(ctx context.Context) {
				t.Helper()
				var count int
				if err := observer.QueryRowContext(ctx, `SELECT count(*) FROM pg_catalog.pg_class c
JOIN pg_catalog.pg_namespace n ON n.oid=c.relnamespace
WHERE n.nspname=$1 AND c.relname IN ($2,$3)`, schema, history, application).Scan(&count); err != nil {
					t.Error("cannot independently verify physical YSQL history/application absence")
				} else if count != 0 {
					t.Error("PostgreSQL migration composition wrote on YSQL; unexpected objects retained for owner inspection")
				}
			}
			assertAbsent(ctx)
			if t.Failed() {
				return
			}
			t.Cleanup(func() {
				verify, stop := context.WithTimeout(context.Background(), 15*time.Second)
				defer stop()
				assertAbsent(verify)
			})
			directive := "-- +migrate Up\n"
			if noTx {
				directive = "-- +migrate Up notransaction\n"
			}
			qualified := `"` + schema + `"."` + application + `"`
			m, err := migrate.New(db, "postgres", migrate.WithTable(schema+"."+history), migrate.WithFS(fstest.MapFS{
				"001_rejection.sql": {Data: []byte(directive + "CREATE TABLE " + qualified + " (id INTEGER PRIMARY KEY);\n-- +migrate Down\nDROP TABLE " + qualified + ";")},
			}))
			if err != nil {
				t.Fatal("build public PostgreSQL composition for YSQL rejection")
			}
			if migrations := m.Migrations(); len(migrations) != 1 || migrations[0].NoTx != noTx {
				t.Fatal("source did not select the intended transaction mode")
			}
			if _, err := m.Up(ctx); !errors.Is(err, migrate.ErrUnsupportedDialect) {
				t.Error("public PostgreSQL Up did not reject YSQL before writing")
			}
			assertAbsent(ctx)
		})
	}
}
