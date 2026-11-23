// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cockroachdb_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

// This is an interface-boundary fault, not a dropped TLS packet. The official
// driver first commits successfully on the real server; only then this wrapper
// returns EOF. Exact approved DDL is counted across every wrapped connection.
type runnerNativeCommitFault struct {
	mu               sync.Mutex
	statement        string
	queries          int
	sent             int
	fired            bool
	rejectDDL        bool
	autocommit       string
	isolation        string
	pauseReservation bool
	paused           bool
	committed        chan struct{}
	release          chan struct{}
}

type runnerNativeConnector struct {
	driver.Connector
	fault *runnerNativeCommitFault
}

func (c runnerNativeConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &runnerNativeFaultConn{Conn: conn.(*stdlib.Conn), fault: c.fault}, nil
}

type runnerNativeFaultConn struct {
	*stdlib.Conn
	fault    *runnerNativeCommitFault
	dispatch bool
}

func (c *runnerNativeFaultConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	tx, err := c.Conn.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	c.dispatch = false
	return &runnerNativeFaultTx{Tx: tx, conn: c}, nil
}

func (c *runnerNativeFaultConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	c.fault.mu.Lock()
	match := query == c.fault.statement
	if match {
		c.fault.queries++
		c.dispatch = true
	}
	reject := match && c.fault.rejectDDL
	c.fault.mu.Unlock()
	if reject {
		return nil, errors.New("fixture rejected dispatch before sending application DDL")
	}
	if match {
		// Inspect the actual same server transaction immediately before DDL.
		var autocommit, isolation string
		if err := c.Conn.Conn().QueryRow(ctx, "SHOW autocommit_before_ddl").Scan(&autocommit); err != nil {
			return nil, errors.New("fault proof cannot observe effective DDL autocommit")
		}
		if err := c.Conn.Conn().QueryRow(ctx, "SHOW transaction_isolation").Scan(&isolation); err != nil {
			return nil, errors.New("fault proof cannot observe effective transaction isolation")
		}
		c.fault.mu.Lock()
		c.fault.autocommit, c.fault.isolation = autocommit, isolation
		c.fault.sent++
		c.fault.mu.Unlock()
	}
	return c.Conn.ExecContext(ctx, query, args)
}

type runnerNativeFaultTx struct {
	driver.Tx
	conn *runnerNativeFaultConn
}

func (tx *runnerNativeFaultTx) Commit() error {
	if err := tx.Tx.Commit(); err != nil {
		return err
	}
	tx.conn.fault.mu.Lock()
	if tx.conn.fault.pauseReservation && !tx.conn.dispatch && !tx.conn.fault.paused {
		tx.conn.fault.paused = true
		close(tx.conn.fault.committed)
		tx.conn.fault.mu.Unlock()
		select {
		case <-tx.conn.fault.release:
			return nil
		case <-time.After(20 * time.Second):
			return errors.New("fixture reservation acknowledgement wait expired")
		}
	}
	if tx.conn.dispatch && !tx.conn.fault.fired {
		tx.conn.fault.fired = true
		tx.conn.fault.mu.Unlock()
		return io.EOF
	}
	tx.conn.fault.mu.Unlock()
	return nil
}

func runnerNativeFaultDB(t *testing.T, f *runnerNativeFixture, fault *runnerNativeCommitFault) *sql.DB {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	conn, err := f.db.Conn(ctx)
	if err != nil {
		t.Fatal("reserve verified fixture connection configuration")
	}
	var cfg *pgx.ConnConfig
	rawErr := conn.Raw(func(raw any) error {
		cfg = raw.(*stdlib.Conn).Conn().Config().Copy()
		return nil
	})
	closeErr := conn.Close()
	if rawErr != nil || closeErr != nil || cfg == nil {
		t.Fatal("copy verified loopback/TLS driver configuration")
	}
	// Force the opposite session default on every fresh official connection.
	// The production runner must override it inside its own dispatch transaction.
	cfg.RuntimeParams["autocommit_before_ddl"] = "true"
	cfg.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
	db := sql.OpenDB(runnerNativeConnector{Connector: stdlib.GetConnector(*cfg), fault: fault})
	db.SetMaxOpenConns(3)
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error("close real commit-fault client pool")
		}
	})
	var inherited string
	if err := db.QueryRowContext(ctx, "SHOW autocommit_before_ddl").Scan(&inherited); err != nil || inherited != "on" {
		t.Fatal("official connection did not inherit forced DDL autocommit before runner override")
	}
	return db
}

func TestCockroachRunnerNativeCommittedDriverErrorResumesWithoutReplay(t *testing.T) {
	for _, dir := range []migrate.Direction{migrate.Up, migrate.Down} {
		t.Run(dir.String(), func(t *testing.T) {
			f := runnerNativeOpen(t)
			direct := f.runner(t, f.db, f.catalog)
			ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
			defer cancel()
			if err := direct.Initialize(ctx); err != nil {
				t.Fatal("initialize commit-fault target")
			}
			if dir == migrate.Down {
				up := runnerNativePlan(t, ctx, direct, migrate.Up)
				if _, err := direct.Execute(ctx, migrate.Up, up.ID); err != nil {
					t.Fatal("seed applied table before lost DROP acknowledgement")
				}
			}
			plan := runnerNativePlan(t, ctx, direct, dir)
			beforeOID := f.oid(t, runnerNativeTable)
			fault := &runnerNativeCommitFault{statement: plan.SQL}
			wrapped := f.runner(t, runnerNativeFaultDB(t, f, fault), f.catalog)
			_, err := wrapped.Execute(ctx, dir, plan.ID)
			if !errors.Is(err, migrate.ErrCommitOutcomeUnknown) || !errors.Is(err, migrate.ErrDirty) {
				t.Fatal("successful real COMMIT followed by driver EOF did not preserve dirty unknown outcome")
			}
			fault.mu.Lock()
			fired, count, autocommit, isolation := fault.fired, fault.queries, fault.autocommit, fault.isolation
			fault.mu.Unlock()
			if !fired || count != 1 || autocommit != "off" || isolation != "serializable" {
				t.Fatalf("dispatch fault boundary or effective settings wrong: fired=%v count=%d autocommit=%s isolation=%s", fired, count, autocommit, isolation)
			}
			oid := f.oid(t, runnerNativeTable)
			if (dir == migrate.Up && oid == 0) || (dir == migrate.Down && oid != 0) {
				t.Fatal("actual committed physical outcome differs from exact dispatched DDL")
			}
			// A fresh official pool observes the same counter, with the one-shot
			// commit fault already spent, so recovery DDL would also be detected.
			recovery := f.runner(t, runnerNativeFaultDB(t, f, fault), nil)
			claim, err := recovery.InspectClaim(ctx)
			if err != nil || claim == nil || claim.Token == "" || !claim.CanResume || claim.CanCancel {
				t.Fatal("fresh source-free inspector did not prove committed outcome")
			}
			if claim.SQL != plan.SQL || claim.Version != "1" || claim.Table != runnerNativeTable || claim.Direction != dir || claim.BeforeOID != beforeOID || claim.AfterOID != oid || claim.ObservedOID != oid {
				t.Fatal("persisted witness does not bind exact reviewed SQL and physical before/after OIDs")
			}
			before := f.journal(t)
			if err := recovery.Resume(ctx, strings.Repeat("f", 32)); !errors.Is(err, migrate.ErrPlanChanged) || f.journal(t) != before {
				t.Fatal("incorrect recovery token changed durable claim")
			}
			if err := recovery.CancelClaim(ctx, claim.Token); err == nil || f.journal(t) != before {
				t.Fatal("operator cancellation erased a committed original operation")
			}
			if err := recovery.Resume(ctx, claim.Token); err != nil {
				t.Fatal("fresh source-free resume failed for proven committed outcome")
			}
			if remaining, err := recovery.InspectClaim(ctx); err != nil || remaining != nil {
				t.Fatal("positive recovery left a pending claim")
			}
			if dir == migrate.Up {
				f.assertPublished(t, 1, oid)
			} else {
				f.assertPublished(t, 0, 0)
			}
			if f.oid(t, runnerNativeTable) != oid {
				t.Fatal("recovery changed physical table incarnation")
			}
			before = f.journal(t)
			if err := recovery.Resume(ctx, claim.Token); err != nil || f.journal(t) != before {
				t.Fatal("idempotent exact-token resume changed finalized state")
			}
			fault.mu.Lock()
			count = fault.queries
			fault.mu.Unlock()
			if count != 1 {
				t.Fatal("recovery replayed application DDL")
			}
			t.Log("official driver committed real DDL+witness, then test wrapper returned EOF; direct source-free recovery observed commit without replay (not a network-loss proof)")
		})
	}
}

func TestCockroachRunnerNativeCancellationFencesDelayedExecutor(t *testing.T) {
	f := runnerNativeOpen(t)
	direct := f.runner(t, f.db, f.catalog)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	if err := direct.Initialize(ctx); err != nil {
		t.Fatal("initialize delayed executor target")
	}
	plan := runnerNativePlan(t, ctx, direct, migrate.Up)
	fault := &runnerNativeCommitFault{statement: plan.SQL, pauseReservation: true, committed: make(chan struct{}), release: make(chan struct{})}
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(fault.release) }) }
	wrapped := f.runner(t, runnerNativeFaultDB(t, f, fault), f.catalog)
	result := make(chan error, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, err := wrapped.Execute(ctx, migrate.Up, plan.ID)
		result <- err
	}()
	t.Cleanup(func() {
		release()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("delayed executor client did not terminate")
		}
	})
	select {
	case <-fault.committed:
	case <-ctx.Done():
		t.Fatal("reservation did not commit before acknowledgement was held")
	}
	// This pool has no driver pause: cancellation races the delayed executor,
	// after the reservation is durable and its real database locks are released.
	operator := f.runner(t, f.db, nil)
	claim, err := operator.InspectClaim(ctx)
	if err != nil || claim == nil || !claim.CanCancel || claim.CanResume {
		t.Fatal("operator cannot inspect the durable undispatched reservation")
	}
	if err := operator.CancelClaim(ctx, claim.Token); err != nil {
		t.Fatal("operator cannot cancel delayed undispatched executor")
	}
	release()
	select {
	case err := <-result:
		if !errors.Is(err, migrate.ErrPlanChanged) || errors.Is(err, migrate.ErrDirty) {
			t.Fatal("canceled delayed executor must return clean plan_changed")
		}
	case <-ctx.Done():
		t.Fatal("delayed executor did not observe its cancellation fence")
	}
	if active, err := operator.InspectClaim(ctx); err != nil || active != nil || f.oid(t, runnerNativeTable) != 0 {
		t.Fatal("delayed executor crossed the cancellation fence")
	}
	f.assertPublished(t, 0, 0)
	fault.mu.Lock()
	attempts, sent := fault.queries, fault.sent
	fault.mu.Unlock()
	if attempts != 0 || sent != 0 {
		t.Fatalf("delayed canceled executor attempted DDL: attempts=%d sent=%d", attempts, sent)
	}
}

func TestCockroachRunnerNativeSourceFreeCancellation(t *testing.T) {
	f := runnerNativeOpen(t)
	direct := f.runner(t, f.db, f.catalog)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	if err := direct.Initialize(ctx); err != nil {
		t.Fatal("initialize cancellation target")
	}
	plan := runnerNativePlan(t, ctx, direct, migrate.Up)
	fault := &runnerNativeCommitFault{statement: plan.SQL, rejectDDL: true}
	wrapped := f.runner(t, runnerNativeFaultDB(t, f, fault), f.catalog)
	if _, err := wrapped.Execute(ctx, migrate.Up, plan.ID); !errors.Is(err, migrate.ErrDirty) {
		t.Fatal("undispatched operation did not retain its durable claim")
	}
	recovery := f.runner(t, runnerNativeFaultDB(t, f, fault), nil)
	claim, err := recovery.InspectClaim(ctx)
	if err != nil || claim == nil || !claim.CanCancel || claim.CanResume || f.oid(t, runnerNativeTable) != 0 {
		t.Fatal("fresh source-free inspection did not prove unchanged initial state")
	}
	before := f.journal(t)
	if err := recovery.CancelClaim(ctx, strings.Repeat("f", 32)); !errors.Is(err, migrate.ErrPlanChanged) || f.journal(t) != before {
		t.Fatal("wrong cancellation token changed original claim")
	}
	if err := recovery.Resume(ctx, claim.Token); err == nil || f.journal(t) != before {
		t.Fatal("unexecuted operation was published as applied")
	}
	if err := recovery.CancelClaim(ctx, claim.Token); err != nil {
		t.Fatal("explicit cancellation could not fence the undispatched claim")
	}
	if active, err := recovery.InspectClaim(ctx); err != nil || active != nil || f.oid(t, runnerNativeTable) != 0 {
		t.Fatal("cancellation did not leave clean unchanged application state")
	}
	f.assertPublished(t, 0, 0)
	fresh := runnerNativePlan(t, ctx, direct, migrate.Up)
	if fresh.ID == plan.ID || fresh.Version != "1" {
		t.Fatal("cancellation did not invalidate the original approval")
	}
	before = f.journal(t)
	if _, err := direct.Execute(ctx, migrate.Up, plan.ID); !errors.Is(err, migrate.ErrPlanChanged) || f.journal(t) != before {
		t.Fatal("canceled approval was dispatched again")
	}
	fault.mu.Lock()
	attempts, sent := fault.queries, fault.sent
	fault.mu.Unlock()
	if attempts != 1 || sent != 0 {
		t.Fatalf("cancellation performed application DDL: attempts=%d sent=%d", attempts, sent)
	}
}
