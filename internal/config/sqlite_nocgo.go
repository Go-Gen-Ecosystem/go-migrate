//go:build !cgo

// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package config

import "database/sql"

func openSQLiteCGOPool(string) (*sql.DB, error) {
	return nil, ErrSQLiteCGODisabled
}
