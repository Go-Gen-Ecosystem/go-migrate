// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package yugabytedb

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/binary"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	migrate "github.com/go-gen-ecosystem/go-migrate"
)

// ErrDatabase classifies a YSQL connection or statement failure. Driver
// configurations and server-controlled error messages are kept out of reports.
var ErrDatabase = errors.New("YugabyteDB database request failed")

func ysqlDBError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	for _, cause := range []error{context.Canceled, context.DeadlineExceeded} {
		if errors.Is(err, cause) {
			return errors.Join(ErrDatabase, cause)
		}
	}
	return errors.Join(ErrDatabase, ctx.Err())
}

type sqlBackend struct {
	db     *sql.DB
	schema string
}

type ysqlSession struct {
	conn   *sql.Conn
	schema string
}

// locked bounds connection checkout and lock acquisition together. The server
// session that owns the advisory lock also submits DDL and journal mutations.
func (b sqlBackend) locked(ctx context.Context, action func(lockedBackend) error) (result error) {
	if ctx == nil || action == nil || b.db == nil {
		return migrate.ErrInvalidArgument
	}
	wait, stop := context.WithTimeoutCause(ctx, 30*time.Second, migrate.ErrLockTimeout)
	defer func() {
		if result != nil && errors.Is(context.Cause(wait), migrate.ErrLockTimeout) {
			result = errors.Join(migrate.ErrLockTimeout, result)
		}
		stop()
	}()
	conn, err := b.db.Conn(wait)
	if err != nil {
		return ysqlDBError(wait, err)
	}
	reusable := false
	defer func() {
		if !reusable {
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
		_ = conn.Close()
	}()

	// A borrowed connection with a manually opened transaction could acknowledge
	// journal writes that are not durable. Check the PostgreSQL wire status before
	// changing any settings. The native transport supports pgx v5's stdlib driver.
	err = conn.Raw(func(raw any) error {
		client, ok := raw.(interface{ Conn() *pgx.Conn })
		if !ok {
			return migrate.ErrUnsupportedDialect
		}
		if client.Conn().PgConn().TxStatus() != 'I' {
			return ErrControlState
		}
		return nil
	})
	if err != nil {
		return err
	}
	var prior string
	if err = conn.QueryRowContext(wait, "SELECT pg_catalog.current_setting('search_path')").Scan(&prior); err != nil {
		return ysqlDBError(wait, err)
	}
	if _, err = conn.ExecContext(wait, "SET SESSION search_path = pg_catalog"); err != nil {
		return ysqlDBError(wait, err)
	}
	s := &ysqlSession{conn: conn, schema: b.schema}
	target, err := s.target(wait)
	if err != nil {
		return err
	}
	hash := sha256.Sum256([]byte("go-migrate/ysql/lock/" + target.Identity))
	key := int64(binary.BigEndian.Uint64(hash[:8]))
	if err = takeYSQLLock(wait, conn, key); err != nil {
		return err
	}
	stop()
	// In a failed or canceled session, dropping the physical connection also
	// releases any remaining lock. Cleanup gets its own short deadline.
	defer func() {
		clean, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		var unlocked bool
		if err := conn.QueryRowContext(clean, "SELECT pg_catalog.pg_advisory_unlock($1)", key).Scan(&unlocked); err != nil || !unlocked {
			result = errors.Join(result, migrate.ErrLockLost, ysqlDBError(clean, err))
			return
		}
		if _, err := conn.ExecContext(clean, "SELECT pg_catalog.set_config('search_path',$1,false)", prior); err != nil {
			result = errors.Join(result, ysqlDBError(clean, err))
			return
		}
		reusable = true
	}()
	return action(s)
}

func takeYSQLLock(ctx context.Context, conn *sql.Conn, key int64) error {
	for delay := 20 * time.Millisecond; ; delay = min(250*time.Millisecond, delay*2) {
		var acquired bool
		if err := conn.QueryRowContext(ctx, "SELECT pg_catalog.pg_try_advisory_lock($1)", key).Scan(&acquired); err != nil {
			return ysqlDBError(ctx, err)
		}
		if acquired {
			return nil
		}
		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		}
	}
}

func (s *ysqlSession) target(ctx context.Context) (targetEvidence, error) {
	return inspectTarget(ctx, s.conn, s.schema)
}

func (s *ysqlSession) object(ctx context.Context, name string) (tableEvidence, error) {
	target, err := s.target(ctx)
	if err != nil {
		return tableEvidence{}, err
	}
	return inspectTable(ctx, s.conn, target, name)
}

func (s *ysqlSession) dispatch(ctx context.Context, statement string) error {
	_, err := s.conn.ExecContext(ctx, statement)
	return ysqlDBError(ctx, err)
}
