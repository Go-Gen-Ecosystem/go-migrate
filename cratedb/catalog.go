// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

// Package cratedb compiles local versioned CrateDB table catalogs.
// Compilation does not execute SQL or establish online completion semantics.
package cratedb

import (
	"io/fs"
	"regexp"
	"slices"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/nativecatalog"
	"github.com/go-gen-ecosystem/go-migrate/internal/source"
)

type catalogEntry struct {
	metadata migrate.Migration
	up, down Statement
}

// Catalog holds immutable table definitions in numeric version order.
type Catalog struct{ entries []catalogEntry }

var numericVersion = regexp.MustCompile(`^[0-9]+(?:\.[0-9]+)*$`)

// ParseCatalog reads <version>_<description>.up.sql and optional matching-stem
// .down.sql files. Each Up creates one distinct table with one scalar primary
// key; its Down may only drop that table. SQL is bound to a schema at rendering.
// CrateDB DDL is nontransactional. This catalog does not certify execution.
//
// SHA-256 covers the canonical unqualified CREATE, preserving column order,
// nullability and quoted identifier case, and normalizing admitted type aliases.
// Comments, formatting and the presence of a Down file do not change it.
// Shared input limits are 64 KiB/file, 10,000 files and 64 MiB/catalog.
func ParseCatalog(fsys fs.FS) (*Catalog, error) {
	entries, err := nativecatalog.LoadTables(fsys,
		func(data []byte) (Statement, error) { return compileStatement(string(data)) },
		func(s Statement) (string, bool) { return s.Table, s.isCreate },
		Statement.canonicalSQL,
		func(metadata migrate.Migration, up, down Statement) catalogEntry {
			metadata.NoTx = true
			return catalogEntry{metadata: metadata, up: up, down: down}
		})
	if err != nil {
		return nil, err
	}
	return &Catalog{entries: entries}, nil
}

// Migrations returns an independent metadata slice.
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

// Statement returns a copy of one compiled direction, including its columns.
func (c *Catalog) Statement(version string, dir migrate.Direction) (Statement, error) {
	if c == nil || dir != migrate.Up && dir != migrate.Down {
		return Statement{}, migrate.ErrInvalidArgument
	}
	if len(version) > 128 || !numericVersion.MatchString(version) {
		return Statement{}, migrate.ErrInvalidVersion
	}
	i, ok := slices.BinarySearchFunc(c.entries, source.Canonical(version), func(e catalogEntry, v string) int { return source.Compare(e.metadata.Version, v) })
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
	return s, nil
}
