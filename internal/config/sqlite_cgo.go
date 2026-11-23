//go:build cgo

// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package config

import (
	"database/sql"

	_ "github.com/mattn/go-sqlite3" // registers sqlite3 only in cgo-enabled builds
)

func openSQLiteCGOPool(dsn string) (*sql.DB, error) {
	return sql.Open("sqlite3", dsn)
}
