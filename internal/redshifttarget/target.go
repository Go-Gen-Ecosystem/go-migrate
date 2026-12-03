// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

// Package redshifttarget validates Redshift's trusted, credential-free target
// selectors without importing the migration engine or any database driver.
package redshifttarget

import (
	"errors"
	"regexp"
	"strings"
)

// ErrConfig identifies invalid expected Redshift identity or generation.
var ErrConfig = errors.New("invalid Redshift target configuration")

// Target is operator configuration independent of restored database contents.
type Target struct {
	Namespace         string `json:"namespace"`
	Database          string `json:"database"`
	Schema            string `json:"schema"`
	RestoreGeneration string `json:"restore_generation"`
}

var namespace = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
var identifier = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`)
var generation = regexp.MustCompile(`^[0-9a-f]{64}$`)

// Validate rejects unsupported or ambiguous target selectors without I/O.
func (t Target) Validate() error {
	if !namespace.MatchString(t.Namespace) || t.Namespace == "00000000-0000-0000-0000-000000000000" {
		return ErrConfig
	}
	if !identifier.MatchString(t.Database) || !identifier.MatchString(t.Schema) {
		return ErrConfig
	}
	if strings.HasPrefix(t.Schema, "gomigrate_") || strings.HasPrefix(t.Schema, "pg_") || strings.HasPrefix(t.Schema, "sys_") || t.Schema == "information_schema" {
		return ErrConfig
	}
	if !generation.MatchString(t.RestoreGeneration) {
		return ErrConfig
	}
	return nil
}
