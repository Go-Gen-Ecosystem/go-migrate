//go:build cgo && libsqlite3

// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package sqlcipher

/*
#include <sqlite3.h>
static int gomigrate_sqlcipher_has_uri(void) {
	return sqlite3_libversion_number() >= 3007007 &&
		!sqlite3_compileoption_used("OMIT_URI");
}
*/
import "C"

import (
	"context"
	"database/sql/driver"
	"errors"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/go-gen-ecosystem/go-migrate/internal/sqlcipherpool"
	sqlite3 "github.com/mattn/go-sqlite3"
)

type keyedConnector struct {
	filename string
	key      string
}

func (*keyedConnector) String() string        { return "SQLCipher private connector" }
func (*keyedConnector) GoString() string      { return "SQLCipher private connector" }
func (*keyedConnector) Driver() driver.Driver { return sqlcipherpool.Driver{} }

func newConnector(ctx context.Context, filename, key string) (driver.Connector, error) {
	if C.gomigrate_sqlcipher_has_uri() == 0 {
		return nil, ErrUnsupported
	}
	// The memory probe carries no caller key or path. Its URI cannot select a
	// disk database, and the external library must demonstrate a real cipher.
	probeURI := "file::memory:?" + uriOptions(strings.Repeat("0", 64), true).Encode()
	probe, err := nativeOpen(ctx, probeURI, ErrUnsupported)
	if err != nil {
		return nil, err
	}
	version, queryErr := scalar(ctx, probe, "PRAGMA cipher_version")
	if queryErr != nil || !supportedVersion(version) {
		err = redact(ctx, ErrUnsupported, queryErr)
	}
	closeErr := probe.Close()
	if err != nil {
		return nil, err
	}
	if closeErr != nil {
		return nil, redact(ctx, ErrUnsupported, closeErr)
	}
	if err := diskFile(ctx, filename); err != nil {
		return nil, err
	}
	return &keyedConnector{filename: filename, key: key}, nil
}

func uriOptions(key string, memory bool) url.Values {
	options := url.Values{"key": {"x'" + key + "'"}, "_busy_timeout": {"10000"}, "_txlock": {"immediate"}}
	if memory {
		options.Set("mode", "memory")
		options.Set("cache", "private")
	}
	return options
}

func (c *keyedConnector) Connect(ctx context.Context) (driver.Conn, error) {
	if ctx == nil {
		return nil, ErrInvalidConfig
	}
	if err := diskFile(ctx, c.filename); err != nil {
		return nil, err
	}
	path := filepath.ToSlash(c.filename)
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	u := url.URL{Scheme: "file", Path: path, RawQuery: uriOptions(c.key, false).Encode()}
	conn, err := nativeOpen(ctx, u.String(), ErrKeyDenied)
	if err != nil {
		return nil, err
	}
	if err := verify(ctx, conn); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

func diskFile(ctx context.Context, filename string) error {
	if err := ctx.Err(); err != nil {
		return redact(ctx, ErrKeyDenied, err)
	}
	info, err := os.Lstat(filename)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return redact(ctx, ErrKeyDenied, err)
	}
	if !info.Mode().IsRegular() {
		return ErrInvalidConfig
	}
	return nil
}

func nativeOpen(ctx context.Context, dsn string, failure error) (driver.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, redact(ctx, failure, err)
	}
	conn, err := (&sqlite3.SQLiteDriver{}).Open(dsn)
	if err != nil {
		return nil, redact(ctx, failure, err)
	}
	if err := ctx.Err(); err != nil {
		_ = conn.Close()
		return nil, redact(ctx, failure, err)
	}
	return conn, nil
}

func verify(ctx context.Context, conn driver.Conn) error {
	version, err := scalar(ctx, conn, "PRAGMA cipher_version")
	if err != nil || !supportedVersion(version) {
		return redact(ctx, ErrUnsupported, err)
	}
	status, err := scalar(ctx, conn, "PRAGMA cipher_status")
	if err != nil {
		return redact(ctx, ErrUnsupported, err)
	}
	if status != int64(1) && status != "1" {
		return ErrKeyDenied
	}
	count, err := scalar(ctx, conn, "SELECT count(*) FROM main.sqlite_schema")
	if err != nil {
		return redact(ctx, ErrKeyDenied, err)
	}
	if n, ok := count.(int64); !ok || n < 0 {
		return ErrKeyDenied
	}
	if err := ctx.Err(); err != nil {
		return redact(ctx, ErrKeyDenied, err)
	}
	return nil
}

func scalar(ctx context.Context, conn driver.Conn, query string) (driver.Value, error) {
	queryer, ok := conn.(driver.QueryerContext)
	if !ok {
		return nil, ErrUnsupported
	}
	rows, err := queryer.QueryContext(ctx, query, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	if len(rows.Columns()) != 1 {
		return nil, ErrUnsupported
	}
	values := make([]driver.Value, 1)
	if err := rows.Next(values); err != nil {
		return nil, err
	}
	value := values[0]
	if err := rows.Next(values); err != io.EOF {
		if err != nil {
			return nil, err
		}
		return nil, ErrUnsupported
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	return value, nil
}

func supportedVersion(value driver.Value) bool {
	text, ok := value.(string)
	if !ok {
		return false
	}
	fields := strings.Fields(text)
	if len(fields) == 0 {
		return false
	}
	parts := strings.Split(fields[0], ".")
	if len(parts) != 3 || parts[0] != "4" {
		return false
	}
	minor, err := strconv.Atoi(parts[1])
	if err != nil || minor < 12 {
		return false
	}
	patch, err := strconv.Atoi(parts[2])
	return err == nil && patch >= 0
}
