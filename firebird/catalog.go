// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

// Package firebird compiles versioned native Firebird table migrations.
package firebird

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

// ParseCatalog reads <version>_<description>.up.sql and optional exact-stem
// .down.sql pairs. Each version creates one distinct table; its optional Down
// drops that same table. Zero and dotted numeric versions are supported.
//
// The checksum covers the canonical CREATE SQL, preserving identifier case,
// column order, types, nullability and primary-key identity. Formatting,
// comments and the availability of a Down file do not affect it.
// Files are bounded to 64 KiB each, 10,000 files and 64 MiB in total.
func ParseCatalog(fsys fs.FS) (*Catalog, error) {
	entries, err := nativecatalog.LoadTables(fsys, func(data []byte) (Statement, error) {
		return compileStatement(string(data))
	}, func(s Statement) (string, bool) {
		return s.Table, s.isCreate
	}, Statement.canonicalSQL, func(metadata migrate.Migration, up, down Statement) catalogEntry {
		return catalogEntry{metadata: metadata, up: up, down: down}
	})
	if err != nil {
		return nil, err
	}
	return &Catalog{entries: entries}, nil
}

// Migrations returns an independent metadata slice in numeric version order.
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

// Statement returns an independent typed direction for a canonical-equivalent
// version. Invalid selectors and missing directions retain root sentinels.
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
