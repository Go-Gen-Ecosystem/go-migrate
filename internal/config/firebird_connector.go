// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package config

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"time"

	_ "github.com/nakagami/firebirdsql" // registers the pure-Go DriverContext
)

type firebirdConnector struct {
	driver.Connector
	timeout time.Duration
}

func newFirebirdConnector(dsn string, timeout time.Duration) (*firebirdConnector, error) {
	// The driver's concrete type and connector are private. Obtain its public
	// DriverContext through database/sql without opening a network connection.
	registration, err := sql.Open("firebirdsql", dsn)
	if err != nil {
		return nil, ErrFirebirdConfig
	}
	defer func() { _ = registration.Close() }()
	native, ok := registration.Driver().(driver.DriverContext)
	if !ok {
		return nil, ErrFirebirdConfig
	}
	connector, err := native.OpenConnector(dsn)
	if err != nil {
		return nil, ErrFirebirdConfig
	}
	return &firebirdConnector{Connector: connector, timeout: timeout}, nil
}

func (c *firebirdConnector) Connect(ctx context.Context) (driver.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, firebirdConnectError(ctx, err)
	}
	if err := verifyFirebirdConnection(ctx, conn); err != nil {
		_ = conn.Close()
		return nil, firebirdConnectError(ctx, err)
	}
	if err := firebirdContextError(ctx, nil); err != nil {
		_ = conn.Close()
		return nil, errors.Join(ErrFirebirdConnect, err)
	}
	return conn, nil
}

const firebirdConnectionQuery = `SELECT TRIM(a.MON$AUTH_METHOD), CASE WHEN a.MON$WIRE_ENCRYPTED THEN 1 ELSE 0 END,
TRIM(a.MON$WIRE_CRYPT_PLUGIN), TRIM(c.RDB$CHARACTER_SET_NAME), (SELECT MON$SQL_DIALECT FROM MON$DATABASE)
FROM MON$ATTACHMENTS a JOIN RDB$CHARACTER_SETS c ON c.RDB$CHARACTER_SET_ID = a.MON$CHARACTER_SET_ID
WHERE a.MON$ATTACHMENT_ID = CURRENT_CONNECTION`

func verifyFirebirdConnection(ctx context.Context, conn driver.Conn) (err error) {
	wire, ok := conn.(interface{ WireCipher() string })
	if !ok || !firebirdCipher(wire.WireCipher()) {
		return ErrFirebirdConnect
	}
	begin, ok := conn.(driver.ConnBeginTx)
	if !ok {
		return ErrFirebirdConnect
	}
	query, ok := conn.(driver.QueryerContext)
	if !ok {
		return ErrFirebirdConnect
	}
	tx, err := begin.BeginTx(ctx, driver.TxOptions{Isolation: driver.IsolationLevel(sql.LevelReadCommitted), ReadOnly: true})
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, tx.Rollback()) }()
	rows, err := query.QueryContext(ctx, firebirdConnectionQuery, nil)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	if len(rows.Columns()) != 5 {
		return ErrFirebirdConnect
	}
	var values [5]driver.Value
	if err := rows.Next(values[:]); err != nil {
		return err
	}
	if values[0] != "Srp256" || values[1] != int64(1) || values[2] != wire.WireCipher() || values[3] != "UTF8" || values[4] != int64(3) {
		return ErrFirebirdConnect
	}
	if err := rows.Next(values[:]); !errors.Is(err, io.EOF) {
		return errors.Join(ErrFirebirdConnect, err)
	}
	return nil
}

func firebirdCipher(name string) bool { return name == "ChaCha64" || name == "ChaCha" }

func firebirdConnectError(ctx context.Context, err error) error {
	return errors.Join(ErrFirebirdConnect, firebirdContextError(ctx, err))
}

func firebirdContextError(ctx context.Context, err error) error {
	if cause := ctx.Err(); cause != nil {
		return cause
	}
	for _, cause := range []error{context.Canceled, context.DeadlineExceeded} {
		if errors.Is(err, cause) {
			return cause
		}
	}
	if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
		return context.DeadlineExceeded
	}
	return nil
}
