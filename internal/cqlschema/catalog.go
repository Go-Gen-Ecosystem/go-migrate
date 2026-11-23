// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package cqlschema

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
// This metadata describes offline authoring only.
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

// Load shares file pairing and numeric order without copying compiled pairs.
func Load(fsys fs.FS, reserved func(string) bool) ([]*nativecatalog.Pair[Statement], error) {
	return nativecatalog.Load(fsys, ".cql", func(data []byte) (Statement, error) { return Compile(data, reserved) })
}

// Metadata derives the product-independent canonical Up checksum.
func Metadata(pair *nativecatalog.Pair[Statement]) Migration {
	hash := sha256.Sum256([]byte(pair.Up.CQL))
	return Migration{Version: pair.Version, Description: pair.Description, Checksum: hex.EncodeToString(hash[:]), UpFile: pair.UpFile, DownFile: pair.DownFile, Reversible: pair.DownFile != ""}
}

// ParseCatalog builds the shared immutable catalog under one keyword profile.
func ParseCatalog(fsys fs.FS, reserved func(string) bool) (*Catalog, error) {
	entries, err := Load(fsys, reserved)
	if err != nil {
		return nil, err
	}
	catalog := &Catalog{migrations: make([]Migration, 0, len(entries)), statements: make(map[string]statementPair, len(entries))}
	for _, entry := range entries {
		catalog.migrations = append(catalog.migrations, Metadata(entry))
		catalog.statements[entry.Version] = statementPair{entry.Up, entry.Down}
	}
	return catalog, nil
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
	canonical, err := Selector(version, direction)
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

// Selector validates the shared public numeric version/direction contract.
func Selector(version string, direction migrate.Direction) (string, error) {
	if len(version) > 128 || !numericVersion.MatchString(version) {
		return "", migrate.ErrInvalidVersion
	}
	if direction != migrate.Up && direction != migrate.Down {
		return "", migrate.ErrInvalidArgument
	}
	return source.Canonical(version), nil
}
