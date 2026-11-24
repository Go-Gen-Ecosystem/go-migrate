// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package yugabytedb

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"sync/atomic"
	"testing"
	"testing/fstest"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/testfixture"
)

type ysqlNativeFixture struct {
	DB      *sql.DB
	Schema  string
	Catalog *Catalog
}

func newYSQLNativeFixture(t *testing.T) *ysqlNativeFixture {
	t.Helper()
	f := testfixture.YugabyteSchema(t, "gm_ysql_", "events")
	c, err := ParseCatalog(fstest.MapFS{
		"1_events.up.sql":   {Data: []byte("CREATE TABLE events (id INTEGER PRIMARY KEY, title TEXT)")},
		"1_events.down.sql": {Data: []byte("DROP TABLE events")},
	})
	if err != nil {
		t.Fatal(err)
	}
	return &ysqlNativeFixture{DB: f.DB, Schema: f.Schema, Catalog: c}
}

// Acknowledge the real YSQL DDL to the test driver, then lose its reply to the
// runner. A fresh session independently inspects both physical and durable state.
type ddlReplyFault struct {
	statement          string
	attempts           atomic.Int32
	sent               atomic.Int32
	withholdBeforeSend bool
}
type faultConnector struct {
	driver.Connector
	fault *ddlReplyFault
}

type pgxStdlibConn = stdlib.Conn
type faultConn struct {
	*pgxStdlibConn
	fault *ddlReplyFault
}

func (c faultConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &faultConn{pgxStdlibConn: conn.(*stdlib.Conn), fault: c.fault}, nil
}

func (c *faultConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if query != c.fault.statement {
		return c.pgxStdlibConn.ExecContext(ctx, query, args)
	}
	c.fault.attempts.Add(1)
	if c.fault.withholdBeforeSend {
		return nil, io.ErrUnexpectedEOF
	}
	result, err := c.pgxStdlibConn.ExecContext(ctx, query, args)
	if err != nil {
		return result, err
	}
	c.fault.sent.Add(1)
	return nil, io.ErrUnexpectedEOF
}

func fixturePGXConfig(t *testing.T, db *sql.DB) *pgx.ConnConfig {
	t.Helper()
	conn, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal("reserve registered loopback connection")
	}
	var cfg *pgx.ConnConfig
	err = conn.Raw(func(raw any) error { cfg = raw.(*stdlib.Conn).Conn().Config().Copy(); return nil })
	closeErr := conn.Close()
	if err != nil || closeErr != nil || cfg == nil {
		t.Fatal("copy pinned loopback configuration")
	}
	return cfg
}

func faultPool(t *testing.T, db *sql.DB, f *ddlReplyFault) *sql.DB {
	t.Helper()
	cfg := fixturePGXConfig(t, db)
	pool := sql.OpenDB(faultConnector{Connector: stdlib.GetConnector(*cfg), fault: f})
	t.Cleanup(func() {
		if err := pool.Close(); err != nil {
			t.Error("close fault-injection pool")
		}
	})
	return pool
}

func TestYSQLNativeRejectsBorrowedTransaction(t *testing.T) {
	f := newYSQLNativeFixture(t)
	cfg := fixturePGXConfig(t, f.DB)
	pool := sql.OpenDB(stdlib.GetConnector(*cfg, stdlib.OptionAfterConnect(func(ctx context.Context, conn *pgx.Conn) error {
		_, err := conn.Exec(ctx, "BEGIN")
		return err
	})))
	t.Cleanup(func() { _ = pool.Close() })
	r, err := NewRunner(pool, f.Schema, f.Catalog)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Initialize(t.Context()); !errors.Is(err, ErrControlState) {
		t.Fatalf("borrowed transaction was accepted: %v", err)
	}
	var absent bool
	if err := f.DB.QueryRowContext(t.Context(), "SELECT pg_catalog.to_regclass($1) IS NULL",
		`"`+f.Schema+`"."gomigrate_control"`).Scan(&absent); err != nil || !absent {
		t.Fatalf("borrowed transaction changed the coordinator: %v", err)
	}
}

func TestYSQLNativeReconcileLostDDLReplies(t *testing.T) {
	f := newYSQLNativeFixture(t)
	direct, err := NewRunner(f.DB, f.Schema, f.Catalog)
	if err != nil {
		t.Fatal(err)
	}
	recovery, err := NewRunner(f.DB, f.Schema, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if err = direct.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []migrate.Direction{migrate.Up, migrate.Down} {
		plan, err := direct.Plan(ctx, dir)
		if err != nil {
			t.Fatal(err)
		}
		fault := &ddlReplyFault{statement: plan.SQL}
		r, err := NewRunner(faultPool(t, f.DB, fault), f.Schema, f.Catalog)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = r.Execute(ctx, dir, plan.ID); !errors.Is(err, migrate.ErrDirty) || !errors.Is(err, migrate.ErrCommitOutcomeUnknown) {
			t.Fatalf("lost %s reply: %v", dir, err)
		}
		var exists bool
		if err = f.DB.QueryRowContext(ctx, "SELECT pg_catalog.to_regclass($1) IS NOT NULL", `"`+f.Schema+`"."events"`).Scan(&exists); err != nil || exists != (dir == migrate.Up) {
			t.Fatalf("physical %s result %t: %v", dir, exists, err)
		}
		claim, err := recovery.InspectClaim(ctx)
		if err != nil || claim == nil || !claim.CanResume {
			t.Fatalf("source-free inspection after %s: %+v %v", dir, claim, err)
		}
		if _, err = r.Execute(ctx, dir, plan.ID); err == nil {
			t.Fatal("pending claim accepted a new dispatch")
		}
		if err = recovery.Resume(ctx, claim.Token); err != nil {
			t.Fatalf("recover %s: %v", dir, err)
		}
		if err = recovery.Resume(ctx, claim.Token); err != nil {
			t.Fatalf("idempotent receipt for %s: %v", dir, err)
		}
		claim, err = recovery.InspectClaim(ctx)
		if err != nil || claim != nil {
			t.Fatalf("claim left after %s: %+v %v", dir, claim, err)
		}
		status, err := direct.Status(ctx)
		if err != nil || status.Dirty || (status.Current == "1") != (dir == migrate.Up) {
			t.Fatalf("recovered history after %s: %+v %v", dir, status, err)
		}
		if fault.attempts.Load() != 1 || fault.sent.Load() != 1 {
			t.Fatal("DDL was replayed")
		}
	}
}

func TestYSQLNativeIncompleteDispatchStaysPending(t *testing.T) {
	f := newYSQLNativeFixture(t)
	direct, err := NewRunner(f.DB, f.Schema, f.Catalog)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if err = direct.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	plan, err := direct.Plan(ctx, migrate.Up)
	if err != nil {
		t.Fatal(err)
	}
	fault := &ddlReplyFault{statement: plan.SQL, withholdBeforeSend: true}
	r, err := NewRunner(faultPool(t, f.DB, fault), f.Schema, f.Catalog)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = r.Execute(ctx, migrate.Up, plan.ID); !errors.Is(err, migrate.ErrDirty) {
		t.Fatal("missing durable reservation after failed send")
	}
	recovery, err := NewRunner(f.DB, f.Schema, nil)
	if err != nil {
		t.Fatal(err)
	}
	claim, err := recovery.InspectClaim(ctx)
	if err != nil || claim == nil || claim.CanResume {
		t.Fatalf("unapplied claim %+v %v", claim, err)
	}
	if err = recovery.Resume(ctx, claim.Token); !errors.Is(err, migrate.ErrDirty) {
		t.Fatalf("unproved effect erroneously published: %v", err)
	}
	status, err := direct.Status(ctx)
	if err != nil || !status.Dirty || status.Current == "1" || fault.sent.Load() != 0 {
		t.Fatalf("unresolved state %+v %v", status, err)
	}
}
