// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package config

import (
	"errors"
	"strings"
)

// RedshiftDriver selects static SQL analysis on the local migration source.
const RedshiftDriver = "redshift"

// RQLiteDriver selects the rqlite table catalog.
const RQLiteDriver = "rqlite"

// ErrRedshiftOffline prevents the offline profile from selecting a PostgreSQL
// pool or suggesting that migration execution is available.
var ErrRedshiftOffline = errors.New("the Redshift profile supports offline SQL lint only; database operations are unavailable")

// ErrRQLiteOffline identifies an online request for the catalog-only profile.
var ErrRQLiteOffline = errors.New("the rqlite profile supports offline table catalog validation only")

type offlineSQLProfile struct {
	name string
	err  error
}

var offlineSQLProfiles = map[string]offlineSQLProfile{
	RedshiftDriver: {name: "Redshift", err: ErrRedshiftOffline},
	RQLiteDriver:   {name: "rqlite", err: ErrRQLiteOffline},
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
