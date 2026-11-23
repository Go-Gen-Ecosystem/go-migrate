//go:build cgo

// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package migrate

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

func openSQLiteDriver(t *testing.T, driver, path string) *sql.DB {
	t.Helper()
	params := "?_busy_timeout=10000&_txlock=immediate"
	if driver == "sqlite" {
		params = "?_pragma=busy_timeout(10000)&_txlock=immediate"
	}
	db, err := sql.Open(driver, path+params)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close %s database: %v", driver, err)
		}
	})
	if err := db.PingContext(t.Context()); err != nil {
		t.Fatalf("open %s database: %v", driver, err)
	}
	return db
}

func TestSQLite3CGOConformance(t *testing.T) {
	// Reuse the real SQLite scenarios, changing only the driver and public
	// dialect alias. No server fixture or optional integration flag is needed.
	tg := targets()[0]
	tg.dialect = "sqlite3-cgo"
	tg.open = func(t *testing.T) *sql.DB {
		return openSQLiteDriver(t, "sqlite3", filepath.Join(t.TempDir(), "native.db"))
	}
	tests := []struct {
		name string
		run  func(*testing.T, target)
	}{
		{"lifecycle", conformLifecycle},
		{"transactional failure", func(t *testing.T, tg target) { conformFailure(t, tg, false) }},
		{"nontransactional recovery", func(t *testing.T, tg target) { conformFailure(t, tg, true) }},
		{"scoped repair", conformScopedRepair},
		{"callback recovery", conformRunCallbackRecovery},
		{"trigger SQL", conformSpecial},
		{"concurrent runs", conformConcurrent},
		{"read-only preview", conformReadOnly},
		{"shipped examples", conformExamples},
		{"one-connection pool", conformSingleConn},
		{"baseline", conformBaselineOnMigrate},
		{"history identity and rollbacks", conformIdentity},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) { tc.run(t, tg) })
	}
}

func TestSQLite3CGOCrossDriverApproval(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "shared.db")
	native := openSQLiteDriver(t, "sqlite3", path)
	pure := openSQLiteDriver(t, "sqlite", path)
	nativeM, err := New(native, "sqlite3-cgo", WithFS(lifecycle))
	if err != nil {
		t.Fatal(err)
	}
	pureM, err := New(pure, "sqlite", WithFS(lifecycle))
	if err != nil {
		t.Fatal(err)
	}
	_, nativeID, err := nativeM.PlanWithID(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	_, pureID, err := pureM.PlanWithID(ctx, "")
	if err != nil || nativeID == "" || nativeID != pureID {
		t.Fatalf("same file approval IDs differ: native=%q pure=%q err=%v", nativeID, pureID, err)
	}
	foreign := openSQLiteDriver(t, "sqlite3", filepath.Join(t.TempDir(), "foreign.db"))
	foreignM, err := New(foreign, "sqlite3-cgo", WithFS(lifecycle))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := foreignM.Up(ctx, ExpectTargetPlan(pureID)); !errors.Is(err, ErrPlanChanged) {
		t.Fatalf("cross-file approval = %v, want ErrPlanChanged", err)
	}
	if n := count(t, foreign, "SELECT COUNT(*) FROM sqlite_master WHERE name NOT LIKE 'sqlite_%'"); n != 0 {
		t.Fatalf("rejected approval created %d tables or indexes", n)
	}
	result, err := nativeM.Up(ctx, ExpectTargetPlan(pureID))
	if err != nil {
		t.Fatal(err)
	}
	eq(t, versions(result), []string{"1", "2", "10"})
	if _, err := pureM.Up(ctx, ExpectTargetPlan(pureID)); !errors.Is(err, ErrPlanChanged) {
		t.Fatalf("stale cross-driver approval = %v, want ErrPlanChanged", err)
	}
	rollback := DownTarget{To: "0"}
	_, downID, err := nativeM.PlanDownWithID(ctx, rollback)
	if err != nil {
		t.Fatal(err)
	}
	result, err = pureM.Down(ctx, rollback, ExpectTargetPlan(downID))
	if err != nil {
		t.Fatal(err)
	}
	eq(t, versions(result), []string{"10", "2", "1"})
	if tableExists(t, native, "users") || tableExists(t, native, "posts") {
		t.Fatal("pure-Go rollback left native-driver application tables")
	}
}

func TestSQLite3CGOCrossDriverChecksum(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "checksum.db")
	native := openSQLiteDriver(t, "sqlite3", path)
	pure := openSQLiteDriver(t, "sqlite", path)
	const original = "-- +migrate Up\nCREATE TABLE a (id INTEGER);\n-- +migrate Down\nDROP TABLE a;"
	m, err := New(native, "sqlite3-cgo", WithFS(files("1_a.sql", original)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Up(ctx); err != nil {
		t.Fatal(err)
	}
	lineEndings, err := New(pure, "sqlite", WithFS(files("1_a.sql", strings.ReplaceAll(original, "\n", "\r\n"))))
	if err != nil {
		t.Fatal(err)
	}
	if err := lineEndings.Validate(ctx); err != nil {
		t.Fatalf("cross-driver line-ending change caused checksum drift: %v", err)
	}
	changed := files("1_a.sql", strings.ReplaceAll(original, "INTEGER", "BIGINT"), "2_b.sql", "CREATE TABLE b (id INTEGER);")
	for _, tc := range []struct {
		name string
		db   *sql.DB
	}{{"sqlite", pure}, {"sqlite3-cgo", native}} {
		t.Run(tc.name, func(t *testing.T) {
			edited, err := New(tc.db, tc.name, WithFS(changed))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := edited.Up(ctx); !errors.Is(err, ErrChecksumMismatch) {
				t.Fatalf("significant edit = %v, want ErrChecksumMismatch", err)
			}
			if tableExists(t, tc.db, "b") {
				t.Fatal("checksum drift did not block pending migration")
			}
		})
	}
}

func TestSQLite3CGOCrossDriverLock(t *testing.T) {
	for _, nativeHolds := range []bool{true, false} {
		name := "native holds"
		if !nativeHolds {
			name = "pure-Go holds"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			var workers sync.WaitGroup
			defer workers.Wait()
			defer cancel()
			path := filepath.Join(t.TempDir(), "locked.db")
			native := openSQLiteDriver(t, "sqlite3", path)
			pure := openSQLiteDriver(t, "sqlite", path)
			native.SetMaxOpenConns(1)
			pure.SetMaxOpenConns(1)
			if _, err := native.ExecContext(ctx, "CREATE TABLE effects (id INTEGER)"); err != nil {
				t.Fatal(err)
			}
			holderDB, contenderDB := native, pure
			holderDialect, contenderDialect := "sqlite3-cgo", "sqlite"
			if !nativeHolds {
				holderDB, contenderDB = pure, native
				holderDialect, contenderDialect = contenderDialect, holderDialect
			}
			started, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			defer unblock()
			fsys := files("1_once.sql", "INSERT INTO effects VALUES (1);")
			holder, err := New(holderDB, holderDialect, WithFS(fsys), WithHooks(Hooks{
				Before: func(ctx context.Context, _ Event) error {
					close(started)
					select {
					case <-release:
						return nil
					case <-ctx.Done():
						return ctx.Err()
					}
				},
			}))
			if err != nil {
				t.Fatal(err)
			}
			contender, err := New(contenderDB, contenderDialect, WithFS(fsys), WithLockWait(0))
			if err != nil {
				t.Fatal(err)
			}
			type outcome struct {
				result *Result
				err    error
			}
			done := make(chan outcome, 1)
			workers.Go(func() {
				result, err := holder.Up(ctx)
				done <- outcome{result, err}
			})
			select {
			case <-started:
			case out := <-done:
				t.Fatalf("holder stopped before locking: %+v, %v", out.result, out.err)
			case <-ctx.Done():
				t.Fatal("holder did not reach migration while holding lock")
			}
			blocked, err := contender.Up(ctx)
			if !errors.Is(err, ErrLockTimeout) || blocked == nil || len(blocked.Applied) != 0 {
				t.Fatalf("concurrent cross-driver attempt = %+v, %v; want lock timeout and no effects", blocked, err)
			}
			unblock()
			out := <-done
			if out.err != nil || out.result == nil || len(out.result.Applied) != 1 {
				t.Fatalf("holder = %+v, %v", out.result, out.err)
			}
			after, err := contender.Up(ctx)
			if err != nil || after == nil || len(after.Applied) != 0 {
				t.Fatalf("contender after release = %+v, %v", after, err)
			}
			if n := count(t, native, "SELECT COUNT(*) FROM effects"); n != 1 {
				t.Fatalf("effects = %d, want exactly one", n)
			}
			var rows, successful, ranks int
			query := "SELECT COUNT(*), COALESCE(SUM(success), 0), COALESCE(SUM(installed_rank), 0) FROM " +
				historyTable(target{dialect: "sqlite3-cgo"})
			if err := pure.QueryRowContext(ctx, query).Scan(&rows, &successful, &ranks); err != nil {
				t.Fatal(err)
			}
			if rows != 1 || successful != 1 || ranks != 1 {
				t.Fatalf("history rows=%d successes=%d rank sum=%d, want one of each", rows, successful, ranks)
			}
		})
	}
}
