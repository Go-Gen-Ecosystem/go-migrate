//go:build !cgo || !libsqlite3

// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package sqlcipher

import (
	"context"
	"database/sql/driver"
)

func newConnector(context.Context, string, string) (driver.Connector, error) {
	return nil, ErrUnsupported
}
