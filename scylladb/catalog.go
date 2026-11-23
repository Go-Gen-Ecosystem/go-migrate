// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

// Package scylladb compiles bounded native table CQL and executes approved
// single-table migrations on independently attested ScyllaDB 6.2 vnode targets.
// Catalog authoring works offline; Initialize, Plan and execution certify the
// live target and durable control state separately.
package scylladb

import (
	"io/fs"

	"github.com/go-gen-ecosystem/go-migrate/internal/cqlschema"
)

// Migration is independent authoring metadata; Checksum covers canonical Up CQL.
type Migration = cqlschema.Migration

// Catalog retains immutable ordered file pairs and returns independent copies.
type Catalog = cqlschema.Catalog

// ParseCatalog loads <numeric/dotted-version>_<description>.up.cql and optional
// exact-stem .down.cql pairs, recursively and in numeric order. Zero is valid.
// Each file contains one admitted unqualified CREATE TABLE or DROP TABLE.
// The parser does not assign CREATE/DROP roles to directions or enforce table
// lifecycle/ownership across versions. Those are executor responsibilities.
// Options, tablets, CDC, materialized views, indexes and LWT are not accepted
// statements, and no server connection or execution is performed.
// Hidden paths and ancillary files are skipped; other native formats fail.
// Limits: 10,000 files, 64 MiB total, 64 KiB each, 256 columns, 32 primary-key
// components, 48-byte table names and 128-byte column names. Identifiers use
// ASCII letters/digits/underscores; quoted names preserve case. Unquoted names
// must start with a letter. gomigrate_* and GoMigrateControl are reserved.
func ParseCatalog(fsys fs.FS) (*Catalog, error) { return cqlschema.ParseCatalog(fsys, reserved) }

// ValidateCatalog checks native CQL authoring without a database connection.
func ValidateCatalog(fsys fs.FS) error { _, err := ParseCatalog(fsys); return err }
