// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package config

import "errors"

// RQLiteDriver selects the native HTTP migration protocol.
const RQLiteDriver = "rqlite"

// The operator supplies these independently of the migration source and database.
const (
	EnvRQLiteDeploymentID      = "GOMIGRATE_RQLITE_DEPLOYMENT_ID"
	EnvRQLiteRestoreGeneration = "GOMIGRATE_RQLITE_RESTORE_GENERATION"
)

// ErrRQLiteConfig deliberately excludes the supplied credentials and URL.
var ErrRQLiteConfig = errors.New("invalid rqlite configuration: specify the native driver, an HTTPS endpoint (HTTP on numeric loopback), and operator environment variables GOMIGRATE_RQLITE_DEPLOYMENT_ID and GOMIGRATE_RQLITE_RESTORE_GENERATION")
