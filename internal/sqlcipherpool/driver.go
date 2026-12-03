// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

// Package sqlcipherpool identifies pools created by the keyed SQLCipher
// connector without importing a C driver into the core migration package.
package sqlcipherpool

import (
	"database/sql"
	"database/sql/driver"
	"errors"
)

// Driver identifies a pool whose connector checks encryption on every handle.
// All opens go through the connector so the driver exposes no credentials.
type Driver struct{}

// Open rejects attempts to bypass the per-connection key and codec checks.
func (Driver) Open(string) (driver.Conn, error) {
	return nil, errors.New("SQLCipher requires a keyed connector")
}

// Is reports whether the pool uses this project's keyed connector.
func Is(db *sql.DB) bool {
	if db == nil {
		return false
	}
	_, ok := db.Driver().(Driver)
	return ok
}
