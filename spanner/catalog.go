// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

package spanner

import (
	"fmt"
	"io/fs"
	"regexp"
	"slices"
	"strings"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/nativecatalog"
	"github.com/go-gen-ecosystem/go-migrate/internal/source"
)

type catalogEntry struct {
	metadata migrate.Migration
	up, down Statement
}

// Catalog privately retains ordered versioned GoogleSQL table definitions.
// It validates local source only; it does not prove physical table ownership.
type Catalog struct {
	entries []catalogEntry
	mode    OwnershipMode
}

var numericVersion = regexp.MustCompile(`^[0-9]+(?:\.[0-9]+)*$`)

// ParseCatalog loads numeric VERSION_description.up.sql and optional exact-stem
// .down.sql files recursively. Each Up creates one distinct default-schema table;
// Down must drop that table with the exact original spelling. Table/column
// uniqueness is case-insensitive, while DDL references preserve case.
// Checksums cover canonical Up SQL, including nullable columns and key order.
// Limits are 10,000 files, 64MiB total, 64KiB/file, 256 columns, 16 key parts,
// and 128-byte ASCII identifiers. Hidden paths/ancillary files are ignored;
// other native formats and executable migration directives are rejected.
func ParseCatalog(fsys fs.FS) (*Catalog, error) {
	return ParseCatalogWithMode(fsys, Marked)
}

// ParseCatalogWithMode selects how Up will be rendered for approval. PreserveDDL
// retains the authored SQL and permanently disables automatic Down for that
// installation. Both modes use the same checksum of the authored schema.
func ParseCatalogWithMode(fsys fs.FS, mode OwnershipMode) (*Catalog, error) {
	if mode != Marked && mode != PreserveDDL {
		return nil, migrate.ErrInvalidArgument
	}
	entries, err := nativecatalog.LoadTables(
		fsys,
		func(data []byte) (Statement, error) {
			return compileSource(string(data), mode)
		},
		func(s Statement) (string, bool) { return s.Table, s.isCreate },
		Statement.canonicalSQL,
		func(metadata migrate.Migration, up, down Statement) catalogEntry {
			metadata.NoTx = true // Spanner submits schema changes outside data transactions.
			return catalogEntry{metadata: metadata, up: up, down: down}
		},
	)
	if err != nil {
		return nil, err
	}
	tables := make(map[string]bool, len(entries))
	for _, entry := range entries {
		key := strings.ToLower(entry.up.Table)
		if tables[key] {
			return nil, fmt.Errorf("%s: table name conflicts with an earlier version: %w", entry.metadata.Source, migrate.ErrInvalidArgument)
		}
		tables[key] = true
	}
	return &Catalog{entries: entries, mode: mode}, nil
}

// Migrations returns independent metadata in numeric version order.
func (c *Catalog) Migrations() []migrate.Migration {
	if c == nil {
		return nil
	}
	out := make([]migrate.Migration, len(c.entries))
	for i := range c.entries {
		out[i] = c.entries[i].metadata
	}
	return out
}

// Statement returns an independent compiled direction, including both slices.
func (c *Catalog) Statement(version string, dir migrate.Direction) (Statement, error) {
	if c == nil || dir != migrate.Up && dir != migrate.Down {
		return Statement{}, migrate.ErrInvalidArgument
	}
	if len(version) > 128 || !numericVersion.MatchString(version) {
		return Statement{}, migrate.ErrInvalidVersion
	}
	i, ok := slices.BinarySearchFunc(c.entries, source.Canonical(version),
		func(entry catalogEntry, v string) int {
			return source.Compare(entry.metadata.Version, v)
		},
	)
	if !ok {
		return Statement{}, migrate.ErrVersionNotFound
	}
	s := c.entries[i].up
	if dir == migrate.Down {
		if !c.entries[i].metadata.Reversible {
			return Statement{}, migrate.ErrIrreversible
		}
		s = c.entries[i].down
	}
	s.Columns = slices.Clone(s.Columns)
	s.PrimaryKey = slices.Clone(s.PrimaryKey)
	return s, nil
}
