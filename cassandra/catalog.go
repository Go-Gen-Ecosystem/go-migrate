// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

// Package cassandra compiles versioned CQL table migrations and executes
// approved table changes on Apache Cassandra. Catalog parsing works offline.
package cassandra

import (
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"regexp"
	"slices"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/nativecatalog"
	"github.com/go-gen-ecosystem/go-migrate/internal/source"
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
	pairs, err := nativecatalog.Load(fsys, ".cql", compileStatement)
	if err != nil {
		return nil, err
	}
	catalog := &Catalog{migrations: make([]Migration, 0, len(pairs)), statements: make(map[string]statementPair, len(pairs))}
	for _, pair := range pairs {
		hash := sha256.Sum256([]byte(pair.Up.CQL))
		catalog.migrations = append(catalog.migrations, Migration{Version: pair.Version, Description: pair.Description, Checksum: hex.EncodeToString(hash[:]), UpFile: pair.UpFile, DownFile: pair.DownFile, Reversible: pair.DownFile != ""})
		catalog.statements[pair.Version] = statementPair{pair.Up, pair.Down}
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
	if len(version) > 128 || !numericVersion.MatchString(version) {
		return Statement{}, migrate.ErrInvalidVersion
	}
	if direction != migrate.Up && direction != migrate.Down {
		return Statement{}, migrate.ErrInvalidArgument
	}
	pair, ok := c.statements[source.Canonical(version)]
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
