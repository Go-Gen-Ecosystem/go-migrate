// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

// Package ql runs versioned table migrations against a local QL database.
package ql

import (
	"io/fs"
	"regexp"
	"strings"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/nativecatalog"
	"github.com/go-gen-ecosystem/go-migrate/internal/tableddl"
	engine "modernc.org/ql"
)

type tableStatement = tableddl.Definition[tableddl.Column]

type catalogEntry struct {
	metadata migrate.Migration
	up, down tableStatement
}

// Catalog is an immutable sequence of versioned QL table migrations.
type Catalog struct{ entries []catalogEntry }

// ParseCatalog accepts one CREATE TABLE per version and an optional paired
// DROP of that case-sensitive table. Files use the .up.sql and .down.sql suffixes.
// The checksum covers column order, scalar types and nullability.
func ParseCatalog(fsys fs.FS) (*Catalog, error) {
	entries, err := nativecatalog.LoadTables(fsys, compileStatement,
		func(s tableStatement) (string, bool) { return s.Table, s.Create },
		tableStatement.RenderUnquoted,
		func(m migrate.Migration, up, down tableStatement) catalogEntry { return catalogEntry{m, up, down} })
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
	for i, e := range c.entries {
		out[i] = e.metadata
	}
	return out
}

var identifier = regexp.MustCompile(`^[A-Za-z_][A-Za-z_0-9]{0,62}$`)
var directive = regexp.MustCompile(`(?i)(?:--|//|/\*)\s*(?:\+(?:migrate|goose)\b|liquibase\s+formatted\s+sql\b)`)

var profile = tableddl.Profile{
	Fold:       func(s string) string { return s },
	Identifier: identifier.MatchString,
	Protected: func(s string) bool {
		return strings.HasPrefix(s, "__") || strings.HasPrefix(strings.ToLower(s), "gomigrate_")
	},
	// QL's compiler checks its own reserved words after the bounded grammar.
	Reserved:      func(string) bool { return false },
	Type:          func(s string) bool { return canonicalType(s) != "" },
	ImplicitRowID: true, SlashLineComments: true, MaxBytes: nativecatalog.MaxFileBytes,
}

func canonicalType(s string) string {
	switch s {
	case "BYTE":
		return "uint8"
	case "FLOAT":
		return "float64"
	case "INT":
		return "int64"
	case "RUNE":
		return "int32"
	case "UINT":
		return "uint64"
	case "BIGINT", "BIGRAT", "BLOB", "BOOL", "COMPLEX64", "COMPLEX128", "DURATION", "FLOAT32", "FLOAT64", "INT8", "INT16", "INT32", "INT64", "STRING", "TIME", "UINT8", "UINT16", "UINT32", "UINT64":
		return strings.ToLower(s)
	default:
		return ""
	}
}

func compileStatement(data []byte) (tableStatement, error) {
	input := string(data)
	d, ok := tableddl.Parse[tableddl.Column](input, profile)
	if !ok || directive.MatchString(input) {
		return tableStatement{}, migrate.ErrInvalidArgument
	}
	// The shared scanner accepts some SQL spellings that have a different
	// meaning in QL, including double-quoted literals. Compile the authored
	// text before using its parsed identifiers to emit QL.
	if _, err := engine.Compile(input); err != nil {
		return tableStatement{}, migrate.ErrInvalidArgument
	}
	for i := range d.Columns {
		d.Columns[i].Type = canonicalType(d.Columns[i].Type)
	}
	return d, nil
}
