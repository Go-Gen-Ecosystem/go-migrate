// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package config

import (
	"errors"
	"strings"
)

// RedshiftDriver selects offline SQL analysis, without a connection backend.
const RedshiftDriver = "redshift"

// ErrRedshiftOffline prevents the offline profile from selecting a PostgreSQL
// pool or suggesting that migration execution is available.
var ErrRedshiftOffline = errors.New("the Redshift profile supports offline SQL lint only; database operations are unavailable")

func redshiftSelected(driver, dsn string) bool {
	return strings.EqualFold(strings.TrimSpace(driver), RedshiftDriver) || inferDriver(dsn) == RedshiftDriver
}
