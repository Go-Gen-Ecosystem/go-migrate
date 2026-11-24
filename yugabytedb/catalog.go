// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

// Package yugabytedb plans and executes versioned table migrations on
// non-colocated YugabyteDB YSQL databases. Each approved plan covers one
// statement. If a DDL result is uncertain, [Runner.InspectClaim] and
// [Runner.Resume] reconcile the recorded claim with the physical table.
package yugabytedb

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

// Catalog holds immutable table migrations in numeric version order.
type Catalog struct {
	entries []catalogEntry
}

var numericVersion = regexp.MustCompile(`^[0-9]+(?:\.[0-9]+)*$`)

// ParseCatalog reads <version>_<description>.up.sql and its optional
// .down.sql companion. Each version creates one table. Its rollback may
// drop that same table. Names are bound to an explicit application schema when
// rendering SQL. Metadata marks the default YSQL DDL profile nontransactional.
//
// Admitted type spellings always mean built-in pg_catalog types, irrespective
// of search_path; user-defined types/domains are unsupported.
// The checksum covers the canonical CREATE statement with an unqualified table
// name and explicitly pg_catalog-qualified types.
// Formatting, comments and the availability of a Down file do not affect it.
func ParseCatalog(fsys fs.FS) (*Catalog, error) {
	entries, err := nativecatalog.LoadTables(
		fsys,
		func(data []byte) (Statement, error) { return compileStatement(string(data)) },
		func(s Statement) (string, bool) { return s.Table, s.isCreate },
		Statement.canonicalSQL,
		func(metadata migrate.Migration, up, down Statement) catalogEntry {
			metadata.NoTx = true
			return catalogEntry{metadata: metadata, up: up, down: down}
		},
	)
	if err != nil {
		return nil, err
	}
	return &Catalog{entries: entries}, nil
}

// Migrations returns a copy of the ordered metadata.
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

// Statement returns an independent copy of a compiled migration direction.
func (c *Catalog) Statement(version string, dir migrate.Direction) (Statement, error) {
	if c == nil || (dir != migrate.Up && dir != migrate.Down) {
		return Statement{}, migrate.ErrInvalidArgument
	}
	if len(version) > 128 || !numericVersion.MatchString(version) {
		return Statement{}, migrate.ErrInvalidVersion
	}
	i, ok := slices.BinarySearchFunc(c.entries, source.Canonical(version), func(e catalogEntry, v string) int {
		return source.Compare(e.metadata.Version, v)
	})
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
