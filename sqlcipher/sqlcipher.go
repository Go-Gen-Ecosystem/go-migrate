// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

// Package sqlcipher opens strictly keyed SQLite-compatible pools through an
// explicitly selected external SQLCipher 4 backend. Ordinary builds fail closed
// before a target file is opened; this package never falls back to plaintext.
package sqlcipher

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/go-gen-ecosystem/go-migrate/internal/localdbpath"
	"github.com/go-gen-ecosystem/go-migrate/internal/sqlcipherpool"
)

var (
	// ErrInvalidConfig identifies an invalid disk filename or 32-byte raw key.
	ErrInvalidConfig = errors.New("invalid SQLCipher disk filename or 64-hex raw key")
	// ErrUnsupported identifies an unavailable build or unverified cipher API.
	ErrUnsupported = errors.New("SQLCipher requires the explicitly linked SQLCipher 4.12+ external backend")
	// ErrKeyDenied identifies a denied open or a key that could not verify the
	// main schema. The original diagnostic, filename and key are never returned.
	ErrKeyDenied = errors.New("SQLCipher access denied or encryption key could not verify the database")
)

// Open opens a regular local disk filename with exactly 64 hexadecimal key
// characters. Paths are not DSNs: URI schemes, query/fragment syntax, memory
// databases, network authorities, devices, directories and symlinks are rejected.
// Relative paths are resolved once against the current working directory.
//
// Only cgo+libsqlite3 builds with the pinned driver's one intended SQLCipher 4
// library can succeed. A keyed isolated memory probe verifies cipher support
// before any target-file inspection or open. Every physical target connection
// is keyed inside sqlite3_open_v2, then verifies cipher status and its main schema
// before joining the pool. The pool uses a ten-second busy timeout, immediate
// transactions, and a ten-second initial Ping deadline bounded by ctx.
//
// The underlying driver's synchronous native Open is not preemptible by context;
// cancellation is checked before and after it, and all rejected handles close.
// Callers must exclude concurrent filesystem replacement and own pool Close.
func Open(ctx context.Context, path, hexKey string) (*sql.DB, error) {
	if ctx == nil {
		return nil, ErrInvalidConfig
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	filename, key, err := configuration(path, hexKey)
	if err != nil {
		return nil, err
	}
	pctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	connector, err := newConnector(pctx, filename, key)
	if err != nil {
		return nil, err
	}
	db := sql.OpenDB(connector)
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(4)
	if err := db.PingContext(pctx); err != nil {
		_ = db.Close()
		return nil, redact(pctx, errorKind(err), err)
	}
	if err := pctx.Err(); err != nil {
		_ = db.Close()
		return nil, redact(pctx, ErrKeyDenied, err)
	}
	return db, nil
}

// IsPool identifies the private connector's actual driver identity, rather than
// a caller-supplied dialect or string name. Unrelated SQLite pools are rejected.
func IsPool(db *sql.DB) bool { return sqlcipherpool.Is(db) }

func configuration(path, hexKey string) (string, string, error) {
	filename, ok := localdbpath.Resolve(path)
	if !ok || len(hexKey) != 64 {
		return "", "", ErrInvalidConfig
	}
	for i := range len(hexKey) {
		c := hexKey[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return "", "", ErrInvalidConfig
		}
	}
	return filename, strings.ToLower(hexKey), nil
}

func errorKind(err error) error {
	if errors.Is(err, ErrUnsupported) {
		return ErrUnsupported
	}
	if errors.Is(err, ErrInvalidConfig) {
		return ErrInvalidConfig
	}
	return ErrKeyDenied
}

func redact(ctx context.Context, kind, err error) error {
	if ctx.Err() != nil {
		return errors.Join(kind, ctx.Err())
	}
	if errors.Is(err, context.Canceled) {
		return errors.Join(kind, context.Canceled)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return errors.Join(kind, context.DeadlineExceeded)
	}
	return kind
}
