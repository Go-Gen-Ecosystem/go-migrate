// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

// Package cockroachdb compiles versioned CockroachDB table migrations.
package cockroachdb

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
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
// drop that same table. Names are bound to a schema when rendering SQL.
//
// The checksum covers the canonical, unqualified CREATE statement.
// Formatting, comments and the availability of a Down file do not affect it.
func ParseCatalog(fsys fs.FS) (*Catalog, error) {
	pairs, err := nativecatalog.Load(fsys, ".sql", func(data []byte) (Statement, error) {
		return compileStatement(string(data))
	})
	if err != nil {
		return nil, err
	}
	c := &Catalog{entries: make([]catalogEntry, 0, len(pairs))}
	tables := make(map[string]string, len(pairs))
	for _, p := range pairs {
		if !p.Up.isCreate {
			return nil, fmt.Errorf("%s: expected CREATE TABLE: %w", p.UpFile, migrate.ErrInvalidArgument)
		}
		if previous, exists := tables[p.Up.Table]; exists {
			return nil, fmt.Errorf("%s: table already created by %s: %w", p.UpFile, previous, migrate.ErrInvalidArgument)
		}
		tables[p.Up.Table] = p.UpFile
		name := p.UpFile
		if p.DownFile != "" {
			if p.Down.isCreate || p.Down.Table != p.Up.Table {
				return nil, fmt.Errorf("%s: rollback must drop the table from %s: %w", p.DownFile, p.UpFile, migrate.ErrInvalidArgument)
			}
			name += " | " + p.DownFile
		}
		digest := sha256.Sum256([]byte(p.Up.canonicalSQL()))
		metadata := migrate.Migration{Version: p.Version, Description: p.Description, Source: name,
			Checksum: hex.EncodeToString(digest[:]), Reversible: p.DownFile != ""}
		c.entries = append(c.entries, catalogEntry{metadata: metadata, up: p.Up, down: p.Down})
	}
	return c, nil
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
