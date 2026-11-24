// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package config

import (
	"errors"
	"strings"
)

// RedshiftDriver selects static SQL analysis on the local migration source.
const RedshiftDriver = "redshift"

// ErrRedshiftOffline prevents the offline profile from selecting a PostgreSQL
// pool or suggesting that migration execution is available.
var ErrRedshiftOffline = errors.New("the Redshift profile supports offline SQL lint only; database operations are unavailable")

// CrateDBDriver selects the native CrateDB table catalog.
const CrateDBDriver = "cratedb"

// ErrCrateDBOffline identifies an attempted connection from the catalog-only profile.
var ErrCrateDBOffline = errors.New("the CrateDB profile supports offline table catalog validation only")

type offlineSQLProfile struct {
	name string
	err  error
}

var offlineSQLProfiles = map[string]offlineSQLProfile{
	CrateDBDriver:  {name: "CrateDB", err: ErrCrateDBOffline},
	RedshiftDriver: {name: "Redshift", err: ErrRedshiftOffline},
}

// OfflineSQLName is the display name of a lint-only SQL driver, or empty.
func OfflineSQLName(driver string) string {
	return offlineSQLProfiles[strings.ToLower(strings.TrimSpace(driver))].name
}

func offlineConnectionError(driver, dsn string) error {
	if profile, ok := offlineSQLProfiles[strings.ToLower(strings.TrimSpace(driver))]; ok {
		return profile.err
	}
	return offlineSQLProfiles[inferDriver(dsn)].err
}
