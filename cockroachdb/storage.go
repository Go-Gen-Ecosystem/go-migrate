// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cockroachdb

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"strings"

	migrate "github.com/go-gen-ecosystem/go-migrate"
)

// The closed payload profile bounds 10,000 applied rows to <512 bytes each,
// plus two 64 KiB statement/evidence allowances and 4 KiB control overhead.
// Claimed, executed and completed forms therefore fit below this hard cap.
const maxJournalBytes = 8 << 20

// ErrDatabase identifies a database request failure without server text or
// connection credentials. SQLState remains available on classified failures.
var ErrDatabase = errors.New("cockroachdb database request failed")

type storage struct {
	db     *sql.DB
	schema string
}

type storageDatabaseError string

func (e storageDatabaseError) Error() string    { return ErrDatabase.Error() }
func (e storageDatabaseError) Unwrap() error    { return ErrDatabase }
func (e storageDatabaseError) SQLState() string { return string(e) }

func userSchema(schema string) bool {
	if !statementIdentifier(schema) {
		return false
	}
	lower := strings.ToLower(schema)
	return lower != "system" && lower != "crdb_internal" && lower != "information_schema" && !strings.HasPrefix(lower, "pg_")
}

// transaction never retries its callback or commit. Even SET LOCAL is checked
// on the pinned transaction: an inherited autocommit_before_ddl setting must
// not silently move CREATE and the control update into different transactions.
func (s storage) transaction(ctx context.Context, fn func(*sql.Tx) error) error {
	if ctx == nil || s.db == nil || !userSchema(s.schema) || fn == nil {
		return migrate.ErrInvalidArgument
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return storageError(ctx, err)
	}
	discard := true
	defer func() {
		// A clean commit restores SET LOCAL settings. Failed or uncertain
		// sessions are closed using Raw's documented ErrBadConn contract.
		if discard {
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
		_ = conn.Close()
	}()
	var version string
	if err := conn.QueryRowContext(ctx, "SELECT pg_catalog.version()").Scan(&version); err != nil {
		return storageError(ctx, err)
	}
	if !strings.HasPrefix(version, "CockroachDB ") {
		return migrate.ErrUnsupportedDialect
	}
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return storageError(ctx, err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, "SET LOCAL autocommit_before_ddl = false"); err != nil {
		return storageError(ctx, err)
	}
	if _, err := tx.ExecContext(ctx, "SET LOCAL search_path = pg_catalog"); err != nil {
		return storageError(ctx, err)
	}
	var autocommit, isolation string
	if err := tx.QueryRowContext(ctx, "SHOW autocommit_before_ddl").Scan(&autocommit); err != nil {
		return storageError(ctx, err)
	}
	if err := tx.QueryRowContext(ctx, "SHOW transaction_isolation").Scan(&isolation); err != nil {
		return storageError(ctx, err)
	}
	if autocommit != "off" || isolation != "serializable" {
		return ErrControlState
	}
	if err := fn(tx); err != nil {
		return storageError(ctx, err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		clean := storageError(ctx, err)
		if storageSQLState(err) == "40001" {
			return clean
		}
		return errors.Join(migrate.ErrCommitOutcomeUnknown, clean)
	}
	discard = false
	return nil
}

func storageSQLState(err error) string {
	var state interface{ SQLState() string }
	if errors.As(err, &state) {
		return state.SQLState()
	}
	return ""
}

func storageError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	for _, sentinel := range []error{ErrControlState, ErrDatabase, migrate.ErrApprovalTarget, migrate.ErrPlanChanged, migrate.ErrInvalidArgument, migrate.ErrInvalidVersion, migrate.ErrVersionNotFound, migrate.ErrUnsupportedDialect, migrate.ErrIrreversible, migrate.ErrChecksumMismatch, migrate.ErrMissingMigration, migrate.ErrOutOfOrder, migrate.ErrDirty, migrate.ErrNotEnoughApplied} {
		if errors.Is(err, sentinel) {
			return err
		}
	}
	var cancellation error
	if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
		cancellation = context.Canceled
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		cancellation = context.DeadlineExceeded
	}
	code := storageSQLState(err)
	clean := errors.Join(storageDatabaseError(code), cancellation)
	if code == "40003" || code == "XXA00" {
		return errors.Join(migrate.ErrCommitOutcomeUnknown, clean)
	}
	return clean
}
