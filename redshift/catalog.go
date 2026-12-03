// SPDX-License-Identifier: Apache-2.0
// @author Admilson B. F. Cossa

// Package redshift coordinates reviewed, transactional table migrations on
// Amazon Redshift managed storage. It does not implement PostgreSQL migrations.
package redshift

import (
	"fmt"
	"io/fs"
	"regexp"
	"slices"
	"strings"

	migrate "github.com/go-gen-ecosystem/go-migrate"
	"github.com/go-gen-ecosystem/go-migrate/internal/nativecatalog"
	"github.com/go-gen-ecosystem/go-migrate/internal/source"
	"github.com/go-gen-ecosystem/go-migrate/internal/tableddl"
)

// Column describes an admitted scalar column in declaration order.
type Column = tableddl.Column

// Statement is an immutable-by-value compiled CREATE or DROP. SQL validates
// caller-mutated copies. VARCHAR means Redshift's default VARCHAR(256).
type Statement struct {
	Schema, Table string
	Columns       []Column
	create        bool
}

type catalogEntry struct {
	metadata migrate.Migration
	up, down Statement
}

// Catalog contains numerically ordered paired local SQL migrations.
type Catalog struct{ entries []catalogEntry }

var identifier = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`)
var numericVersion = regexp.MustCompile(`^[0-9]+(?:\.[0-9]+)*$`)
var qualifiedHead = regexp.MustCompile(`(?is)^(\s*(?:(?:--[^\n]*(?:\n|$)|/\*.*?\*/)\s*)*)(CREATE\s+TABLE|DROP\s+TABLE)\s+("[a-z_][a-z0-9_]{0,62}"|[a-z_][a-z0-9_]{0,62})\s*\.\s*("[a-z_][a-z0-9_]{0,62}"|[a-z_][a-z0-9_]{0,62})`)
var directive = regexp.MustCompile(`(?i)(?:--|/\*)\s*(?:\+(?:migrate|goose)\b|liquibase\s+formatted\s+sql\b)`)

var profile = tableddl.Profile{
	Fold: strings.ToLower, FoldQuotedIdentifiers: true,
	Identifier: identifier.MatchString, Protected: protected,
	Reserved: func(string) bool { return false }, Type: scalar,
	ImplicitRowID: true, MaxBytes: nativecatalog.MaxFileBytes,
}

func protected(name string) bool {
	return strings.HasPrefix(name, "gomigrate_") || strings.HasPrefix(name, "pg_") || strings.HasPrefix(name, "sys_") || name == "information_schema"
}

func scalar(s string) bool {
	switch s {
	case "SMALLINT", "INTEGER", "BIGINT", "BOOLEAN", "REAL", "DATE", "TIMESTAMP", "VARCHAR":
		return true
	}
	return false
}

var errStatement = fmt.Errorf("expected one Redshift scalar CREATE TABLE or matching DROP TABLE without keys, defaults, expressions, directives, conditionals or options: %w", migrate.ErrInvalidArgument)

func compileStatement(data []byte) (Statement, error) {
	input := string(data)
	if len(data) > nativecatalog.MaxFileBytes || directive.MatchString(input) {
		return Statement{}, errStatement
	}
	var schema string
	if m := qualifiedHead.FindStringSubmatchIndex(input); m != nil {
		rawSchema := strings.Trim(input[m[6]:m[7]], `"`)
		// The case-insensitive regexp must not turn Unicode fold-equivalents
		// into an ASCII target after removing the qualifier from the parser.
		for i := range len(rawSchema) {
			if rawSchema[i] >= 128 {
				return Statement{}, errStatement
			}
		}
		schema = strings.ToLower(rawSchema)
		input = input[:m[6]] + input[m[8]:]
		if !identifier.MatchString(schema) || protected(schema) {
			return Statement{}, errStatement
		}
	}
	d, ok := tableddl.Parse[Column](input, profile)
	if !ok {
		return Statement{}, errStatement
	}
	return Statement{Schema: schema, Table: d.Table, Columns: d.Columns, create: d.Create}, nil
}

// ParseCatalog reads <version>_<description>.up.sql and optional paired
// .down.sql files. Each Up creates a distinct table; Down drops only that table.
// Schema qualification is optional but, when present, must match the target.
// Primary keys are deliberately excluded: Redshift does not enforce them.
func ParseCatalog(fsys fs.FS) (*Catalog, error) {
	entries, err := nativecatalog.LoadTables(fsys, compileStatement,
		func(s Statement) (string, bool) { return s.Schema + "." + s.Table, s.create },
		func(s Statement) string { return s.render(s.Schema) },
		func(m migrate.Migration, up, down Statement) catalogEntry { return catalogEntry{m, up, down} })
	if err != nil {
		return nil, err
	}
	return &Catalog{entries: entries}, nil
}

// Migrations returns independent metadata in numeric version order.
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

// Statement returns an independent compiled direction.
func (c *Catalog) Statement(version string, dir migrate.Direction) (Statement, error) {
	if c == nil || dir != migrate.Up && dir != migrate.Down {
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
	e := &c.entries[i]
	s := e.up
	if dir == migrate.Down {
		if !e.metadata.Reversible {
			return Statement{}, migrate.ErrIrreversible
		}
		s = e.down
	}
	s.Columns = slices.Clone(s.Columns)
	return s, nil
}

func quote(s string) string                { return `"` + s + `"` }
func qualified(schema, name string) string { return quote(schema) + "." + quote(name) }

// SQL emits canonical SQL bound to schema. Every column uses explicit RAW
// encoding and tables use EVEN distribution, avoiding automatic shape changes.
func (s Statement) SQL(schema string) (string, error) {
	d := tableddl.Definition[Column]{Table: s.Table, Columns: s.Columns, Create: s.create}
	if !identifier.MatchString(schema) || protected(schema) || s.Schema != "" && s.Schema != schema || !d.Valid(profile) {
		return "", errStatement
	}
	return s.render(schema), nil
}

func (s Statement) render(schema string) string {
	name := quote(s.Table)
	if schema != "" {
		name = qualified(schema, s.Table)
	}
	if !s.create {
		return "DROP TABLE " + name + " RESTRICT"
	}
	parts := make([]string, len(s.Columns))
	for i, c := range s.Columns {
		parts[i] = quote(c.Name) + " " + c.Type
		if c.NotNull {
			parts[i] += " NOT NULL"
		}
		parts[i] += " ENCODE RAW"
	}
	return "CREATE TABLE " + name + " (" + strings.Join(parts, ", ") + ") DISTSTYLE EVEN"
}
