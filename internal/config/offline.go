// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package config

import (
	"errors"
	"strings"
)

// These SQL profiles support static analysis on the local migration source.
const (
	RedshiftDriver = "redshift"
	FirebirdDriver = "firebird"
)

// ErrRedshiftOffline prevents the offline profile from selecting a PostgreSQL
// pool or suggesting that migration execution is available.
var ErrRedshiftOffline = errors.New("the Redshift profile supports offline SQL lint only; database operations are unavailable")

// ErrFirebirdOffline rejects a database operation on the Firebird lint profile.
var ErrFirebirdOffline = errors.New("the Firebird profile supports offline SQL lint only; database operations are unavailable")

type offlineSQLProfile struct {
	name string
	err  error
}

var offlineSQLProfiles = map[string]offlineSQLProfile{
	RedshiftDriver: {name: "Redshift", err: ErrRedshiftOffline},
	FirebirdDriver: {name: "Firebird", err: ErrFirebirdOffline},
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
