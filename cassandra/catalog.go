// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

// Package cassandra compiles versioned CQL table migrations and executes
// approved table changes on Apache Cassandra. Catalog parsing works offline.
package cassandra

import (
	"io/fs"
	"regexp"
	"slices"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/cqlschema"
)

// Migration is independent metadata. Checksum covers the exact canonical Up
// CQL, including column and primary-key order, identifier case and scalar types.
// The execution plan also binds the Down statement and its source path.
type Migration struct {
	Version, Description, Checksum string
	UpFile, DownFile               string
	Reversible                     bool
}

// Catalog privately retains ordered migrations and their compiled directions.
type Catalog struct {
	migrations []Migration
	statements map[string]statementPair
}

type statementPair struct{ up, down Statement }

var numericVersion = regexp.MustCompile(`^[0-9]+(?:\.[0-9]+)*$`)

// ParseCatalog loads <numeric/dotted-version>_<description>.up.cql and optional
// exact-stem .down.cql pairs, recursively and in numeric order. Zero is valid.
// Each file contains one admitted unqualified CREATE TABLE or DROP TABLE.
// Hidden paths and ancillary files are skipped; other native formats fail.
// Limits: 10,000 files, 64 MiB total, 64 KiB each, 256 columns, 32 primary-key
// components, 48-byte table names and 128-byte column names. Identifiers use
// ASCII letters/digits/underscores; quoted names preserve case. Unquoted names
// must start with a letter. gomigrate_* and GoMigrateControl are reserved.
func ParseCatalog(fsys fs.FS) (*Catalog, error) {
	entries, err := cqlschema.Load(fsys, reserved)
	if err != nil {
		return nil, err
	}
	catalog := &Catalog{migrations: make([]Migration, 0, len(entries)), statements: make(map[string]statementPair, len(entries))}
	for _, entry := range entries {
		catalog.migrations = append(catalog.migrations, Migration(cqlschema.Metadata(entry)))
		catalog.statements[entry.Version] = statementPair{fromCompiled(entry.Up), fromCompiled(entry.Down)}
	}
	return catalog, nil
}

// ValidateCatalog checks native CQL authoring without a database connection.
func ValidateCatalog(fsys fs.FS) error {
	_, err := ParseCatalog(fsys)
	return err
}

// Migrations returns an independent metadata slice in numeric version order.
func (c *Catalog) Migrations() []Migration {
	if c == nil {
		return nil
	}
	return slices.Clone(c.migrations)
}

// Statement returns an independent typed command for a canonical-equivalent
// version. Missing Down is ErrIrreversible; selector errors retain root sentinels.
func (c *Catalog) Statement(version string, direction migrate.Direction) (Statement, error) {
	if c == nil {
		return Statement{}, migrate.ErrInvalidArgument
	}
	canonical, err := cqlschema.Selector(version, direction)
	if err != nil {
		return Statement{}, err
	}
	pair, ok := c.statements[canonical]
	if !ok {
		return Statement{}, migrate.ErrVersionNotFound
	}
	statement := pair.up
	if direction == migrate.Down {
		statement = pair.down
		if statement.Kind == "" {
			return Statement{}, migrate.ErrIrreversible
		}
	}
	statement.Columns = slices.Clone(statement.Columns)
	statement.PartitionKey = slices.Clone(statement.PartitionKey)
	statement.ClusteringKey = slices.Clone(statement.ClusteringKey)
	return statement, nil
}
