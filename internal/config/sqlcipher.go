// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package config

import (
	"context"
	"database/sql"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/go-gen-ecosystem/go-migrate/internal/dialect"
	"github.com/go-gen-ecosystem/go-migrate/internal/sqlcipherpool"
	"github.com/go-gen-ecosystem/go-migrate/sqlcipher"
)

// SQLCipherDriver selects the optional keyed SQLite connector. It never falls
// back to an ordinary SQLite driver when the native implementation is absent.
const SQLCipherDriver = "sqlcipher"

// EnvSQLCipherKey is trusted operator configuration, never a DSN or YAML field.
const EnvSQLCipherKey = "GOMIGRATE_SQLCIPHER_KEY"

func sqlcipherScheme(value string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(value)), "sqlcipher:")
}

func sqlcipherSelected(db Database) bool {
	return strings.EqualFold(strings.TrimSpace(db.Driver), SQLCipherDriver) || sqlcipherScheme(db.DSN) || sqlcipherScheme(db.Name)
}

// sqlcipherPath accepts a plain disk path or an authority-free absolute URI.
// URI parameters are deliberately unavailable: keying is owned by the connector.
func sqlcipherPath(db Database) (string, error) {
	if db.Driver != "" && !strings.EqualFold(strings.TrimSpace(db.Driver), SQLCipherDriver) || db.Host != "" || db.Port != 0 || db.User != "" || db.Password != "" || db.SSLMode != "" || db.Cluster != "" || len(db.Params) != 0 {
		return "", sqlcipher.ErrInvalidConfig
	}
	path := db.DSN
	if path == "" {
		path = db.Name
	}
	if sqlcipherScheme(path) {
		if !strings.HasPrefix(strings.ToLower(path), "sqlcipher:///") || strings.ContainsAny(path, "?#") {
			return "", sqlcipher.ErrInvalidConfig
		}
		u, err := url.Parse(path)
		if err != nil || !strings.EqualFold(u.Scheme, SQLCipherDriver) || u.Opaque != "" || u.Host != "" || u.User != nil || u.Path == "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
			return "", sqlcipher.ErrInvalidConfig
		}
		path = u.Path
		// Reject decoded authorities and backslash separator tricks before
		// platform normalization could collapse them into a local pathname.
		if strings.HasPrefix(path, "//") || strings.Contains(path, `\`) {
			return "", sqlcipher.ErrInvalidConfig
		}
		if filepath.Separator == '\\' && len(path) > 3 && path[0] == '/' && path[2] == ':' {
			path = path[1:]
		}
		path = filepath.FromSlash(path)
		if !filepath.IsAbs(path) {
			return "", sqlcipher.ErrInvalidConfig
		}
	}
	canonical, ok := sqlcipherpool.LocalPath(path)
	if !ok {
		return "", sqlcipher.ErrInvalidConfig
	}
	return canonical, nil
}

func openSQLCipher(ctx context.Context, db Database, path string) (*sql.DB, string, string, error) {
	if ctx == nil {
		return nil, "", "", sqlcipher.ErrInvalidConfig
	}
	key := ""
	if db.sqlcipherKey != nil {
		key = db.sqlcipherKey()
	} else {
		// Only directly constructed Database values reach this fallback. Load
		// always captures its own lookup result, including an absent key.
		key = os.Getenv(EnvSQLCipherKey)
	}
	timeout := db.ConnectTimeout
	if timeout <= 0 {
		timeout = defaultConnectTimeout
	}
	bounded, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	conn, err := sqlcipher.Open(bounded, path, key)
	if err != nil {
		return nil, "", "", err
	}
	maxOpen := db.MaxOpenConns
	if maxOpen <= 0 {
		maxOpen = defaultMaxOpenConns
	}
	conn.SetMaxOpenConns(maxOpen)
	conn.SetMaxIdleConns(maxOpen)
	return conn, dialect.SQLite, "", nil
}
