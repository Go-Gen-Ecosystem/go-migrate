// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package config

import (
	"context"
	"errors"
	"net/url"
	"strconv"
	"strings"

	"github.com/go-gen-ecosystem/go-migrate/internal/dialect"
)

// SQLiteCGODriver explicitly selects mattn/go-sqlite3. The historical sqlite
// and sqlite3 selectors continue to use the modernc pure-Go driver.
const SQLiteCGODriver = "sqlite3-cgo"

// ErrSQLiteCGODisabled means the selected native driver is absent from this
// build. Opening it never falls back to a different SQLite implementation.
var ErrSQLiteCGODisabled = errors.Join(errors.New("sqlite3-cgo requires a binary built with CGO_ENABLED=1 and a C toolchain"), dialect.ErrUnsupported)

var errSQLiteCGOConfig = errors.New("invalid sqlite3-cgo connection configuration or unavailable database")

func sqliteCGOSelected(db Database) bool {
	return strings.EqualFold(strings.TrimSpace(db.Driver), SQLiteCGODriver)
}

func sqliteCGODSN(db Database) (string, error) {
	dsn := db.DSN
	if dsn == "" {
		dsn = db.Name
	}
	for _, prefix := range []string{"sqlite://", "sqlite3://"} {
		if len(dsn) >= len(prefix) && strings.EqualFold(dsn[:len(prefix)], prefix) {
			dsn = dsn[len(prefix):]
			break
		}
	}
	if dsn == "" {
		return "", ErrNoDatabase
	}
	_, rawQuery, hasQuery := strings.Cut(dsn, "?")
	query, err := url.ParseQuery(rawQuery)
	if err != nil {
		return "", errSQLiteCGOConfig
	}
	appendOption := func(key, value string) {
		switch {
		case !hasQuery:
			dsn += "?"
			hasQuery = true
		case !strings.HasSuffix(dsn, "?") && !strings.HasSuffix(dsn, "&"):
			dsn += "&"
		}
		dsn += key + "=" + value
	}
	_, busyProvided := query["_busy_timeout"]
	_, aliasProvided := query["_timeout"]
	if !busyProvided && !aliasProvided {
		appendOption("_busy_timeout", strconv.Itoa(sqliteBusyTimeoutMS))
	}
	if _, provided := query["_txlock"]; !provided {
		appendOption("_txlock", "immediate")
	}
	return dsn, nil
}

func sqliteCGOConnectError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}
	// Driver parameter diagnostics may echo arbitrary DSN values.
	return errSQLiteCGOConfig
}
