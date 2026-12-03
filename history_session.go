// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package migrate

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/go-gen-ecosystem/go-migrate/internal/dialect"
	"github.com/go-gen-ecosystem/go-migrate/internal/history"
)

// durableHistoryChange runs a history write outside user transactions. On SQLite
// the lease fence and write commit together, and BEGIN rejects an open user
// transaction. On session-lock engines writes must run in autocommit mode.
func (a *applier) durableHistoryChange(ctx context.Context, change func(history.Querier) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if a.d.Name() != dialect.SQLite {
		if err := a.requireAutocommit(ctx); err != nil {
			return err
		}
		return change(a.conn)
	}
	return a.fencedHistoryTransaction(ctx, func(tx *sql.Tx) error { return change(tx) })
}

func (a *applier) requireAutocommit(ctx context.Context) error {
	switch a.d.Name() {
	case dialect.Postgres:
		return requirePostgresAutocommit(ctx, a.conn)
	case dialect.MySQL:
		return requireMySQLAutocommit(ctx, a.conn)
	case dialect.SQLServer:
		var transactions, implicit int
		if err := a.conn.QueryRowContext(ctx, "SELECT @@TRANCOUNT, @@OPTIONS & 2").Scan(&transactions, &implicit); err != nil {
			return fmt.Errorf("check SQL Server autocommit: %w", err)
		}
		if transactions != 0 || implicit != 0 {
			return errors.New("SQL Server session has an open or implicit transaction")
		}
	case dialect.SQLite:
		tx, err := a.conn.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("check SQLite autocommit: %w", err)
		}
		return tx.Rollback()
	case dialect.Oracle, dialect.DB2:
		// These drivers commit SQL outside database/sql transactions.
	}
	return nil
}

func requireMySQLAutocommit(ctx context.Context, q history.Querier) error {
	var auto bool
	if err := q.QueryRowContext(ctx, "SELECT @@session.autocommit").Scan(&auto); err != nil {
		return fmt.Errorf("check MySQL autocommit: %w", err)
	}
	if !auto {
		return errors.New("MySQL session has autocommit disabled")
	}
	// An explicit transaction is possible even when @@autocommit = 1.
	// A savepoint persists across statements only inside such a transaction.
	const probe = "gomigrate_internal_cb_tx_probe"
	if _, err := q.ExecContext(ctx, "SAVEPOINT "+probe); err != nil {
		return fmt.Errorf("check MySQL transaction state: %w", err)
	}
	_, err := q.ExecContext(ctx, "RELEASE SAVEPOINT "+probe)
	if err == nil {
		return errors.New("MySQL session is inside a transaction")
	}
	// MySQL error 1305 (42000) means the savepoint did not survive. Other
	// failures, including a lost connection, do not establish autocommit.
	// Match the driver's diagnostic without registering a driver here.
	if !strings.HasPrefix(err.Error(), "Error 1305 (42000): ") {
		return fmt.Errorf("check MySQL transaction state: %w", err)
	}
	return nil
}

func (a *applier) fencedHistoryTransaction(ctx context.Context, change func(*sql.Tx) error) error {
	tx, err := a.conn.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin fenced history transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := a.lock.Fence(ctx, tx); err != nil {
		return err
	}
	if err := change(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// requirePostgresAutocommit sets a transaction-local value distinct from
// the current setting. Only an open transaction retains it across two separate
// statements; an aborted transaction rejects the probe altogether.
func requirePostgresAutocommit(ctx context.Context, conn *sql.Conn) error {
	const setting = "gomigrate.internal_transaction_probe"
	var sentinel string
	if err := conn.QueryRowContext(ctx, `SELECT pg_catalog.set_config($1,
		CASE pg_catalog.current_setting($1, true) WHEN '0' THEN '1' ELSE '0' END, true)`, setting).Scan(&sentinel); err != nil {
		return fmt.Errorf("check PostgreSQL autocommit: %w", err)
	}
	var open bool
	if err := conn.QueryRowContext(ctx, "SELECT pg_catalog.current_setting($1, true) IS NOT DISTINCT FROM $2", setting, sentinel).Scan(&open); err != nil {
		return fmt.Errorf("check PostgreSQL autocommit: %w", err)
	}
	if open {
		return errors.New("PostgreSQL session is inside a transaction")
	}
	return nil
}
